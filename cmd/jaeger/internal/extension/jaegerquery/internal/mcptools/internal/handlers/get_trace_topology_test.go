// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
)

// findSpanByName is a test helper that looks up a TopologySpan by its SpanName field.
func findSpanByName(spans []types.TopologySpan, spanName string) *types.TopologySpan {
	for i := range spans {
		if spans[i].SpanName == spanName {
			return &spans[i]
		}
	}
	return nil
}

func TestGetTraceTopologyHandler_Handle_Success(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"
	child1SpanID := "child01"
	child2SpanID := "child02"

	spanConfigs := []spanConfig{
		{
			spanID:    rootSpanID,
			operation: "/api/checkout",
			attributes: map[string]string{
				"http.method": "GET",
			},
		},
		{
			spanID:       child1SpanID,
			parentSpanID: rootSpanID,
			operation:    "getCart",
		},
		{
			spanID:       child2SpanID,
			parentSpanID: rootSpanID,
			operation:    "processPayment",
			hasError:     true,
			errorMessage: "Payment failed",
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, traceID, output.TraceID)
	require.Len(t, output.Spans, 3)

	root := findSpanByName(output.Spans, "/api/checkout")
	require.NotNil(t, root)
	assert.Equal(t, "Ok", root.Status)

	getCart := findSpanByName(output.Spans, "getCart")
	require.NotNil(t, getCart)
	assert.Equal(t, "Ok", getCart.Status)
	assert.Equal(t, root.Path+"/"+spanIDToHex(child1SpanID), getCart.Path)

	payment := findSpanByName(output.Spans, "processPayment")
	require.NotNil(t, payment)
	assert.Equal(t, "Error", payment.Status)
	assert.Equal(t, root.Path+"/"+spanIDToHex(child2SpanID), payment.Path)
}

func TestGetTraceTopologyHandler_Handle_DepthLimit(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"
	child1SpanID := "child01"
	grandchildSpanID := "gchild1"

	spanConfigs := []spanConfig{
		{spanID: rootSpanID, operation: "/api/checkout"},
		{spanID: child1SpanID, parentSpanID: rootSpanID, operation: "getCart"},
		{spanID: grandchildSpanID, parentSpanID: child1SpanID, operation: "queryDB"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	tests := []struct {
		name                 string
		depth                int
		expectSpanNames      []string
		dontExpectNames      []string
		expectRootTruncated  int
		expectChildTruncated int
	}{
		{
			name:                 "depth 0 returns full tree",
			depth:                0,
			expectSpanNames:      []string{"/api/checkout", "getCart", "queryDB"},
			expectRootTruncated:  0,
			expectChildTruncated: 0,
		},
		{
			name:                 "depth 1 returns only root",
			depth:                1,
			expectSpanNames:      []string{"/api/checkout"},
			dontExpectNames:      []string{"getCart", "queryDB"},
			expectRootTruncated:  1, // 1 child truncated at root
			expectChildTruncated: 0,
		},
		{
			name:                 "depth 2 returns root and children",
			depth:                2,
			expectSpanNames:      []string{"/api/checkout", "getCart"},
			dontExpectNames:      []string{"queryDB"},
			expectRootTruncated:  0,
			expectChildTruncated: 1, // 1 grandchild truncated at child level
		},
		{
			name:                 "depth 3 returns full tree",
			depth:                3,
			expectSpanNames:      []string{"/api/checkout", "getCart", "queryDB"},
			expectRootTruncated:  0,
			expectChildTruncated: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := types.GetTraceTopologyInput{TraceID: traceID, Depth: tt.depth}
			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)
			require.NoError(t, err)

			byName := make(map[string]types.TopologySpan)
			for _, s := range output.Spans {
				byName[s.SpanName] = s
			}
			for _, name := range tt.expectSpanNames {
				assert.Contains(t, byName, name, "expected span %q in output", name)
			}
			for _, name := range tt.dontExpectNames {
				assert.NotContains(t, byName, name, "did not expect span %q in output", name)
			}

			// Verify TruncatedChildren counts
			if root, ok := byName["/api/checkout"]; ok {
				assert.Equal(t, tt.expectRootTruncated, root.TruncatedChildren)
			}
			if child, ok := byName["getCart"]; ok {
				assert.Equal(t, tt.expectChildTruncated, child.TruncatedChildren)
			}
		})
	}
}

func TestGetTraceTopologyHandler_Handle_MultipleChildren(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"

	spanConfigs := []spanConfig{
		{spanID: rootSpanID, operation: "root"},
		{spanID: "child01", parentSpanID: rootSpanID, operation: "child1"},
		{spanID: "child02", parentSpanID: rootSpanID, operation: "child2"},
		{spanID: "child03", parentSpanID: rootSpanID, operation: "child3"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 4)

	names := make(map[string]bool)
	for _, s := range output.Spans {
		names[s.SpanName] = true
	}
	assert.True(t, names["child1"])
	assert.True(t, names["child2"])
	assert.True(t, names["child3"])
}

func TestGetTraceTopologyHandler_Handle_DuplicateSpanIDs(t *testing.T) {
	rootHex, aHex, bHex := spanIDToHex("root001"), spanIDToHex("spanAAA"), spanIDToHex("spanBBB")
	type pathAndName struct {
		path string
		name string
	}

	tests := []struct {
		name     string
		spans    []spanConfig
		expected []pathAndName
	}{
		{
			name: "second span with the root's ID is its child",
			spans: []spanConfig{
				{spanID: "root001", operation: "root"},
				{spanID: "root001", parentSpanID: "root001", operation: "duplicate"},
			},
			expected: []pathAndName{
				{path: rootHex, name: "root"},
			},
		},
		{
			name: "span reuses the ID of its grandparent",
			spans: []spanConfig{
				{spanID: "root001", operation: "root"},
				{spanID: "spanAAA", parentSpanID: "root001", operation: "A"},
				{spanID: "spanBBB", parentSpanID: "spanAAA", operation: "B"},
				{spanID: "spanAAA", parentSpanID: "spanBBB", operation: "duplicate"},
			},
			expected: []pathAndName{
				{path: rootHex, name: "root"},
				{path: rootHex + "/" + aHex, name: "A"},
				{path: rootHex + "/" + aHex + "/" + bHex, name: "B"},
			},
		},
		{
			// The first spanAAA is kept, so A and B form a parent cycle and are walked
			// by the unreached pass; the root with the reused ID is dropped.
			name: "root reuses the ID of an earlier span",
			spans: []spanConfig{
				{spanID: "spanAAA", parentSpanID: "spanBBB", operation: "A"},
				{spanID: "spanBBB", parentSpanID: "spanAAA", operation: "B"},
				{spanID: "spanAAA", operation: "root"},
			},
			expected: []pathAndName{
				{path: bHex + "/" + aHex, name: "A"},
				{path: bHex + "/" + aHex + "/" + bHex, name: "B"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &getTraceTopologyHandler{
				queryService: newMockYieldingTraces(createTestTraceWithSpans(testTraceID, tt.spans)),
			}

			input := types.GetTraceTopologyInput{TraceID: testTraceID}
			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)
			require.NoError(t, err)
			assert.Equal(t, len(tt.spans), output.TotalSpanCount)

			actual := make([]pathAndName, 0, len(output.Spans))
			for _, s := range output.Spans {
				actual = append(actual, pathAndName{path: s.Path, name: s.SpanName})
			}
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestGetTraceTopologyHandler_DFS_SkipsVisitedSpan(t *testing.T) {
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	ss := rs.ScopeSpans().AppendEmpty()
	pos := jptrace.SpanIterPos{Resource: rs, Scope: ss}
	a := &rawSpan{spanID: "a", pos: pos, span: ss.Spans().AppendEmpty()}
	b := &rawSpan{spanID: "b", pos: pos, span: ss.Spans().AppendEmpty()}
	childrenOf := map[string][]*rawSpan{"a": {b}, "b": {a}}

	var result []types.TopologySpan
	handler := &getTraceTopologyHandler{}
	// maxSpans 0 leaves the walk unbounded; visited is what stops the a -> b -> a cycle.
	handler.dfs(a, "a", 1, 0, 0, childrenOf, map[string]struct{}{}, &result)

	require.Len(t, result, 2)
	assert.Equal(t, "a", result[0].Path)
	assert.Equal(t, "a/b", result[1].Path)
}

func TestGetTraceTopologyHandler_Handle_ComplexTree(t *testing.T) {
	traceID := testTraceID

	// Tree structure:
	//     root
	//    /    \
	//   A      B
	//  / \      \
	// C   D      E
	spanConfigs := []spanConfig{
		{spanID: "root001", operation: "root"},
		{spanID: "spanAAA", parentSpanID: "root001", operation: "A"},
		{spanID: "spanBBB", parentSpanID: "root001", operation: "B"},
		{spanID: "spanCCC", parentSpanID: "spanAAA", operation: "C"},
		{spanID: "spanDDD", parentSpanID: "spanAAA", operation: "D"},
		{spanID: "spanEEE", parentSpanID: "spanBBB", operation: "E"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 6)

	// Verify paths encode parent-child relationships.
	root := findSpanByName(output.Spans, "root")
	require.NotNil(t, root)

	nodeA := findSpanByName(output.Spans, "A")
	require.NotNil(t, nodeA)
	assert.Equal(t, root.Path+"/"+spanIDToHex("spanAAA"), nodeA.Path)

	nodeC := findSpanByName(output.Spans, "C")
	require.NotNil(t, nodeC)
	assert.Equal(t, nodeA.Path+"/"+spanIDToHex("spanCCC"), nodeC.Path)

	nodeE := findSpanByName(output.Spans, "E")
	require.NotNil(t, nodeE)
	nodeB := findSpanByName(output.Spans, "B")
	require.NotNil(t, nodeB)
	assert.Equal(t, nodeB.Path+"/"+spanIDToHex("spanEEE"), nodeE.Path)
}

func TestGetTraceTopologyHandler_Handle_PathEncoding(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"
	childSpanID := "child01"
	grandchildSpanID := "gchild1"

	spanConfigs := []spanConfig{
		{spanID: rootSpanID, operation: "root"},
		{spanID: childSpanID, parentSpanID: rootSpanID, operation: "child"},
		{spanID: grandchildSpanID, parentSpanID: childSpanID, operation: "grandchild"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 3)

	rootHex := spanIDToHex(rootSpanID)
	childHex := spanIDToHex(childSpanID)
	grandchildHex := spanIDToHex(grandchildSpanID)

	// The root span's path is just its own hex-encoded span ID.
	root := findSpanByName(output.Spans, "root")
	require.NotNil(t, root)
	assert.Equal(t, rootHex, root.Path)

	// A child appends its hex ID.
	child := findSpanByName(output.Spans, "child")
	require.NotNil(t, child)
	assert.Equal(t, rootHex+"/"+childHex, child.Path)

	// A grandchild extends further.
	grandchild := findSpanByName(output.Spans, "grandchild")
	require.NotNil(t, grandchild)
	assert.Equal(t, rootHex+"/"+childHex+"/"+grandchildHex, grandchild.Path)
}

func TestGetTraceTopologyHandler_Handle_SingleSpan(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"

	spanConfigs := []spanConfig{
		{spanID: rootSpanID, operation: "/api/simple"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, traceID, output.TraceID)
	require.Len(t, output.Spans, 1)
	assert.Equal(t, "/api/simple", output.Spans[0].SpanName)
	assert.Equal(t, spanIDToHex(rootSpanID), output.Spans[0].Path)
}

func TestGetTraceTopologyHandler_Handle_SpanKind(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"
	childSpanID := "child001"

	spanConfigs := []spanConfig{
		{spanID: rootSpanID, operation: "/api/users", spanKind: ptrace.SpanKindServer},
		{spanID: childSpanID, parentSpanID: rootSpanID, operation: "db.query", spanKind: ptrace.SpanKindClient},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 2)
	assert.Equal(t, "server", output.Spans[0].SpanKind)
	assert.Equal(t, "client", output.Spans[1].SpanKind)
}

func TestGetTraceTopologyHandler_Handle_NoAttributes(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"

	spanConfigs := []spanConfig{
		{
			spanID:    rootSpanID,
			operation: "/api/test",
			attributes: map[string]string{
				"http.method":      "GET",
				"http.status_code": "200",
				"user.id":          "12345",
			},
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 1)
	// Verify that attributes are NOT included in TopologySpan (enforced by the type).
	assert.Equal(t, "/api/test", output.Spans[0].SpanName)
	assert.Equal(t, "Ok", output.Spans[0].Status)
}

func TestGetTraceTopologyHandler_Handle_MissingTraceID(t *testing.T) {
	handler := NewGetTraceTopologyHandler(nil, 100)

	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, types.GetTraceTopologyInput{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "trace_id is required")
}

func TestGetTraceTopologyHandler_Handle_InvalidTraceID(t *testing.T) {
	handler := NewGetTraceTopologyHandler(nil, 100)

	input := types.GetTraceTopologyInput{TraceID: "invalid-trace-id"}
	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid trace_id")
}

func TestGetTraceTopologyHandler_Handle_TraceNotFound(t *testing.T) {
	mock := newMockYieldingEmpty()
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: testTraceID}
	_, _, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "trace not found")
}

func TestGetTraceTopologyHandler_Handle_QueryError(t *testing.T) {
	mock := newMockYieldingError(errors.New("database connection failed"))
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: testTraceID}
	_, _, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get trace")
	assert.Contains(t, err.Error(), "database connection failed")
}

func TestGetTraceTopologyHandler_Handle_MultipleIterations(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"
	childSpanID := "child01"

	testTrace1 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: rootSpanID, operation: "/api/root"},
	})
	testTrace2 := createTestTraceWithSpans(traceID, []spanConfig{
		{spanID: childSpanID, parentSpanID: rootSpanID, operation: "/api/child"},
	})

	mock := &mockQueryService{
		getTracesFunc: func(_ context.Context, _ querysvc.GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
			return func(yield func([]ptrace.Traces, error) bool) {
				yield([]ptrace.Traces{testTrace1}, nil)
				yield([]ptrace.Traces{testTrace2}, nil)
			}
		},
	}

	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 2)

	root := findSpanByName(output.Spans, "/api/root")
	require.NotNil(t, root)

	child := findSpanByName(output.Spans, "/api/child")
	require.NotNil(t, child)
	assert.Equal(t, spanIDToHex(rootSpanID)+"/"+spanIDToHex(childSpanID), child.Path)
}

func TestGetTraceTopologyHandler_Handle_NoRootSpan(t *testing.T) {
	traceID := testTraceID

	// All spans reference a parent that is not in the trace (orphan scenario).
	spanConfigs := []spanConfig{
		{spanID: "child01", parentSpanID: "nonexistent", operation: "orphan1"},
		{spanID: "child02", parentSpanID: "nonexistent", operation: "orphan2"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 2)

	// Orphan paths should include the missing parent hex ID as a prefix.
	missingParentHex := spanIDToHex("nonexistent")
	for _, s := range output.Spans {
		assert.Contains(t, s.Path, missingParentHex+"/", "orphan path should start with missing parent ID")
	}
}

func TestGetTraceTopologyHandler_Handle_WithOrphans(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"
	childSpanID := "child01"
	orphanSpanID := "orphan01"

	spanConfigs := []spanConfig{
		{spanID: rootSpanID, operation: "/api/root"},
		{spanID: childSpanID, parentSpanID: rootSpanID, operation: "child"},
		{spanID: orphanSpanID, parentSpanID: "nonexistent", operation: "orphan"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 3)

	root := findSpanByName(output.Spans, "/api/root")
	require.NotNil(t, root)
	assert.Equal(t, spanIDToHex(rootSpanID), root.Path)

	child := findSpanByName(output.Spans, "child")
	require.NotNil(t, child)
	assert.Equal(t, spanIDToHex(rootSpanID)+"/"+spanIDToHex(childSpanID), child.Path)

	orphan := findSpanByName(output.Spans, "orphan")
	require.NotNil(t, orphan)
	assert.Equal(t, spanIDToHex("nonexistent")+"/"+spanIDToHex(orphanSpanID), orphan.Path)
}

func TestGetTraceTopologyHandler_Handle_ErrorStatus(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"
	errorSpanID := "error01"

	spanConfigs := []spanConfig{
		{spanID: rootSpanID, operation: "/api/checkout"},
		{
			spanID:       errorSpanID,
			parentSpanID: rootSpanID,
			operation:    "processPayment",
			hasError:     true,
			errorMessage: "Payment gateway timeout",
		},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 2)

	errorSpan := findSpanByName(output.Spans, "processPayment")
	require.NotNil(t, errorSpan)
	assert.Equal(t, "Error", errorSpan.Status)
}

func TestGetTraceTopologyHandler_Handle_PreservesTimingInfo(t *testing.T) {
	traceID := testTraceID
	rootSpanID := "root001"

	spanConfigs := []spanConfig{
		{spanID: rootSpanID, operation: "/api/test"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 1)
	assert.NotEmpty(t, output.Spans[0].StartTime)
	assert.NotZero(t, output.Spans[0].DurationUs)
}

func TestGetTraceTopologyHandler_Handle_DFSOrder(t *testing.T) {
	traceID := testTraceID

	// Tree:  root -> A -> C
	//                 \-> D
	//             \-> B -> E
	// DFS order: root, A, C, D, B, E
	spanConfigs := []spanConfig{
		{spanID: "root001", operation: "root"},
		{spanID: "spanAAA", parentSpanID: "root001", operation: "A"},
		{spanID: "spanBBB", parentSpanID: "root001", operation: "B"},
		{spanID: "spanCCC", parentSpanID: "spanAAA", operation: "C"},
		{spanID: "spanDDD", parentSpanID: "spanAAA", operation: "D"},
		{spanID: "spanEEE", parentSpanID: "spanBBB", operation: "E"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)
	handler := &getTraceTopologyHandler{queryService: mock}

	input := types.GetTraceTopologyInput{TraceID: traceID, Depth: 0}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	require.Len(t, output.Spans, 6)

	// The root must come before its children; each parent before its children.
	indexOf := make(map[string]int)
	for i, s := range output.Spans {
		indexOf[s.SpanName] = i
	}
	assert.Less(t, indexOf["root"], indexOf["A"])
	assert.Less(t, indexOf["root"], indexOf["B"])
	assert.Less(t, indexOf["A"], indexOf["C"])
	assert.Less(t, indexOf["A"], indexOf["D"])
	assert.Less(t, indexOf["B"], indexOf["E"])
	// DFS: A and its subtree come before B.
	assert.Less(t, indexOf["C"], indexOf["B"])
	assert.Less(t, indexOf["D"], indexOf["B"])
}

func TestGetTraceTopologyHandler_Handle_LimitEnforced(t *testing.T) {
	traceID := testTraceID

	// Create a trace with 6 spans
	spanConfigs := []spanConfig{
		{spanID: "root001", operation: "root"},
		{spanID: "span002", parentSpanID: "root001", operation: "child1"},
		{spanID: "span003", parentSpanID: "root001", operation: "child2"},
		{spanID: "span004", parentSpanID: "span002", operation: "grandchild1"},
		{spanID: "span005", parentSpanID: "span002", operation: "grandchild2"},
		{spanID: "span006", parentSpanID: "span003", operation: "grandchild3"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)

	// Set limit to 3: the full trace is walked (for the count and correct
	// roots-first ordering) but only the first 3 spans are emitted.
	handler := &getTraceTopologyHandler{
		queryService:     mock,
		maxTopologySpans: 3,
	}

	input := types.GetTraceTopologyInput{TraceID: traceID}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	// Exactly 3 spans returned — 6-span trace with limit=3 must truncate to exactly 3
	assert.Len(t, output.Spans, 3)
	// TotalSpanCount must reflect the full trace size so callers can detect truncation.
	assert.Equal(t, 6, output.TotalSpanCount)
	assert.True(t, output.Truncated)
	// The root must be emitted first; truncation should drop trailing leaves, not the root.
	assert.Equal(t, "root", output.Spans[0].SpanName)
}

// TestGetTraceTopologyHandler_Handle_LimitPreservesRootWhenLast verifies that
// when the root span is appended after its children in OTLP iteration order,
// the topology builder still rooted the tree correctly and the root is the
// first span in the truncated output.
func TestGetTraceTopologyHandler_Handle_LimitPreservesRootWhenLast(t *testing.T) {
	traceID := testTraceID

	// Children appear before the root in iteration order, a real-world case
	// when traces are reassembled from multiple resource/scope batches.
	spanConfigs := []spanConfig{
		{spanID: "child001", parentSpanID: "root001", operation: "child1"},
		{spanID: "child002", parentSpanID: "root001", operation: "child2"},
		{spanID: "child003", parentSpanID: "root001", operation: "child3"},
		{spanID: "child004", parentSpanID: "root001", operation: "child4"},
		{spanID: "root001", operation: "root"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceTopologyHandler{
		queryService:     mock,
		maxTopologySpans: 3,
	}

	input := types.GetTraceTopologyInput{TraceID: traceID}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Len(t, output.Spans, 3)
	assert.Equal(t, 5, output.TotalSpanCount)
	// Root must come first in DFS order even though it was appended last in the trace.
	assert.Equal(t, "root", output.Spans[0].SpanName)
	// Path of the root span is just its own ID, no orphan parent prefix.
	assert.NotContains(t, output.Spans[0].Path, "/")
}

// TestGetTraceTopologyHandler_Handle_LimitDropsLaterRoot verifies that when the
// first root's subtree fills the limit, a later root is omitted entirely.
func TestGetTraceTopologyHandler_Handle_LimitDropsLaterRoot(t *testing.T) {
	traceID := testTraceID

	spanConfigs := []spanConfig{
		{spanID: "root001", operation: "rootA"},
		{spanID: "span002", parentSpanID: "root001", operation: "childA1"},
		{spanID: "span003", parentSpanID: "root001", operation: "childA2"},
		{spanID: "root002", operation: "rootB"},
		{spanID: "span004", parentSpanID: "root002", operation: "childB1"},
	}

	testTrace := createTestTraceWithSpans(traceID, spanConfigs)
	mock := newMockYieldingTraces(testTrace)

	handler := &getTraceTopologyHandler{
		queryService:     mock,
		maxTopologySpans: 3,
	}

	input := types.GetTraceTopologyInput{TraceID: traceID}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, 5, output.TotalSpanCount)
	names := make([]string, 0, len(output.Spans))
	for _, s := range output.Spans {
		names = append(names, s.SpanName)
		assert.Zero(t, s.TruncatedChildren)
	}
	assert.Equal(t, []string{"rootA", "childA1", "childA2"}, names)
}

func TestGetTraceTopologyHandler_Handle_ParentCycle(t *testing.T) {
	// Each span's parent is the other, so neither is a root.
	spanConfigs := []spanConfig{
		{spanID: "spanA01", parentSpanID: "spanB01", operation: "a"},
		{spanID: "spanB01", parentSpanID: "spanA01", operation: "b"},
	}
	handler := &getTraceTopologyHandler{
		queryService:     newMockYieldingTraces(createTestTraceWithSpans(testTraceID, spanConfigs)),
		maxTopologySpans: 20,
	}

	input := types.GetTraceTopologyInput{TraceID: testTraceID}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, 2, output.TotalSpanCount)
	require.Len(t, output.Spans, 2)
	a, b := spanIDToHex("spanA01"), spanIDToHex("spanB01")
	assert.Equal(t, b+"/"+a, output.Spans[0].Path)
	assert.Equal(t, b+"/"+a+"/"+b, output.Spans[1].Path)
}

func TestGetTraceTopologyHandler_Handle_SelfParent(t *testing.T) {
	spanConfigs := []spanConfig{
		{spanID: "spanA01", parentSpanID: "spanA01", operation: "a"},
	}
	handler := &getTraceTopologyHandler{
		queryService:     newMockYieldingTraces(createTestTraceWithSpans(testTraceID, spanConfigs)),
		maxTopologySpans: 20,
	}

	input := types.GetTraceTopologyInput{TraceID: testTraceID}
	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

	require.NoError(t, err)
	assert.Equal(t, 1, output.TotalSpanCount)
	require.Len(t, output.Spans, 1)
	a := spanIDToHex("spanA01")
	assert.Equal(t, a+"/"+a, output.Spans[0].Path)
}

func TestGetTraceTopologyHandler_Handle_UnreachedSpans(t *testing.T) {
	// A normal tree plus two parent cycles. The span IDs sort in the order the spans
	// are created, so the order is the same whether start times or IDs decide it.
	spanConfigs := []spanConfig{
		{spanID: "root001", operation: "root"},
		{spanID: "root002", parentSpanID: "root001", operation: "child"},
		{spanID: "root003", parentSpanID: "root002", operation: "grandchild"},
		{spanID: "spanA01", parentSpanID: "spanB01", operation: "a"},
		{spanID: "spanB01", parentSpanID: "spanA01", operation: "b"},
		{spanID: "spanX01", parentSpanID: "spanY01", operation: "x"},
		{spanID: "spanY01", parentSpanID: "spanX01", operation: "y"},
	}

	tests := []struct {
		name     string
		depth    int
		maxSpans int
		expected []string
	}{
		{name: "cycles walked after the tree", maxSpans: 20, expected: []string{"root", "child", "grandchild", "a", "b", "x", "y"}},
		{name: "span limit still applies", maxSpans: 4, expected: []string{"root", "child", "grandchild", "a"}},
		// child, grandchild and b are cut by the depth limit and are not pulled back in.
		{name: "depth limit is not undone", depth: 1, maxSpans: 20, expected: []string{"root", "a", "x"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &getTraceTopologyHandler{
				queryService:     newMockYieldingTraces(createTestTraceWithSpans(testTraceID, spanConfigs)),
				maxTopologySpans: tt.maxSpans,
			}

			input := types.GetTraceTopologyInput{TraceID: testTraceID, Depth: tt.depth}
			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

			require.NoError(t, err)
			assert.Equal(t, len(spanConfigs), output.TotalSpanCount)
			names := make([]string, 0, len(output.Spans))
			for _, s := range output.Spans {
				names = append(names, s.SpanName)
			}
			assert.Equal(t, tt.expected, names)
		})
	}
}

func TestGetTraceTopologyHandler_Handle_UnreachedSpansTruncatedChildren(t *testing.T) {
	// At the depth limit, TruncatedChildren counts the children left out of the
	// output. A child that closes a cycle is already in the output, so it is not counted.
	tests := []struct {
		name      string
		spans     []spanConfig
		depth     int
		names     []string
		truncated []int
	}{
		{
			name:      "self-parent span is not its own cut child",
			spans:     []spanConfig{{spanID: "spanA01", parentSpanID: "spanA01", operation: "a"}},
			depth:     1,
			names:     []string{"a"},
			truncated: []int{0},
		},
		{
			name: "cycle closed at the depth limit",
			spans: []spanConfig{
				{spanID: "spanA01", parentSpanID: "spanB01", operation: "a"},
				{spanID: "spanB01", parentSpanID: "spanA01", operation: "b"},
			},
			depth:     2,
			names:     []string{"a", "b"},
			truncated: []int{0, 0},
		},
		{
			name: "cycle cut by the depth limit",
			spans: []spanConfig{
				{spanID: "spanA01", parentSpanID: "spanB01", operation: "a"},
				{spanID: "spanB01", parentSpanID: "spanA01", operation: "b"},
			},
			depth:     1,
			names:     []string{"a"},
			truncated: []int{1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &getTraceTopologyHandler{
				queryService:     newMockYieldingTraces(createTestTraceWithSpans(testTraceID, tt.spans)),
				maxTopologySpans: 20,
			}

			input := types.GetTraceTopologyInput{TraceID: testTraceID, Depth: tt.depth}
			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

			require.NoError(t, err)
			names := make([]string, 0, len(output.Spans))
			truncated := make([]int, 0, len(output.Spans))
			for _, s := range output.Spans {
				names = append(names, s.SpanName)
				truncated = append(truncated, s.TruncatedChildren)
			}
			assert.Equal(t, tt.names, names)
			assert.Equal(t, tt.truncated, truncated)
		})
	}
}

func TestGetTraceTopologyHandler_Handle_UnreachedSpansStartTimeOrder(t *testing.T) {
	// The spans are created in span ID order, so walking them in input order or in ID
	// order would give a different result. The start times decide the order.
	a, b, c := spanIDToHex("spanA01"), spanIDToHex("spanB01"), spanIDToHex("spanC01")
	x, y := spanIDToHex("spanX01"), spanIDToHex("spanY01")

	tests := []struct {
		name       string
		spans      []spanConfig
		startOrder []string
		names      []string
		paths      []string
	}{
		{
			name: "cycle that starts earlier is walked first",
			spans: []spanConfig{
				{spanID: "spanA01", parentSpanID: "spanB01", operation: "a"},
				{spanID: "spanB01", parentSpanID: "spanA01", operation: "b"},
				{spanID: "spanX01", parentSpanID: "spanY01", operation: "x"},
				{spanID: "spanY01", parentSpanID: "spanX01", operation: "y"},
			},
			startOrder: []string{"spanX01", "spanY01", "spanA01", "spanB01"},
			names:      []string{"x", "y", "a", "b"},
			paths:      []string{y + "/" + x, y + "/" + x + "/" + y, b + "/" + a, b + "/" + a + "/" + b},
		},
		{
			name: "span hanging off a cycle that starts before it is listed first",
			spans: []spanConfig{
				{spanID: "spanA01", parentSpanID: "spanB01", operation: "a"},
				{spanID: "spanB01", parentSpanID: "spanA01", operation: "b"},
				{spanID: "spanC01", parentSpanID: "spanA01", operation: "c"},
			},
			startOrder: []string{"spanC01", "spanA01", "spanB01"},
			names:      []string{"c", "a", "b"},
			paths:      []string{a + "/" + c, b + "/" + a, b + "/" + a + "/" + b},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := withStartOrder(createTestTraceWithSpans(testTraceID, tt.spans), tt.startOrder...)
			handler := &getTraceTopologyHandler{
				queryService:     newMockYieldingTraces(td),
				maxTopologySpans: 20,
			}

			input := types.GetTraceTopologyInput{TraceID: testTraceID}
			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

			require.NoError(t, err)
			names := make([]string, 0, len(output.Spans))
			paths := make([]string, 0, len(output.Spans))
			for _, s := range output.Spans {
				names = append(names, s.SpanName)
				paths = append(paths, s.Path)
			}
			assert.Equal(t, tt.names, names)
			assert.Equal(t, tt.paths, paths)
		})
	}
}

// withStartOrder gives the listed spans start times one second apart, in the given
// order, so the start-time order can differ from the order the spans were created in.
func withStartOrder(td ptrace.Traces, spanIDs ...string) ptrace.Traces {
	rank := make(map[string]int, len(spanIDs))
	for i, id := range spanIDs {
		rank[spanIDToHex(id)] = i
	}
	base := pcommon.NewTimestampFromTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
	for _, rs := range td.ResourceSpans().All() {
		for _, ss := range rs.ScopeSpans().All() {
			for _, span := range ss.Spans().All() {
				if i, ok := rank[span.SpanID().String()]; ok {
					start := base + pcommon.Timestamp(time.Duration(i)*time.Second)
					span.SetStartTimestamp(start)
					span.SetEndTimestamp(start + pcommon.Timestamp(time.Millisecond))
				}
			}
		}
	}
	return td
}

// chainOfSpans returns a root followed by n-1 children of it.
func chainOfSpans(n int) []spanConfig {
	spans := []spanConfig{{spanID: "root001", operation: "root"}}
	for i := 1; i < n; i++ {
		spans = append(spans, spanConfig{spanID: fmt.Sprintf("s%06d", i), parentSpanID: "root001", operation: "child"})
	}
	return spans
}

func TestGetTraceTopologyHandler_Handle_MaxSpans(t *testing.T) {
	tests := []struct {
		name             string
		traceSpans       int
		maxTopologySpans int
		maxSpans         int
		expectedSpans    int
		expectedTrunc    bool
	}{
		{name: "default without a server cap", traceSpans: 250, expectedSpans: defaultTopologySpans, expectedTrunc: true},
		{name: "request without a server cap is not reduced", traceSpans: 250, maxSpans: 5000, expectedSpans: 250},
		{name: "default under the server cap", traceSpans: 250, maxTopologySpans: 1000, expectedSpans: defaultTopologySpans, expectedTrunc: true},
		{name: "default returns a smaller trace whole", traceSpans: 40, maxTopologySpans: 1000, expectedSpans: 40},
		{name: "server cap below the default", traceSpans: 250, maxTopologySpans: 50, expectedSpans: 50, expectedTrunc: true},
		{name: "larger request", traceSpans: 250, maxTopologySpans: 1000, maxSpans: 300, expectedSpans: 250},
		{name: "request above the server cap is reduced", traceSpans: 250, maxTopologySpans: 220, maxSpans: 300, expectedSpans: 220, expectedTrunc: true},
		{name: "smaller request", traceSpans: 250, maxTopologySpans: 1000, maxSpans: 5, expectedSpans: 5, expectedTrunc: true},
		{name: "request equal to the trace size", traceSpans: 5, maxTopologySpans: 1000, maxSpans: 5, expectedSpans: 5},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &getTraceTopologyHandler{
				queryService:     newMockYieldingTraces(createTestTraceWithSpans(testTraceID, chainOfSpans(tt.traceSpans))),
				maxTopologySpans: tt.maxTopologySpans,
			}

			input := types.GetTraceTopologyInput{TraceID: testTraceID, MaxSpans: tt.maxSpans}
			_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

			require.NoError(t, err)
			assert.Equal(t, tt.traceSpans, output.TotalSpanCount)
			assert.Len(t, output.Spans, tt.expectedSpans)
			assert.Equal(t, tt.expectedTrunc, output.Truncated)
			assert.Equal(t, "root", output.Spans[0].SpanName)
		})
	}
}

// TestGetTraceTopologyHandler_Handle_TruncatedIgnoresDepthCut covers max_spans left at the
// default, equal to what the depth cut returns, and above the whole trace.
func TestGetTraceTopologyHandler_Handle_TruncatedIgnoresDepthCut(t *testing.T) {
	handler := &getTraceTopologyHandler{
		queryService:     newMockYieldingTraces(createTestTraceWithSpans(testTraceID, chainOfSpans(5))),
		maxTopologySpans: 1000,
	}

	for _, maxSpans := range []int{0, 1, 50} {
		input := types.GetTraceTopologyInput{TraceID: testTraceID, Depth: 1, MaxSpans: maxSpans}
		_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

		require.NoError(t, err)
		require.Len(t, output.Spans, 1)
		assert.Equal(t, 4, output.Spans[0].TruncatedChildren)
		assert.False(t, output.Truncated, "max_spans=%d: a depth cut is reported by truncated_children, not truncated", maxSpans)
	}
}

// TestGetTraceTopologyHandler_Handle_TruncatedAtUnreachedSpans covers a cap that the
// tree fills exactly while a parent cycle is still left: the cycle is cut, not the tree.
func TestGetTraceTopologyHandler_Handle_TruncatedAtUnreachedSpans(t *testing.T) {
	spanConfigs := []spanConfig{
		{spanID: "root001", operation: "root"},
		{spanID: "root002", parentSpanID: "root001", operation: "child"},
		{spanID: "spanA01", parentSpanID: "spanB01", operation: "a"},
		{spanID: "spanB01", parentSpanID: "spanA01", operation: "b"},
	}
	handler := &getTraceTopologyHandler{
		queryService:     newMockYieldingTraces(createTestTraceWithSpans(testTraceID, spanConfigs)),
		maxTopologySpans: 1000,
	}

	for maxSpans, expectedTrunc := range map[int]bool{2: true, 4: false} {
		input := types.GetTraceTopologyInput{TraceID: testTraceID, MaxSpans: maxSpans}
		_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, input)

		require.NoError(t, err)
		assert.Len(t, output.Spans, maxSpans)
		assert.Equal(t, expectedTrunc, output.Truncated, "max_spans=%d", maxSpans)
	}
}

func TestGetTraceTopologyHandler_Handle_NegativeMaxSpans(t *testing.T) {
	handler := NewGetTraceTopologyHandler(nil, 1000)

	input := types.GetTraceTopologyInput{TraceID: testTraceID, MaxSpans: -1}
	_, _, err := handler(context.Background(), &mcp.CallToolRequest{}, input)

	require.ErrorContains(t, err, "max_spans must not be negative")
}
