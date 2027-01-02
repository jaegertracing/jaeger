// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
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
		getTracesFunc: func(_ context.Context, _ querysvc.GetTraceParams) iter.Seq2[[]jptrace.AggregatedTrace, error] {
			return func(yield func([]jptrace.AggregatedTrace, error) bool) {
				// Yield multiple batches successfully - they should be merged
				yield([]jptrace.AggregatedTrace{{Traces: testTrace1}}, nil)
				yield([]jptrace.AggregatedTrace{{Traces: testTrace2}}, nil)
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

// TestGetTraceErrorsHandler_Handle_LimitEnforced verifies that when the number of error
// spans exceeds the configured limit, TotalErrorCount still reflects the full count and
// exactly `limit` spans are returned.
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
	// Returned Spans are capped at exactly the limit (5 errors, limit=3 → exactly 3 spans).
	assert.Len(t, output.Spans, 3)
	assert.False(t, output.Truncated)
}

func TestGetTraceErrorsHandler_Handle_Truncated(t *testing.T) {
	traceID := testTraceID
	errTrace1 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: "span001", operation: "/api/error1", hasError: true, errorMessage: "err1"},
	})
	errTrace2 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: "span002", operation: "/api/error2", hasError: true, errorMessage: "err2"},
	})

	tests := []struct {
		name            string
		batch           []jptrace.AggregatedTrace
		wantTruncated   bool
		wantTotalErrors int
	}{
		{
			name: "empty chunk followed by truncated trace",
			batch: []jptrace.AggregatedTrace{
				{Traces: ptrace.NewTraces(), Truncated: true},
				{Traces: errTrace1, Truncated: true},
			},
			wantTruncated:   true,
			wantTotalErrors: 1,
		},
		{
			name: "truncated trace followed by untruncated trace preserves truncated flag",
			batch: []jptrace.AggregatedTrace{
				{Traces: errTrace1, Truncated: true},
				{Traces: errTrace2, Truncated: false},
			},
			wantTruncated:   true,
			wantTotalErrors: 2,
		},
		{
			name: "untruncated trace followed by truncated trace sets truncated flag",
			batch: []jptrace.AggregatedTrace{
				{Traces: errTrace1, Truncated: false},
				{Traces: errTrace2, Truncated: true},
			},
			wantTruncated:   true,
			wantTotalErrors: 2,
		},
		{
			name: "empty truncated chunk is ignored when non-empty trace is untruncated",
			batch: []jptrace.AggregatedTrace{
				{Traces: ptrace.NewTraces(), Truncated: true},
				{Traces: errTrace1, Truncated: false},
			},
			wantTruncated:   false,
			wantTotalErrors: 1,
		},
		{
			name: "all untruncated traces",
			batch: []jptrace.AggregatedTrace{
				{Traces: errTrace1, Truncated: false},
				{Traces: errTrace2, Truncated: false},
			},
			wantTruncated:   false,
			wantTotalErrors: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockQueryService{
				getTracesFunc: func(_ context.Context, _ querysvc.GetTraceParams) iter.Seq2[[]jptrace.AggregatedTrace, error] {
					return func(yield func([]jptrace.AggregatedTrace, error) bool) {
						yield(tt.batch, nil)
					}
				},
			}
			handler := &getTraceErrorsHandler{
				queryService:             mock,
				maxSpanDetailsPerRequest: 10,
			}

			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, types.GetTraceErrorsInput{
				TraceID: traceID,
			})

			require.NoError(t, err)
			assert.Equal(t, tt.wantTruncated, output.Truncated)
			assert.Equal(t, tt.wantTotalErrors, output.TotalErrorCount)
			assert.Len(t, output.Spans, tt.wantTotalErrors)
		})
	}
}

func TestGetTraceErrorsHandler_Handle_ContextCancelledBeforeParentMap(t *testing.T) {
	traceID := testTraceID
	errTrace := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: "span001", operation: "/api/error1", hasError: true, errorMessage: "err1"},
	})

	ctx, cancel := context.WithCancel(context.Background())
	mock := &mockQueryService{
		getTracesFunc: func(_ context.Context, _ querysvc.GetTraceParams) iter.Seq2[[]jptrace.AggregatedTrace, error] {
			return func(yield func([]jptrace.AggregatedTrace, error) bool) {
				if yield([]jptrace.AggregatedTrace{{Traces: errTrace}}, nil) {
					cancel()
				}
			}
		},
	}
	handler := &getTraceErrorsHandler{
		queryService:             mock,
		maxSpanDetailsPerRequest: 10,
	}

	_, _, err := handler.handle(ctx, &mcp.CallToolRequest{}, types.GetTraceErrorsInput{
		TraceID: traceID,
	})

	require.ErrorIs(t, err, context.Canceled)
}

// TestGetTraceErrorsHandler_Handle_RootCausePrioritized verifies that independent error
// leaves are selected before propagated errors, even when the propagated errors are deeper.
func TestGetTraceErrorsHandler_Handle_RootCausePrioritized(t *testing.T) {
	traceID := testTraceID

	// Chain: frontend (root, depth 0) → orders (depth 1) → payments (depth 2)
	// All three spans are errors, so payments is the only error leaf in the chain. inventory is
	// an independent error leaf. With limit=2, payments and inventory must be selected; orders
	// is a propagated error and must be omitted despite being deeper than inventory.
	//
	// spanID strings are 8 bytes max (pcommon.SpanID is [8]byte).
	// createTestTraceWithSpans copies the string bytes directly into the array.
	frontendID := "frontend"
	ordersID := "orders00"
	paymentsID := "payments"
	inventoryID := "stockerr"

	forwardOrder := []spanConfig{
		{spanID: frontendID, operation: "/checkout", hasError: true, errorMessage: "downstream error"},
		{spanID: ordersID, parentSpanID: frontendID, operation: "/place-order", hasError: true, errorMessage: "downstream error"},
		{spanID: paymentsID, parentSpanID: ordersID, operation: "/charge", hasError: true, errorMessage: "payment declined"},
		{spanID: inventoryID, operation: "/reserve", hasError: true, errorMessage: "out of stock"},
	}
	reversedOrder := []spanConfig{
		{spanID: paymentsID, parentSpanID: ordersID, operation: "/charge", hasError: true, errorMessage: "payment declined"},
		{spanID: ordersID, parentSpanID: frontendID, operation: "/place-order", hasError: true, errorMessage: "downstream error"},
		{spanID: frontendID, operation: "/checkout", hasError: true, errorMessage: "downstream error"},
		{spanID: inventoryID, operation: "/reserve", hasError: true, errorMessage: "out of stock"},
	}

	paymentsHex := spanIDToHex(paymentsID)
	inventoryHex := spanIDToHex(inventoryID)

	for _, tc := range []struct {
		name    string
		configs []spanConfig
	}{
		{"forward storage order", forwardOrder},
		{"reversed storage order", reversedOrder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testTrace := createTestTraceWithSpans(traceID, tc.configs)
			mock := newMockYieldingTraces(testTrace)

			handler := &getTraceErrorsHandler{
				queryService:             mock,
				maxSpanDetailsPerRequest: 2,
			}

			input := types.GetTraceErrorsInput{TraceID: traceID}
			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

			require.NoError(t, err)
			assert.Equal(t, 4, output.TotalErrorCount)
			require.Len(t, output.Spans, 2)

			assert.Equal(t, paymentsHex, output.Spans[0].SpanID, "deepest error leaf should be first")
			assert.Equal(t, inventoryHex, output.Spans[1].SpanID, "independent error leaf should be selected")
			for _, s := range output.Spans {
				assert.NotEqual(t, spanIDToHex(ordersID), s.SpanID, "propagated error should be dropped")
			}
		})
	}
}

func TestSpanDepth(t *testing.T) {
	for _, tt := range []struct {
		name     string
		spanID   string
		parentOf map[string]string
		want     int
	}{
		{
			name:   "cycle",
			spanID: "a",
			parentOf: map[string]string{
				"a": "b",
				"b": "a",
			},
			want: 0,
		},
		{
			name:   "path into cycle",
			spanID: "child",
			parentOf: map[string]string{
				"child": "a",
				"a":     "b",
				"b":     "a",
			},
			want: 1,
		},
		{
			name:   "missing parent",
			spanID: "child",
			parentOf: map[string]string{
				"child": "missing",
			},
			want: 0,
		},
		{
			name:   "child of span with missing parent",
			spanID: "grandchild",
			parentOf: map[string]string{
				"grandchild": "child",
				"child":      "missing",
			},
			want: 1,
		},
		{
			name:     "unknown span",
			spanID:   "missing",
			parentOf: map[string]string{},
			want:     0,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, spanDepth(tt.spanID, tt.parentOf, make(map[string]int)))
		})
	}
}

func TestGetTraceErrorsHandler_Handle_CycleOrderIndependent(t *testing.T) {
	spanA := spanConfig{
		spanID:       "aaaa0000",
		parentSpanID: "bbbb0000",
		operation:    "/a",
		hasError:     true,
		errorMessage: "a failed",
	}
	spanB := spanConfig{
		spanID:       "bbbb0000",
		parentSpanID: "aaaa0000",
		operation:    "/b",
		hasError:     true,
		errorMessage: "b failed",
	}

	for _, tc := range []struct {
		name    string
		configs []spanConfig
	}{
		{name: "a first", configs: []spanConfig{spanA, spanB}},
		{name: "b first", configs: []spanConfig{spanB, spanA}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &getTraceErrorsHandler{
				queryService:             newMockYieldingTraces(createTestTraceWithSpans(testTraceID, tc.configs)),
				maxSpanDetailsPerRequest: 1,
			}

			_, output, err := handler.handle(
				context.Background(),
				&mcp.CallToolRequest{},
				types.GetTraceErrorsInput{TraceID: testTraceID},
			)

			require.NoError(t, err)
			require.Len(t, output.Spans, 1)
			assert.Equal(t, spanIDToHex(spanA.spanID), output.Spans[0].SpanID)
		})
	}
}

// TestGetTraceErrorsHandler_Handle_LoneCycleError verifies that an error span in a malformed
// parent cycle with no other errors is not treated as its own errored descendant.
func TestGetTraceErrorsHandler_Handle_LoneCycleError(t *testing.T) {
	cycleErr := spanConfig{
		spanID:       "aaaa0000",
		parentSpanID: "bbbb0000",
		operation:    "/a",
		hasError:     true,
		errorMessage: "a failed",
	}
	cycleOK := spanConfig{spanID: "bbbb0000", parentSpanID: "aaaa0000", operation: "/b"}
	independent := spanConfig{spanID: "cccc0000", operation: "/c", hasError: true, errorMessage: "c failed"}

	for _, tc := range []struct {
		name    string
		configs []spanConfig
	}{
		{name: "cycle first", configs: []spanConfig{cycleErr, cycleOK, independent}},
		{name: "independent first", configs: []spanConfig{independent, cycleOK, cycleErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &getTraceErrorsHandler{
				queryService:             newMockYieldingTraces(createTestTraceWithSpans(testTraceID, tc.configs)),
				maxSpanDetailsPerRequest: 1,
			}

			_, output, err := handler.handle(
				context.Background(),
				&mcp.CallToolRequest{},
				types.GetTraceErrorsInput{TraceID: testTraceID},
			)

			require.NoError(t, err)
			assert.Equal(t, 2, output.TotalErrorCount)
			require.Len(t, output.Spans, 1)
			// Both are error leaves at depth 0, so the smaller span ID wins.
			assert.Equal(t, spanIDToHex(cycleErr.spanID), output.Spans[0].SpanID)
		})
	}
}

func TestMarkErroredDescendants(t *testing.T) {
	for _, tc := range []struct {
		name     string
		parentOf map[string]string
		errored  []string
		want     map[string]bool
	}{
		{
			name:     "chain",
			parentOf: map[string]string{"a": "", "b": "a", "c": "b"},
			errored:  []string{"a", "c"},
			want:     map[string]bool{"a": true, "c": false},
		},
		{
			name:     "lone error in cycle",
			parentOf: map[string]string{"a": "b", "b": "a"},
			errored:  []string{"a"},
			want:     map[string]bool{"a": false},
		},
		{
			name:     "two errors in cycle",
			parentOf: map[string]string{"a": "b", "b": "c", "c": "a"},
			errored:  []string{"a", "b"},
			want:     map[string]bool{"a": true, "b": true},
		},
		{
			name:     "error below cycle",
			parentOf: map[string]string{"a": "b", "b": "a", "child": "a"},
			errored:  []string{"a", "child"},
			want:     map[string]bool{"a": true, "child": false},
		},
		{
			name:     "error joins cycle through visited path",
			parentOf: map[string]string{"a": "b", "b": "a", "x": "y", "y": "b"},
			errored:  []string{"a", "x"},
			want:     map[string]bool{"a": true, "x": false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Every storage order must produce the same result.
			for _, order := range [][]string{tc.errored, reversed(tc.errored)} {
				candidates := make([]errorCandidate, 0, len(order))
				for _, id := range order {
					candidates = append(candidates, errorCandidate{spanID: id})
				}
				markErroredDescendants(candidates, tc.parentOf)
				for _, c := range candidates {
					assert.Equal(t, tc.want[c.spanID], c.hasErroredDescendant, "span %s, order %v", c.spanID, order)
				}
			}
		})
	}
}

func reversed(ids []string) []string {
	out := slices.Clone(ids)
	slices.Reverse(out)
	return out
}

func TestGetTraceErrorsHandler_Handle_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	handler := &getTraceErrorsHandler{
		queryService: newMockYieldingTraces(createTestTraceWithSpans(testTraceID, []spanConfig{
			{spanID: "span001", operation: "/api", hasError: true, errorMessage: "failed"},
		})),
	}
	_, _, err := handler.handle(ctx, &mcp.CallToolRequest{}, types.GetTraceErrorsInput{TraceID: testTraceID})
	assert.ErrorIs(t, err, context.Canceled)
}

// TestGetTraceErrorsHandler_Handle_DeterministicTieBreaking verifies that when two error
// spans are at the same depth (siblings), the same span is always selected regardless of
// which one arrives first from storage. Tie-breaking is by span ID ascending.
func TestGetTraceErrorsHandler_Handle_DeterministicTieBreaking(t *testing.T) {
	traceID := testTraceID

	// Two sibling error spans (both children of the same root); limit=1.
	// spanID "aaa" < "bbb" lexicographically, so "aaa" should always be kept.
	rootID := "root0000"
	aaaID := "aaaa0000"
	bbbID := "bbbb0000"

	forwardOrder := []spanConfig{
		{spanID: rootID, operation: "/root", hasError: false},
		{spanID: aaaID, parentSpanID: rootID, operation: "/aaa", hasError: true, errorMessage: "err"},
		{spanID: bbbID, parentSpanID: rootID, operation: "/bbb", hasError: true, errorMessage: "err"},
	}
	reversedOrder := []spanConfig{
		{spanID: rootID, operation: "/root", hasError: false},
		{spanID: bbbID, parentSpanID: rootID, operation: "/bbb", hasError: true, errorMessage: "err"},
		{spanID: aaaID, parentSpanID: rootID, operation: "/aaa", hasError: true, errorMessage: "err"},
	}

	aaaHex := spanIDToHex(aaaID)

	for _, tc := range []struct {
		name    string
		configs []spanConfig
	}{
		{"aaa before bbb", forwardOrder},
		{"bbb before aaa", reversedOrder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testTrace := createTestTraceWithSpans(traceID, tc.configs)
			mock := newMockYieldingTraces(testTrace)

			handler := &getTraceErrorsHandler{
				queryService:             mock,
				maxSpanDetailsPerRequest: 1,
			}

			input := types.GetTraceErrorsInput{TraceID: traceID}
			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

			require.NoError(t, err)
			assert.Equal(t, 2, output.TotalErrorCount)
			require.Len(t, output.Spans, 1)
			assert.Equal(t, aaaHex, output.Spans[0].SpanID,
				"span with lexicographically smaller ID should always win tie-break")
		})
	}
}

// TestGetTraceErrorsHandler_Handle_MixedDepthErrors verifies that non-error spans in the
// parent chain are still used to compute depth correctly. The deepest error span should
// always rank first even when its ancestors are not in error.
func TestGetTraceErrorsHandler_Handle_MixedDepthErrors(t *testing.T) {
	traceID := testTraceID

	// root (ok) → middle (ok) → deep (error)   depth=2
	//           → shallow (error)              depth=1
	// Limit=1. deep must win.
	rootID := "root0000"
	middleID := "middle00"
	deepID := "deep0000"
	shallowID := "shallow0"

	configs := []spanConfig{
		{spanID: rootID, operation: "/root", hasError: false},
		{spanID: middleID, parentSpanID: rootID, operation: "/middle", hasError: false},
		{spanID: deepID, parentSpanID: middleID, operation: "/deep", hasError: true, errorMessage: "deep err"},
		{spanID: shallowID, parentSpanID: rootID, operation: "/shallow", hasError: true, errorMessage: "shallow err"},
	}

	testTrace := createTestTraceWithSpans(traceID, configs)
	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceErrorsHandler{
		queryService:             mock,
		maxSpanDetailsPerRequest: 1,
	}

	input := types.GetTraceErrorsInput{TraceID: traceID}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, 2, output.TotalErrorCount)
	require.Len(t, output.Spans, 1)
	assert.Equal(t, spanIDToHex(deepID), output.Spans[0].SpanID,
		"deeper error span (depth 2) should be selected over shallower one (depth 1)")
}
