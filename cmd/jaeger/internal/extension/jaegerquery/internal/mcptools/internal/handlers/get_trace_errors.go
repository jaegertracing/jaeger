// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"cmp"
	"container/heap"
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
// This tool retrieves all spans with error status from a specific trace, returning full
// OTLP span details including attributes, events, and links for error analysis.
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

// errorCandidateHeap keeps the lowest-priority candidate at the root.
type errorCandidateHeap []errorCandidate

func (h errorCandidateHeap) Len() int { return len(h) }

func (h errorCandidateHeap) Less(i, j int) bool {
	return compareErrorCandidates(h[i], h[j]) > 0
}

func (h errorCandidateHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *errorCandidateHeap) Push(x any) {
	*h = append(*h, x.(errorCandidate))
}

func (h *errorCandidateHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	old[n-1] = errorCandidate{}
	*h = old[:n-1]
	return x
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
	if err := ctx.Err(); err != nil {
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
			if err := ctx.Err(); err != nil {
				return nil, types.GetTraceErrorsOutput{}, err
			}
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
	if err := markErroredDescendants(ctx, candidates, parentOf); err != nil {
		return nil, types.GetTraceErrorsOutput{}, err
	}

	depthCache := make(map[string]int, len(parentOf))
	for i := range candidates {
		depth, err := spanDepth(ctx, candidates[i].spanID, parentOf, depthCache)
		if err != nil {
			return nil, types.GetTraceErrorsOutput{}, err
		}
		candidates[i].depth = depth
	}

	candidates, err = prioritizeErrorCandidates(ctx, candidates, h.maxSpanDetailsPerRequest)
	if err != nil {
		return nil, types.GetTraceErrorsOutput{}, err
	}

	errorSpans := make([]types.SpanDetail, 0, len(candidates))
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, types.GetTraceErrorsOutput{}, err
		}
		errorSpans = append(errorSpans, buildSpanDetail(c.pos, c.span))
	}

	output := types.GetTraceErrorsOutput{
		TraceID:         input.TraceID,
		TotalErrorCount: totalErrors,
		Spans:           errorSpans,
	}

	return nil, output, nil
}

func markErroredDescendants(
	ctx context.Context,
	candidates []errorCandidate,
	parentOf map[string]string,
) error {
	candidateByID := make(map[string]int, len(candidates))
	for i, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		candidateByID[candidate.spanID] = i
	}

	processed := make(map[string]struct{}, len(parentOf))
	for _, candidate := range candidates {
		visited := make(map[string]struct{})
		for spanID := parentOf[candidate.spanID]; spanID != ""; spanID = parentOf[spanID] {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, ok := processed[spanID]; ok {
				break
			}
			if _, ok := visited[spanID]; ok {
				break
			}
			visited[spanID] = struct{}{}
			if i, ok := candidateByID[spanID]; ok {
				candidates[i].hasErroredDescendant = true
			}
		}
		for spanID := range visited {
			processed[spanID] = struct{}{}
		}
	}
	return nil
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

func prioritizeErrorCandidates(
	ctx context.Context,
	candidates []errorCandidate,
	limit int,
) ([]errorCandidate, error) {
	if limit <= 0 || len(candidates) <= limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		slices.SortFunc(candidates, compareErrorCandidates)
		return candidates, ctx.Err()
	}

	selected := make(errorCandidateHeap, 0, limit)
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(selected) < limit {
			heap.Push(&selected, candidate)
			continue
		}
		if compareErrorCandidates(candidate, selected[0]) < 0 {
			selected[0] = candidate
			heap.Fix(&selected, 0)
		}
	}

	result := []errorCandidate(selected)
	slices.SortFunc(result, compareErrorCandidates)
	return result, ctx.Err()
}

// spanDepth returns the distance from the trace root to the span identified by spanID.
// Root spans have depth 0. A missing parent is treated as a root, and a visited set guards
// against cycles in malformed traces.
func spanDepth(
	ctx context.Context,
	spanID string,
	parentOf map[string]string,
	cache map[string]int,
) (int, error) {
	path := make([]string, 0)
	pathIndex := make(map[string]int)
	current := spanID
	depth := 0
	cycleStart := -1
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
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
		if parentID == "" {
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
		return cache[spanID], nil
	}

	for i := len(path) - 1; i >= 0; i-- {
		depth++
		cache[path[i]] = depth
	}
	if len(path) == 0 {
		return depth, nil
	}
	return cache[spanID], nil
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
