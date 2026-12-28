// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// getTraceErrorsHandler implements the get_trace_errors MCP tool.
// This tool lists error-status spans in a trace (identity + status message).
// Attributes, events, and links are left to get_span_details.
type getTraceErrorsHandler struct {
	queryService             queryServiceGetTracesInterface
	maxSpanDetailsPerRequest int
}

// NewGetTraceErrorsHandler creates a new get_trace_errors handler and returns the handler function.
func NewGetTraceErrorsHandler(
	queryService *querysvc.QueryService,
	maxSpanDetailsPerRequest int,
) mcp.ToolHandlerFor[types.GetTraceErrorsInput, types.GetTraceErrorsOutput] {
	h := &getTraceErrorsHandler{
		queryService:             queryService,
		maxSpanDetailsPerRequest: maxSpanDetailsPerRequest,
	}
	return h.handle
}

// errorCandidate holds raw data for a single error span before prioritization.
type errorCandidate struct {
	pos                  jptrace.SpanIterPos
	span                 ptrace.Span
	spanID               string
	depth                int
	hasErroredDescendant bool
}

// handle processes the get_trace_errors tool request.
//
// The response returns at most maxSpanDetailsPerRequest error spans, prioritizing spans
// without errored descendants and then sorting by depth (deepest first). This favors
// independent failures over their propagated ancestors when the trace has more errors
// than the configured limit.
// Tie-breaking is by span ID (ascending) to make the selected subset deterministic regardless
// of storage or aggregation order.
func (h *getTraceErrorsHandler) handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input types.GetTraceErrorsInput,
) (*mcp.CallToolResult, types.GetTraceErrorsOutput, error) {
	// Build query parameters (includes validation)
	params, err := h.buildQuery(input)
	if err != nil {
		return nil, types.GetTraceErrorsOutput{}, err
	}

	tracesIter := h.queryService.GetTraces(ctx, params)

	// AggregateTraces reassembles the full trace so TotalErrorCount reflects every error span.
	aggregatedIter := jptrace.AggregateTraces(tracesIter)

	// Pass 1: collect all error candidates.
	var candidates []errorCandidate
	var parentOf map[string]string
	traceFound := false

	for trace, err := range aggregatedIter {
		if err != nil {
			return nil, types.GetTraceErrorsOutput{}, err
		}

		traceFound = true
		traceHasErrors := false
		for pos, span := range jptrace.SpanIter(trace) {
			if err := ctx.Err(); err != nil {
				return nil, types.GetTraceErrorsOutput{}, err
			}
			if span.Status().Code() == ptrace.StatusCodeError {
				traceHasErrors = true
				candidates = append(candidates, errorCandidate{
					pos:    pos,
					span:   span,
					spanID: span.SpanID().String(),
				})
			}
		}
		if !traceHasErrors {
			continue
		}

		if parentOf == nil {
			parentOf = make(map[string]string)
		}
		for _, span := range jptrace.SpanIter(trace) {
			parentID := ""
			if !span.ParentSpanID().IsEmpty() {
				parentID = span.ParentSpanID().String()
			}
			parentOf[span.SpanID().String()] = parentID
		}
	}

	if !traceFound {
		return nil, types.GetTraceErrorsOutput{}, errors.New("trace not found")
	}

	// TotalErrorCount is the full count before any limit is applied.
	totalErrors := len(candidates)

	// Pass 2: identify propagated errors and compute depth using the full span tree.
	markErroredDescendants(candidates, parentOf)
	depthCache := make(map[string]int, len(parentOf))
	for i := range candidates {
		candidates[i].depth = spanDepth(candidates[i].spanID, parentOf, depthCache)
	}

	slices.SortFunc(candidates, compareErrorCandidates)
	if h.maxSpanDetailsPerRequest > 0 && len(candidates) > h.maxSpanDetailsPerRequest {
		candidates = candidates[:h.maxSpanDetailsPerRequest]
	}

	errorSpans := make([]types.ErrorSpan, 0, len(candidates))
	for _, c := range candidates {
		errorSpans = append(errorSpans, buildErrorSpan(c.pos, c.span))
	}

	output := types.GetTraceErrorsOutput{
		TraceID:         input.TraceID,
		TotalErrorCount: totalErrors,
		Spans:           errorSpans,
	}

	return nil, output, nil
}

// markErroredDescendants flags each candidate that has a different error span below it.
// Every span is walked at most once: owner records, for each visited span, the candidate
// whose own walk looped back to itself through that span's parent cycle (empty if none).
// A later walk that joins an already visited path can then still mark that candidate,
// while a lone error in a malformed cycle is never counted as its own descendant.
func markErroredDescendants(candidates []errorCandidate, parentOf map[string]string) {
	candidateByID := make(map[string]int, len(candidates))
	for i, candidate := range candidates {
		candidateByID[candidate.spanID] = i
	}

	owner := make(map[string]string, len(parentOf))
	for _, candidate := range candidates {
		visited := make(map[string]struct{})
		cycleOwner := ""
		for spanID := parentOf[candidate.spanID]; spanID != ""; spanID = parentOf[spanID] {
			if o, ok := owner[spanID]; ok {
				cycleOwner = o
				break
			}
			if _, ok := visited[spanID]; ok {
				break
			}
			visited[spanID] = struct{}{}
			if spanID == candidate.spanID {
				cycleOwner = candidate.spanID
			} else if i, ok := candidateByID[spanID]; ok {
				candidates[i].hasErroredDescendant = true
			}
		}
		if cycleOwner != "" && cycleOwner != candidate.spanID {
			candidates[candidateByID[cycleOwner]].hasErroredDescendant = true
		}
		for spanID := range visited {
			owner[spanID] = cycleOwner
		}
	}
}

// compareErrorCandidates orders error leaves first, then deepest first, and finally by span ID.
func compareErrorCandidates(a, b errorCandidate) int {
	if a.hasErroredDescendant != b.hasErroredDescendant {
		if a.hasErroredDescendant {
			return 1
		}
		return -1
	}
	if a.depth != b.depth {
		return cmp.Compare(b.depth, a.depth)
	}
	return cmp.Compare(a.spanID, b.spanID)
}

// spanDepth returns the distance from the trace root to the span identified by spanID.
// Root spans have depth 0. A span whose parent is missing from the trace is treated as a
// root, and a visited set guards against cycles in malformed traces.
func spanDepth(spanID string, parentOf map[string]string, cache map[string]int) int {
	path := make([]string, 0)
	pathIndex := make(map[string]int)
	current := spanID
	depth := 0
	cycleStart := -1
	for {
		if cachedDepth, ok := cache[current]; ok {
			depth = cachedDepth
			break
		}
		if i, ok := pathIndex[current]; ok {
			cycleStart = i
			break
		}
		parentID, ok := parentOf[current]
		if !ok {
			break
		}
		pathIndex[current] = len(path)
		path = append(path, current)
		if _, parentKnown := parentOf[parentID]; !parentKnown {
			depth = -1
			break
		}
		current = parentID
	}

	if cycleStart >= 0 {
		for i := cycleStart; i < len(path); i++ {
			cache[path[i]] = 0
		}
		depth = 0
		for i := cycleStart - 1; i >= 0; i-- {
			depth++
			cache[path[i]] = depth
		}
		return cache[spanID]
	}

	for i := len(path) - 1; i >= 0; i-- {
		depth++
		cache[path[i]] = depth
	}
	if len(path) == 0 {
		return depth
	}
	return cache[spanID]
}

// buildQuery converts GetTraceErrorsInput to querysvc.GetTraceParams.
func (*getTraceErrorsHandler) buildQuery(input types.GetTraceErrorsInput) (querysvc.GetTraceParams, error) {
	// Validate input
	if input.TraceID == "" {
		return querysvc.GetTraceParams{}, errors.New("trace_id is required")
	}

	traceID, err := jptrace.TraceIDFromString(input.TraceID)
	if err != nil {
		return querysvc.GetTraceParams{}, fmt.Errorf("invalid trace_id: %w", err)
	}

	return querysvc.GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{
			{TraceID: traceID},
		},
		RawTraces: false, // We want adjusted traces
	}, nil
}

func buildErrorSpan(pos jptrace.SpanIterPos, span ptrace.Span) types.ErrorSpan {
	serviceName := ""
	if svc, ok := pos.Resource.Resource().Attributes().Get("service.name"); ok {
		serviceName = svc.Str()
	}
	parentSpanID := ""
	if !span.ParentSpanID().IsEmpty() {
		parentSpanID = span.ParentSpanID().String()
	}
	return types.ErrorSpan{
		SpanID:        span.SpanID().String(),
		ParentSpanID:  parentSpanID,
		Service:       serviceName,
		SpanName:      span.Name(),
		StatusMessage: span.Status().Message(),
	}
}
