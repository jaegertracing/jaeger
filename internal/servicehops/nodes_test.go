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
func TestSplit_ParentCycle(t *testing.T) {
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
	assert.True(t, nodes[0].Caller.IsEmpty())
}
