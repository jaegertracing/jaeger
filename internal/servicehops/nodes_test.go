// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

func TestSplit_EmptyTrace(t *testing.T) {
	assert.Empty(t, Split(ptrace.NewTraces()))
}

// A cycle of parent span IDs is malformed input that no fixture covers. The
// test checks that Split ends and puts every span in a node.
func TestSplit_ParentCycleInOneService(t *testing.T) {
	id1, id2, id3 := pcommon.SpanID{1}, pcommon.SpanID{2}, pcommon.SpanID{3}
	traces := ptrace.NewTraces()
	resourceSpans := traces.ResourceSpans().AppendEmpty()
	resourceSpans.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, "A")
	spans := resourceSpans.ScopeSpans().AppendEmpty().Spans()
	// Spans 1 and 2 are each the parent of the other, and span 3 hangs off span 2.
	for _, ids := range [][2]pcommon.SpanID{{id3, id2}, {id1, id2}, {id2, id1}} {
		span := spans.AppendEmpty()
		span.SetSpanID(ids[0])
		span.SetParentSpanID(ids[1])
	}

	nodes := Split(traces)
	require.Len(t, nodes, 1)
	assert.Equal(t, []pcommon.SpanID{id1, id2, id3}, nodes[0].Spans)
	assert.Equal(t, NoParent, nodes[0].Parent)
	assert.True(t, nodes[0].CallerSpan.IsEmpty())
}

// A span that repeats the ID of the entry span of its node must not make the
// node its own parent.
func TestSplit_RepeatedSpanID(t *testing.T) {
	id1, id2 := pcommon.SpanID{1}, pcommon.SpanID{2}
	traces := ptrace.NewTraces()
	resourceSpans := traces.ResourceSpans().AppendEmpty()
	resourceSpans.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, "A")
	spans := resourceSpans.ScopeSpans().AppendEmpty().Spans()
	// The last span, which has no parent, is the one that the ID 1 resolves to.
	for _, ids := range [][2]pcommon.SpanID{{id1, id2}, {id2, id1}, {id1, {}}} {
		span := spans.AppendEmpty()
		span.SetSpanID(ids[0])
		span.SetParentSpanID(ids[1])
	}

	nodes := Split(traces)
	require.Len(t, nodes, 1)
	assert.Equal(t, NoParent, nodes[0].Parent)
	assert.Empty(t, Links(nodes, DerivationByName(LinksByService)))
}

// A cycle of parent span IDs that crosses services must not become a cycle of
// nodes: one of the two spans is treated as a span without a parent.
func TestSplit_ParentCycleAcrossServices(t *testing.T) {
	id1, id2 := pcommon.SpanID{1}, pcommon.SpanID{2}
	traces := ptrace.NewTraces()
	for _, spec := range []struct {
		service  string
		id       pcommon.SpanID
		parentID pcommon.SpanID
	}{
		{service: "A", id: id1, parentID: id2},
		{service: "B", id: id2, parentID: id1},
	} {
		resourceSpans := traces.ResourceSpans().AppendEmpty()
		resourceSpans.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, spec.service)
		span := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetSpanID(spec.id)
		span.SetParentSpanID(spec.parentID)
	}

	nodes := Split(traces)
	require.Len(t, nodes, 2)
	// Span 1 is read first, so the cycle is found when the walk returns to it.
	assert.Equal(t, NoParent, nodes[0].Parent)
	assert.Equal(t, 0, nodes[1].Parent)
	assert.Equal(t, id1, nodes[1].CallerSpan)
	links := Links(nodes, DerivationByName(LinksByService))
	assert.Equal(t, []Link{{Caller: NodeKey{"A"}, Callee: NodeKey{"B"}, Hops: 1}}, links)
}
