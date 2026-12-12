// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
)

func TestGetTraceErrorsHandler_Handle_NonFiniteAttributes(t *testing.T) {
	testTrace := createTestTraceWithSpans(testTraceID, []spanConfig{
		{
			spanID:    "span001",
			operation: "/api/test",
			hasError:  true,
		},
	})

	span := testTrace.ResourceSpans().At(0).
		ScopeSpans().At(0).Spans().At(0)

	span.Attributes().PutDouble("measurement", math.NaN())

	event := span.Events().AppendEmpty()
	event.SetName("test-event")
	event.Attributes().PutDouble("measurement", math.NaN())

	link := span.Links().AppendEmpty()
	link.SetTraceID(span.TraceID())
	link.SetSpanID(span.SpanID())
	link.Attributes().PutDouble("measurement", math.NaN())

	handler := &getTraceErrorsHandler{
		queryService:             newMockYieldingTraces(testTrace),
		maxSpanDetailsPerRequest: 50,
	}

	input := types.GetTraceErrorsInput{
		TraceID: testTraceID,
	}

	_, output, err := handler.handle(
		context.Background(), &mcp.CallToolRequest{}, input,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, output.TotalErrorCount)
	require.Len(t, output.Spans, 1)

	detail := output.Spans[0]
	assert.Equal(t, "NaN", detail.Attributes["measurement"])

	require.Len(t, detail.Events, 1)
	assert.Equal(t, "NaN", detail.Events[0].Attributes["measurement"])

	require.Len(t, detail.Links, 1)
	assert.Equal(t, "NaN", detail.Links[0].Attributes["measurement"])

	_, err = json.Marshal(output)
	require.NoError(t, err)
}

func TestGetTraceErrorsHandler_Handle_Success(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{
			spanID:    "span001",
			operation: "/api/ok",
			hasError:  false,
		},
		{
			spanID:       "span002",
			operation:    "/api/error1",
			hasError:     true,
			errorMessage: "First error",
			attributes: map[string]string{
				"error.type": "NetworkError",
			},
		},
		{
			spanID:       "span003",
			operation:    "/api/error2",
			hasError:     true,
			errorMessage: "Second error",
			attributes: map[string]string{
				"error.type": "TimeoutError",
			},
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: traceID,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, traceID, output.TraceID)
	assert.Equal(t, 2, output.TotalErrorCount)
	assert.Len(t, output.Spans, 2)

	// Verify only error spans are returned
	for _, span := range output.Spans {
		assert.Equal(t, "Error", span.Status.Code)
		assert.NotEmpty(t, span.Status.Message)
	}

	// Verify both error operations are present
	operations := make(map[string]bool)
	for _, span := range output.Spans {
		operations[span.SpanName] = true
	}
	assert.True(t, operations["/api/error1"])
	assert.True(t, operations["/api/error2"])
	assert.False(t, operations["/api/ok"]) // OK span should not be included
}

func TestGetTraceErrorsHandler_Handle_NoErrors(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{
			spanID:    "span001",
			operation: "/api/ok1",
			hasError:  false,
		},
		{
			spanID:    "span002",
			operation: "/api/ok2",
			hasError:  false,
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: traceID,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, traceID, output.TraceID)
	assert.Equal(t, 0, output.TotalErrorCount)
	assert.Empty(t, output.Spans)
}

func TestGetTraceErrorsHandler_Handle_SingleError(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{
			spanID:    "span001",
			operation: "/api/ok",
			hasError:  false,
		},
		{
			spanID:       "span002",
			operation:    "/api/error",
			hasError:     true,
			errorMessage: "Single error",
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: traceID,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, traceID, output.TraceID)
	assert.Equal(t, 1, output.TotalErrorCount)
	assert.Len(t, output.Spans, 1)
	assert.Equal(t, "/api/error", output.Spans[0].SpanName)
	assert.Equal(t, "Error", output.Spans[0].Status.Code)
	assert.Equal(t, "Single error", output.Spans[0].Status.Message)
}

func TestGetTraceErrorsHandler_Handle_MissingTraceID(t *testing.T) {
	handler := NewGetTraceErrorsHandler(nil, 100)

	input := types.GetTraceErrorsInput{
		TraceID: "",
	}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "trace_id is required")
}

func TestGetTraceErrorsHandler_Handle_InvalidTraceID(t *testing.T) {
	handler := NewGetTraceErrorsHandler(nil, 100)

	input := types.GetTraceErrorsInput{
		TraceID: "invalid-trace-id",
	}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid trace_id")
}

func TestGetTraceErrorsHandler_Handle_TraceNotFound(t *testing.T) {
	mock := newMockYieldingEmpty()

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: testTraceID,
	}

	_, _, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "trace not found")
}

func TestGetTraceErrorsHandler_Handle_QueryError(t *testing.T) {
	mock := newMockYieldingError(errors.New("database connection failed"))

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: testTraceID,
	}

	_, _, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	// Should return the error directly
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database connection failed")
}

func TestGetTraceErrorsHandler_Handle_MultipleIterations(t *testing.T) {
	traceID := testTraceID

	// Create traces with error spans that will be merged
	testTrace1 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: "span001", operation: "/api/error1", hasError: true, errorMessage: "Error 1"},
	})
	testTrace2 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: "span002", operation: "/api/error2", hasError: true, errorMessage: "Error 2"},
	})

	mock := &mockQueryService{
		getTracesFunc: func(_ context.Context, _ querysvc.GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
			return func(yield func([]ptrace.Traces, error) bool) {
				// Yield multiple batches successfully - they should be merged
				yield([]ptrace.Traces{testTrace1}, nil)
				yield([]ptrace.Traces{testTrace2}, nil)
			}
		},
	}

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: traceID,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	// Should succeed and return both error spans
	require.NoError(t, err)
	assert.Equal(t, 2, output.TotalErrorCount)
	assert.Len(t, output.Spans, 2)
}

func TestGetTraceErrorsHandler_Handle_AllSpansHaveErrors(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{
			spanID:       "span001",
			operation:    "/api/error1",
			hasError:     true,
			errorMessage: "Error 1",
		},
		{
			spanID:       "span002",
			operation:    "/api/error2",
			hasError:     true,
			errorMessage: "Error 2",
		},
		{
			spanID:       "span003",
			operation:    "/api/error3",
			hasError:     true,
			errorMessage: "Error 3",
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: traceID,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, traceID, output.TraceID)
	assert.Equal(t, 3, output.TotalErrorCount)
	assert.Len(t, output.Spans, 3)

	// Verify all spans have error status
	for _, span := range output.Spans {
		assert.Equal(t, "Error", span.Status.Code)
		assert.NotEmpty(t, span.Status.Message)
	}
}

func TestGetTraceErrorsHandler_Handle_ErrorSpanAttributes(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{
			spanID:       "span001",
			operation:    "/api/error",
			hasError:     true,
			errorMessage: "Test error",
			attributes: map[string]string{
				"http.status_code": "500",
				"error.type":       "InternalServerError",
				"error.message":    "Database connection failed",
			},
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: traceID,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Len(t, output.Spans, 1)

	span := output.Spans[0]
	assert.Equal(t, "500", span.Attributes["http.status_code"])
	assert.Equal(t, "InternalServerError", span.Attributes["error.type"])
	assert.Equal(t, "Database connection failed", span.Attributes["error.message"])
}

func TestGetTraceErrorsHandler_Handle_ErrorSpanWithEvents(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{
			spanID:       "span001",
			operation:    "/api/error",
			hasError:     true,
			errorMessage: "Test error",
			events: []eventConfig{
				{
					name: "exception",
					attributes: map[string]string{
						"exception.type":    "RuntimeError",
						"exception.message": "Something went wrong",
					},
				},
			},
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{queryService: mock}

	input := types.GetTraceErrorsInput{
		TraceID: traceID,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Len(t, output.Spans, 1)

	span := output.Spans[0]
	assert.Len(t, span.Events, 1)
	assert.Equal(t, "exception", span.Events[0].Name)
	assert.Equal(t, "RuntimeError", span.Events[0].Attributes["exception.type"])
	assert.Equal(t, "Something went wrong", span.Events[0].Attributes["exception.message"])
}

func TestGetTraceErrorsHandler_Handle_LimitEnforced(t *testing.T) {
	traceID := testTraceID

	// Create 5 error spans
	spanConfigs := []spanConfig{
		{spanID: "span001", operation: "/api/error1", hasError: true, errorMessage: "err1"},
		{spanID: "span002", operation: "/api/error2", hasError: true, errorMessage: "err2"},
		{spanID: "span003", operation: "/api/error3", hasError: true, errorMessage: "err3"},
		{spanID: "span004", operation: "/api/error4", hasError: true, errorMessage: "err4"},
		{spanID: "span005", operation: "/api/error5", hasError: true, errorMessage: "err5"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)

	// Set limit to 3 — should return at most 3 spans
	handler := &getTraceErrorsHandler{
		queryService:             mock,
		maxSpanDetailsPerRequest: 3,
	}

	input := types.GetTraceErrorsInput{TraceID: traceID}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	// TotalErrorCount reflects all error spans in the full trace (unbounded aggregation).
	assert.Equal(t, 5, output.TotalErrorCount)
	assert.True(t, output.Truncated)
	// Returned Spans are capped at exactly the limit (5 errors, limit=3 → exactly 3 spans).
	assert.Len(t, output.Spans, 3)
}

func TestGetTraceErrorsHandler_Handle_PaginationOffsetAndLimit(t *testing.T) {
	traceID := testTraceID

	// Create spans in non-chronological input order so the test proves sorting by startTime
	// (ascending) with spanID tie-breaking rather than preserving input order.
	spanConfigs := []spanConfig{
		{spanID: "span001", operation: "/api/error-latest", hasError: true, errorMessage: "err5"},
		{spanID: "span003", operation: "/api/error-tie-b", hasError: true, errorMessage: "err4"},
		{spanID: "span002", operation: "/api/error-tie-a", hasError: true, errorMessage: "err3"},
		{spanID: "span004", operation: "/api/error-second", hasError: true, errorMessage: "err2"},
		{spanID: "span005", operation: "/api/error-first", hasError: true, errorMessage: "err1"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	spans := testTrace.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	baseTime := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	spans.At(0).SetStartTimestamp(pcommon.NewTimestampFromTime(baseTime.Add(3 * time.Second))) // span001: 4th (latest)
	spans.At(1).SetStartTimestamp(pcommon.NewTimestampFromTime(baseTime.Add(2 * time.Second))) // span003: tie at +2s
	spans.At(2).SetStartTimestamp(pcommon.NewTimestampFromTime(baseTime.Add(2 * time.Second))) // span002: tie at +2s (comes before span003 by spanID)
	spans.At(3).SetStartTimestamp(pcommon.NewTimestampFromTime(baseTime.Add(1 * time.Second))) // span004: 2nd
	spans.At(4).SetStartTimestamp(pcommon.NewTimestampFromTime(baseTime))                      // span005: 1st (earliest)

	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{
		queryService:             mock,
		maxSpanDetailsPerRequest: 10,
	}

	// Page 1: offset 0, limit 2
	inputPage1 := types.GetTraceErrorsInput{TraceID: traceID, Offset: 0, Limit: 2}
	_, output1, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, inputPage1)
	require.NoError(t, err)
	assert.Equal(t, 5, output1.TotalErrorCount)
	assert.Equal(t, 0, output1.Offset)
	assert.True(t, output1.Truncated)
	assert.Len(t, output1.Spans, 2)
	assert.Equal(t, "/api/error-first", output1.Spans[0].SpanName)
	assert.Equal(t, "/api/error-second", output1.Spans[1].SpanName)

	// Page 2: offset 2, limit 2 (verifies tie-breaking by spanID)
	inputPage2 := types.GetTraceErrorsInput{TraceID: traceID, Offset: 2, Limit: 2}
	_, output2, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, inputPage2)
	require.NoError(t, err)
	assert.Equal(t, 5, output2.TotalErrorCount)
	assert.Equal(t, 2, output2.Offset)
	assert.True(t, output2.Truncated)
	assert.Len(t, output2.Spans, 2)
	assert.Equal(t, "/api/error-tie-a", output2.Spans[0].SpanName)
	assert.Equal(t, "/api/error-tie-b", output2.Spans[1].SpanName)

	// Page 3: offset 4, limit 2 (final page)
	inputPage3 := types.GetTraceErrorsInput{TraceID: traceID, Offset: 4, Limit: 2}
	_, output3, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, inputPage3)
	require.NoError(t, err)
	assert.Equal(t, 5, output3.TotalErrorCount)
	assert.Equal(t, 4, output3.Offset)
	assert.False(t, output3.Truncated)
	assert.Len(t, output3.Spans, 1)
	assert.Equal(t, "/api/error-latest", output3.Spans[0].SpanName)

	// Page 4: offset beyond total
	inputPage4 := types.GetTraceErrorsInput{TraceID: traceID, Offset: 10, Limit: 2}
	_, output4, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, inputPage4)
	require.NoError(t, err)
	assert.Equal(t, 5, output4.TotalErrorCount)
	assert.Equal(t, 10, output4.Offset)
	assert.False(t, output4.Truncated)
	assert.Empty(t, output4.Spans)
}

func TestGetTraceErrorsHandler_Handle_NegativeOffset(t *testing.T) {
	handler := NewGetTraceErrorsHandler(nil, 10)
	input := types.GetTraceErrorsInput{TraceID: testTraceID, Offset: -1}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offset cannot be negative")
}

func TestGetTraceErrorsHandler_Handle_NegativeLimit(t *testing.T) {
	handler := NewGetTraceErrorsHandler(nil, 10)
	input := types.GetTraceErrorsInput{TraceID: testTraceID, Limit: -1}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "limit cannot be negative")
}

func TestGetTraceErrorsHandler_Handle_LargeLimitNoOverflow(t *testing.T) {
	traceID := testTraceID
	spanConfigs := []spanConfig{
		{spanID: "span001", operation: "/api/error1", hasError: true, errorMessage: "err1"},
		{spanID: "span002", operation: "/api/error2", hasError: true, errorMessage: "err2"},
		{spanID: "span003", operation: "/api/error3", hasError: true, errorMessage: "err3"},
	}
	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{
		queryService:             mock,
		maxSpanDetailsPerRequest: 0, // unlimited server cap
	}

	input := types.GetTraceErrorsInput{TraceID: traceID, Offset: 1, Limit: math.MaxInt}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)
	require.NoError(t, err)
	assert.Equal(t, 3, output.TotalErrorCount)
	assert.False(t, output.Truncated)
	assert.Len(t, output.Spans, 2)
}
