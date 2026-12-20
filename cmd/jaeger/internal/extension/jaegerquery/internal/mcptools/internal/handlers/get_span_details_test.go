// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
)

// Helper types and functions are defined in test_helpers.go

func TestGetSpanDetailsHandler_Handle_Success(t *testing.T) {
	traceID := testTraceID
	spanID1 := "span001"
	spanID2 := "span002"

	spanConfigs := []spanConfig{
		{
			spanID:    spanID1,
			operation: "/api/test1",
			attributes: map[string]string{
				"http.method": "GET",
				"http.url":    "/api/test1",
			},
		},
		{
			spanID:       spanID2,
			parentSpanID: spanID1,
			operation:    "/api/test2",
			hasError:     true,
			errorMessage: "Test error",
			attributes: map[string]string{
				"http.status_code": "500",
			},
			events: []eventConfig{
				{
					name: "error_event",
					attributes: map[string]string{
						"error.type": "TestError",
					},
				},
			},
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{spanIDToHex(spanID1), spanIDToHex(spanID2)},
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, traceID, output.TraceID)
	assert.Len(t, output.Spans, 2)

	// Verify span details
	var span1, span2 *types.SpanDetail
	for i := range output.Spans {
		switch output.Spans[i].SpanName {
		case "/api/test1":
			span1 = &output.Spans[i]
		case "/api/test2":
			span2 = &output.Spans[i]
		default:
			// Other operations not relevant to this test
		}
	}

	require.NotNil(t, span1)
	assert.Equal(t, "/api/test1", span1.SpanName)
	assert.Equal(t, "Ok", span1.Status.Code)
	assert.Equal(t, "GET", span1.Attributes["http.method"])
	assert.Equal(t, "/api/test1", span1.Attributes["http.url"])

	require.NotNil(t, span2)
	assert.Equal(t, "/api/test2", span2.SpanName)
	assert.Equal(t, "Error", span2.Status.Code)
	assert.Equal(t, "Test error", span2.Status.Message)
	assert.Equal(t, "500", span2.Attributes["http.status_code"])
	assert.Len(t, span2.Events, 1)
	assert.Equal(t, "error_event", span2.Events[0].Name)
}

func TestGetSpanDetailsHandler_Handle_SpanKind(t *testing.T) {
	tests := []struct {
		name     string
		spanKind ptrace.SpanKind
		expected string
	}{
		{
			name:     "server span",
			spanKind: ptrace.SpanKindServer,
			expected: "server",
		},
		{
			name:     "client span",
			spanKind: ptrace.SpanKindClient,
			expected: "client",
		},
		{
			name:     "unspecified span",
			spanKind: ptrace.SpanKindUnspecified,
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			traceID := testTraceID
			spanID := "span001"

			spanConfigs := []spanConfig{
				{
					spanID:    spanID,
					operation: "/api/test",
					spanKind:  tt.spanKind,
					attributes: map[string]string{
						"http.method": "GET",
					},
				},
			}

			testTrace := createTestTraceWithSpans(traceID, spanConfigs)
			mock := newMockYieldingTraces(testTrace)
			handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

			input := types.GetSpanDetailsInput{
				TraceID: traceID,
				SpanIDs: []string{spanIDToHex(spanID)},
			}

			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

			require.NoError(t, err)
			require.Len(t, output.Spans, 1)
			assert.Equal(t, tt.expected, output.Spans[0].SpanKind)
			assert.Equal(t, "/api/test", output.Spans[0].SpanName)
			assert.Equal(t, "Ok", output.Spans[0].Status.Code)
			assert.Equal(t, "GET", output.Spans[0].Attributes["http.method"])
		})
	}
}

func TestGetSpanDetailsHandler_Handle_SingleSpan(t *testing.T) {
	traceID := testTraceID
	spanID := "span001"

	spanConfigs := []spanConfig{
		{
			spanID:    spanID,
			operation: "/api/test",
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{spanIDToHex(spanID)},
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, traceID, output.TraceID)
	assert.Len(t, output.Spans, 1)
	assert.Equal(t, "/api/test", output.Spans[0].SpanName)
}

func TestGetSpanDetailsHandler_Handle_FiltersBySpanIDs(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{spanID: "span001", operation: "/api/test1"},
		{spanID: "span002", operation: "/api/test2"},
		{spanID: "span003", operation: "/api/test3"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{spanIDToHex("span001"), spanIDToHex("span003")}, // Only request span001 and span003
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Len(t, output.Spans, 2)

	operations := make(map[string]bool)
	for _, span := range output.Spans {
		operations[span.SpanName] = true
	}

	assert.True(t, operations["/api/test1"])
	assert.False(t, operations["/api/test2"]) // span002 should not be included
	assert.True(t, operations["/api/test3"])
}

func TestGetSpanDetailsHandler_Handle_MissingTraceID(t *testing.T) {
	handler := NewGetSpanDetailsHandler(nil, 50)

	input := types.GetSpanDetailsInput{
		SpanIDs: []string{spanIDToHex("span001")},
	}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "trace_id is required")
}

func TestGetSpanDetailsHandler_Handle_MissingSpanIDs(t *testing.T) {
	handler := NewGetSpanDetailsHandler(nil, 50)

	input := types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{},
	}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "span_ids is required")
}

func TestGetSpanDetailsHandler_Handle_InvalidTraceID(t *testing.T) {
	handler := NewGetSpanDetailsHandler(nil, 50)

	input := types.GetSpanDetailsInput{
		TraceID: "invalid-trace-id",
		SpanIDs: []string{spanIDToHex("span001")},
	}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid trace_id")
}

func TestGetSpanDetailsHandler_Handle_TraceNotFound(t *testing.T) {
	mock := newMockYieldingEmpty()

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{spanIDToHex("span001")},
	}

	_, _, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "trace not found")
}

func TestGetSpanDetailsHandler_Handle_QueryError(t *testing.T) {
	mock := newMockYieldingError(errors.New("database connection failed"))

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{spanIDToHex("span001")},
	}

	_, _, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	// Should return an error directly
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get trace")
	assert.Contains(t, err.Error(), "database connection failed")
}

func TestGetSpanDetailsHandler_Handle_PartialResults(t *testing.T) {
	traceID := testTraceID
	spanID1 := "span001"

	// Create trace with one span
	testTrace1 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: spanID1, operation: "/api/test1"},
	})

	mock := &mockQueryService{
		getTracesFunc: func(_ context.Context, _ querysvc.GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
			return func(yield func([]ptrace.Traces, error) bool) {
				// Yield first batch successfully
				if !yield([]ptrace.Traces{testTrace1}, nil) {
					return // Stop if consumer doesn't want more
				}
				// Yield error - for singular lookups this should abort
				yield(nil, errors.New("database connection failed"))
			}
		},
	}

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{spanIDToHex(spanID1)},
	}

	_, _, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	// Should return an error directly
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get trace")
	assert.Contains(t, err.Error(), "database connection failed")
}

func TestGetSpanDetailsHandler_Handle_MultipleIterations(t *testing.T) {
	traceID := testTraceID
	spanID1 := "span001"
	spanID2 := "span002"

	// Create traces with different spans that will be merged
	testTrace1 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: spanID1, operation: "/api/test1"},
	})
	testTrace2 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: spanID2, operation: "/api/test2"},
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

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{spanIDToHex(spanID1), spanIDToHex(spanID2)},
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	// Should succeed and return both spans
	require.NoError(t, err)
	assert.Len(t, output.Spans, 2)
}

func TestGetSpanDetailsHandler_Handle_WithParentSpanID(t *testing.T) {
	traceID := testTraceID
	parentSpanID := "parent001"
	childSpanID := "child001"

	spanConfigs := []spanConfig{
		{
			spanID:    parentSpanID,
			operation: "/parent",
		},
		{
			spanID:       childSpanID,
			parentSpanID: parentSpanID,
			operation:    "/child",
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{spanIDToHex(childSpanID)},
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Len(t, output.Spans, 1)
	assert.NotEmpty(t, output.Spans[0].ParentSpanID)
}

func TestGetSpanDetailsHandler_Handle_NoMatchingSpans(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{spanID: "span001", operation: "/api/test"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{spanIDToHex("nonexistent_span")}, // Request a span that doesn't exist
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Empty(t, output.Spans) // No spans should be returned
	assert.Contains(t, output.Error, "spans not found")
	assert.Contains(t, output.Error, spanIDToHex("nonexistent_span"))
}

func TestGetSpanDetailsHandler_Handle_PartialMissingSpans(t *testing.T) {
	traceID := testTraceID
	existingSpanID := "span001"
	missingSpanID := "span002"

	// Create trace with only one span
	spanConfigs := []spanConfig{
		{spanID: existingSpanID, operation: "/api/test"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)

	mock := newMockYieldingTraces(testTrace)

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{spanIDToHex(existingSpanID), spanIDToHex(missingSpanID)},
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Len(t, output.Spans, 1)
	assert.Equal(t, "/api/test", output.Spans[0].SpanName)

	// Verify error field contains missing span ID
	assert.Contains(t, output.Error, "spans not found")
	assert.Contains(t, output.Error, spanIDToHex(missingSpanID))
	// Should NOT complain about the existing span
	assert.NotContains(t, output.Error, spanIDToHex(existingSpanID))
}

func TestConvertAttributeValue(t *testing.T) {
	tests := []struct {
		name     string
		setup    func() pcommon.Value
		expected any
	}{
		{
			name: "string value",
			setup: func() pcommon.Value {
				v := pcommon.NewValueStr("test")
				return v
			},
			expected: "test",
		},
		{
			name: "int value",
			setup: func() pcommon.Value {
				v := pcommon.NewValueInt(42)
				return v
			},
			expected: int64(42),
		},
		{
			name: "double value",
			setup: func() pcommon.Value {
				v := pcommon.NewValueDouble(3.14)
				return v
			},
			expected: 3.14,
		},
		{
			name: "bool value",
			setup: func() pcommon.Value {
				v := pcommon.NewValueBool(true)
				return v
			},
			expected: true,
		},
		{
			name: "slice value",
			setup: func() pcommon.Value {
				v := pcommon.NewValueSlice()
				slice := v.Slice()
				slice.AppendEmpty().SetStr("item1")
				slice.AppendEmpty().SetStr("item2")
				return v
			},
			expected: []any{"item1", "item2"},
		},
		{
			name: "map value",
			setup: func() pcommon.Value {
				v := pcommon.NewValueMap()
				m := v.Map()
				m.PutStr("key1", "value1")
				m.PutInt("key2", 123)
				return v
			},
			expected: map[string]any{
				"key1": "value1",
				"key2": int64(123),
			},
		},
		{
			name: "bytes value",
			setup: func() pcommon.Value {
				v := pcommon.NewValueBytes()
				v.Bytes().FromRaw([]byte{1, 2, 3})
				return v
			},
			expected: []byte{1, 2, 3},
		},
		{
			name:     "empty value",
			setup:    pcommon.NewValueEmpty,
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value := tt.setup()
			result := convertAttributeValue(value)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestConvertAttributeValue_NestedNonFiniteValues(t *testing.T) {
	value := pcommon.NewValueMap()

	values := value.Map().PutEmptySlice("values")
	values.AppendEmpty().SetDouble(math.NaN())
	values.AppendEmpty().SetDouble(math.Inf(1))
	values.AppendEmpty().SetDouble(math.Inf(-1))
	values.AppendEmpty().SetDouble(3.14)

	nested := value.Map().PutEmptyMap("nested")
	nested.PutDouble("measurement", math.NaN())

	result := convertAttributeValue(value)

	expected := map[string]any{
		"values": []any{"NaN", "Infinity", "-Infinity", 3.14},
		"nested": map[string]any{
			"measurement": "NaN",
		},
	}
	assert.Equal(t, expected, result)

	_, err := json.Marshal(result)
	require.NoError(t, err)
}

func TestConvertAttributeValue_NonFiniteDouble(t *testing.T) {
	tests := []struct {
		name     string
		value    float64
		expected any
	}{
		{name: "NaN", value: math.NaN(), expected: "NaN"},
		{name: "positive infinity", value: math.Inf(1), expected: "Infinity"},
		{name: "negative infinity", value: math.Inf(-1), expected: "-Infinity"},
		{name: "finite", value: 3.14, expected: 3.14},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value := pcommon.NewValueDouble(tt.value)
			result := convertAttributeValue(value)

			_, err := json.Marshal(result)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetSpanDetailsHandler_Handle_NonFiniteAttributes(t *testing.T) {
	testTrace := createTestTraceWithSpans(testTraceID, []spanConfig{
		{spanID: "span001", operation: "/api/test"},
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

	handler := &getSpanDetailsHandler{
		queryService:             newMockYieldingTraces(testTrace),
		maxSpanDetailsPerRequest: 50,
	}

	input := types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{spanIDToHex("span001")},
	}

	_, output, err := handler.handle(
		context.Background(), &mcp.CallToolRequest{}, input,
	)
	require.NoError(t, err)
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

func TestGetSpanDetailsHandler_ExceedsLimit(t *testing.T) {
	// Create handler with a limit of 2 spans per request
	handler := NewGetSpanDetailsHandler(nil, 2)

	input := types.GetSpanDetailsInput{
		TraceID: testTraceID,
		// Request 3 spans but limit is 2 - should fail before querying
		SpanIDs: []string{spanIDToHex("span001"), spanIDToHex("span002"), spanIDToHex("span003")},
	}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum limit")
	assert.Contains(t, err.Error(), "requested 3")
	assert.Contains(t, err.Error(), "max allowed 2")
}

func TestGetSpanDetailsHandler_Handle_UppercaseSpanID(t *testing.T) {
	// An uppercase hex span_id passes hex validation but must still match the
	// canonical lowercase ID the trace iterator emits, instead of being reported
	// as "spans not found".
	traceID := testTraceID
	spanID := "span001"

	testTrace := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: spanID, operation: "/api/test"},
	})

	mock := newMockYieldingTraces(testTrace)

	handler := &getSpanDetailsHandler{queryService: mock, maxSpanDetailsPerRequest: 50}

	input := types.GetSpanDetailsInput{
		TraceID: traceID,
		SpanIDs: []string{strings.ToUpper(spanIDToHex(spanID))},
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 1)
	assert.Equal(t, "/api/test", output.Spans[0].SpanName)
	assert.Empty(t, output.Error)
}

func TestGetSpanDetailsHandler_Handle_ZeroSpanID(t *testing.T) {
	// The all-zero span_id is syntactically valid hex but can never identify a
	// real span, so it must be rejected before any backend query runs. A nil
	// queryService is safe here: reaching it would panic.
	handler := NewGetSpanDetailsHandler(nil, 50)

	input := types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{"0000000000000000"},
	}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid span_id "0000000000000000"`)
	assert.Contains(t, err.Error(), "span ID must not be all zero")
}

func TestGetSpanDetailsHandler_Handle_InvalidSpanID(t *testing.T) {
	// A malformed span_id must fail validation before any backend query runs,
	// so a nil queryService is safe here: reaching it would panic.
	handler := NewGetSpanDetailsHandler(nil, 50)

	input := types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{spanIDToHex("span001"), "abc"},
	}

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid span_id "abc"`)
	assert.Contains(t, err.Error(), "span ID must be 16 hex characters")
}

func TestParseSpanID(t *testing.T) {
	// Hex parsing is covered by jptrace; this test only checks what the
	// wrapper adds on top of it.
	t.Run("valid span ID", func(t *testing.T) {
		result, err := parseSpanID("0000000000000001")
		require.NoError(t, err)
		assert.Equal(t, pcommon.SpanID{0, 0, 0, 0, 0, 0, 0, 1}, result)
	})
	t.Run("malformed span ID is rejected", func(t *testing.T) {
		_, err := parseSpanID("abc")
		require.Error(t, err)
	})
	t.Run("all-zero span ID is rejected", func(t *testing.T) {
		_, err := parseSpanID("0000000000000000")
		require.EqualError(t, err, "span ID must not be all zero")
	})
}

func TestGetSpanDetailsHandler_Handle_ResourceAttributes(t *testing.T) {
	traceID, err := jptrace.TraceIDFromString(testTraceID)
	require.NoError(t, err)

	spanID1 := pcommon.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x01}
	spanID2 := pcommon.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x02}

	traces := ptrace.NewTraces()

	// Instance 1: payment-worker-01 (v2.4.0)
	rs1 := traces.ResourceSpans().AppendEmpty()
	res1 := rs1.Resource().Attributes()
	res1.PutStr("service.name", "payment-service")
	res1.PutStr("service.version", "2.4.0")
	res1.PutStr("service.instance.id", "payment-worker-01")
	res1.PutStr("deployment.environment.name", "production")
	res1.PutStr("k8s.namespace.name", "payments")
	res1.PutStr("k8s.pod.name", "payment-worker-01")
	res1.PutStr("host.name", "worker-03")
	res1.PutStr("shared.key", "from-resource")

	s1 := rs1.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	s1.SetTraceID(traceID)
	s1.SetSpanID(spanID1)
	s1.SetName("POST /v1/payments/charge")
	s1.Status().SetCode(ptrace.StatusCodeError)
	s1.Status().SetMessage("gateway timeout")
	s1.Attributes().PutStr("http.request.method", "POST")
	s1.Attributes().PutStr("shared.key", "from-span")

	// Instance 2: payment-worker-02 (v2.3.1)
	rs2 := traces.ResourceSpans().AppendEmpty()
	res2 := rs2.Resource().Attributes()
	res2.PutStr("service.name", "payment-service")
	res2.PutStr("service.version", "2.3.1")
	res2.PutStr("service.instance.id", "payment-worker-02")
	res2.PutStr("deployment.environment.name", "production")
	res2.PutStr("k8s.namespace.name", "payments")
	res2.PutStr("k8s.pod.name", "payment-worker-02")
	res2.PutStr("host.name", "worker-07")

	s2 := rs2.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	s2.SetTraceID(traceID)
	s2.SetSpanID(spanID2)
	s2.SetParentSpanID(spanID1)
	s2.SetName("POST /v1/payments/validate")
	s2.Status().SetCode(ptrace.StatusCodeOk)
	s2.Attributes().PutStr("rpc.method", "Validate")

	handler := &getSpanDetailsHandler{
		queryService:             newMockYieldingTraces(traces),
		maxSpanDetailsPerRequest: 20,
	}

	input := types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{spanID1.String(), spanID2.String()},
	}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)
	require.NoError(t, err)
	require.Len(t, output.Spans, 2)

	// Verify instance 1
	d1 := output.Spans[0]
	assert.Equal(t, "payment-service", d1.Service)
	assert.Equal(t, "from-span", d1.Attributes["shared.key"])
	assert.Equal(t, "POST", d1.Attributes["http.request.method"])
	assert.Equal(t, map[string]any{
		"service.name":                "payment-service",
		"service.version":             "2.4.0",
		"service.instance.id":         "payment-worker-01",
		"deployment.environment.name": "production",
		"k8s.namespace.name":          "payments",
		"k8s.pod.name":                "payment-worker-01",
		"host.name":                   "worker-03",
		"shared.key":                  "from-resource",
	}, d1.ResourceAttributes)

	// Verify instance 2 (no cross-contamination from instance 1)
	d2 := output.Spans[1]
	assert.Equal(t, "payment-service", d2.Service)
	assert.Equal(t, spanID1.String(), d2.ParentSpanID)
	assert.Equal(t, "Validate", d2.Attributes["rpc.method"])
	assert.Equal(t, map[string]any{
		"service.name":                "payment-service",
		"service.version":             "2.3.1",
		"service.instance.id":         "payment-worker-02",
		"deployment.environment.name": "production",
		"k8s.namespace.name":          "payments",
		"k8s.pod.name":                "payment-worker-02",
		"host.name":                   "worker-07",
	}, d2.ResourceAttributes)

	// Verify JSON serialization contains resource_attributes
	raw, err := json.Marshal(output)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"resource_attributes"`)
}

func TestGetSpanDetailsHandler_Handle_EmptyResourceAttributes(t *testing.T) {
	traceID, err := jptrace.TraceIDFromString(testTraceID)
	require.NoError(t, err)

	spanID := pcommon.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x01}
	traces := ptrace.NewTraces()
	span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(spanID)
	span.SetName("/empty-resource")

	handler := &getSpanDetailsHandler{
		queryService:             newMockYieldingTraces(traces),
		maxSpanDetailsPerRequest: 20,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{spanID.String()},
	})
	require.NoError(t, err)
	require.Len(t, output.Spans, 1)
	assert.Empty(t, output.Spans[0].Service)
	assert.Nil(t, output.Spans[0].ResourceAttributes)

	raw, err := json.Marshal(output)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"resource_attributes"`)
}

func TestGetSpanDetailsHandler_Handle_TypedResourceAttributes(t *testing.T) {
	traceID, err := jptrace.TraceIDFromString(testTraceID)
	require.NoError(t, err)

	spanID := pcommon.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x01}
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	resAttrs := rs.Resource().Attributes()
	resAttrs.PutStr("str", "hello")
	resAttrs.PutInt("int", 42)
	resAttrs.PutBool("bool", true)
	resAttrs.PutDouble("double", 3.14)
	resAttrs.PutDouble("nan", math.NaN())
	resAttrs.PutDouble("pos_inf", math.Inf(1))
	resAttrs.PutDouble("neg_inf", math.Inf(-1))
	resAttrs.PutEmptyBytes("bytes").FromRaw([]byte{0x01, 0x02})
	slice := resAttrs.PutEmptySlice("slice")
	slice.AppendEmpty().SetStr("a")
	slice.AppendEmpty().SetInt(2)
	nested := resAttrs.PutEmptyMap("nested")
	nested.PutStr("env", "prod")

	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(spanID)
	span.SetName("/typed-resource")

	handler := &getSpanDetailsHandler{
		queryService:             newMockYieldingTraces(traces),
		maxSpanDetailsPerRequest: 20,
	}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, types.GetSpanDetailsInput{
		TraceID: testTraceID,
		SpanIDs: []string{spanID.String()},
	})
	require.NoError(t, err)
	require.Len(t, output.Spans, 1)

	got := output.Spans[0].ResourceAttributes
	assert.Equal(t, "hello", got["str"])
	assert.Equal(t, int64(42), got["int"])
	assert.Equal(t, true, got["bool"])
	assert.InDelta(t, 3.14, got["double"], 1e-9)
	assert.Equal(t, "NaN", got["nan"])
	assert.Equal(t, "Infinity", got["pos_inf"])
	assert.Equal(t, "-Infinity", got["neg_inf"])
	assert.Equal(t, []byte{0x01, 0x02}, got["bytes"])
	assert.Equal(t, []any{"a", int64(2)}, got["slice"])
	assert.Equal(t, map[string]any{"env": "prod"}, got["nested"])

	_, err = json.Marshal(output)
	require.NoError(t, err)
}
