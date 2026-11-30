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
	"go.opentelemetry.io/collector/pdata/pcommon"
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

type errorSpanRef struct {
	pos       jptrace.SpanIterPos
	span      ptrace.Span
	startTime pcommon.Timestamp
	spanID    string
}

// handle processes the get_trace_errors tool request.
func (h *getTraceErrorsHandler) handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input types.GetTraceErrorsInput,
) (*mcp.CallToolResult, types.GetTraceErrorsOutput, error) {
	if input.Offset < 0 {
		return nil, types.GetTraceErrorsOutput{}, errors.New("offset cannot be negative")
	}
	if input.Limit < 0 {
		return nil, types.GetTraceErrorsOutput{}, errors.New("limit cannot be negative")
	}

	// Build query parameters (includes validation)
	params, err := h.buildQuery(input)
	if err != nil {
		return nil, types.GetTraceErrorsOutput{}, err
	}

	tracesIter := h.queryService.GetTraces(ctx, params)

	// AggregateTraces reassembles the full trace so TotalErrorCount reflects every error span.
	aggregatedIter := jptrace.AggregateTraces(tracesIter)

	var allErrors []errorSpanRef
	traceFound := false

	for trace, err := range aggregatedIter {
		if err != nil {
			return nil, types.GetTraceErrorsOutput{}, err
		}

		traceFound = true

		// Collect lightweight span references; full SpanDetail is built only for the returned page.
		for pos, span := range jptrace.SpanIter(trace) {
			if span.Status().Code() == ptrace.StatusCodeError {
				allErrors = append(allErrors, errorSpanRef{
					pos:       pos,
					span:      span,
					startTime: span.StartTimestamp(),
					spanID:    span.SpanID().String(),
				})
			}
		}
	}

	if !traceFound {
		return nil, types.GetTraceErrorsOutput{}, errors.New("trace not found")
	}

	// Sort error spans deterministically by start time, then by SpanID
	slices.SortFunc(allErrors, func(a, b errorSpanRef) int {
		if a.startTime != b.startTime {
			return cmp.Compare(a.startTime, b.startTime)
		}
		return cmp.Compare(a.spanID, b.spanID)
	})

	totalErrors := len(allErrors)
	limit := h.maxSpanDetailsPerRequest
	if input.Limit > 0 && (limit == 0 || input.Limit < limit) {
		limit = input.Limit
	}

	var errorSpans []types.SpanDetail
	if input.Offset < totalErrors {
		end := totalErrors
		if limit > 0 && limit < totalErrors-input.Offset {
			end = input.Offset + limit
		}
		errorSpans = make([]types.SpanDetail, 0, end-input.Offset)
		for _, ref := range allErrors[input.Offset:end] {
			errorSpans = append(errorSpans, buildSpanDetail(ref.pos, ref.span))
		}
	}

	output := types.GetTraceErrorsOutput{
		TraceID:         input.TraceID,
		TotalErrorCount: totalErrors,
		Offset:          input.Offset,
		Truncated:       input.Offset+len(errorSpans) < totalErrors,
		Spans:           errorSpans,
	}

	return nil, output, nil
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
