// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

func TestUnwrapChunksForLegacyEndpoints(t *testing.T) {
	traceID := pcommon.TraceID([16]byte{1})
	newSpans := func(name string) ptrace.Traces {
		traces := ptrace.NewTraces()
		traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetName(name)
		return traces
	}
	first, second, third := newSpans("first"), newSpans("second"), newSpans("third")
	withoutSpans := tracestore.TraceChunk{TraceID: traceID, Spans: ptrace.NewTraces(), Truncated: true}
	seq := func(yield func([]tracestore.TraceChunk, error) bool) {
		_ = yield([]tracestore.TraceChunk{{TraceID: traceID, Spans: first}, withoutSpans, {TraceID: traceID, Spans: second}}, nil) &&
			yield([]tracestore.TraceChunk{withoutSpans}, nil) &&
			yield([]tracestore.TraceChunk{}, nil) &&
			yield(nil, assert.AnError) &&
			yield([]tracestore.TraceChunk{{TraceID: traceID, Spans: third}}, nil)
	}
	type result struct {
		traces []ptrace.Traces
		err    error
	}
	want := []result{
		{traces: []ptrace.Traces{first, second}},
		{err: assert.AnError},
		{traces: []ptrace.Traces{third}},
	}

	var got []result
	for traces, err := range UnwrapChunksForLegacyEndpoints(seq) {
		got = append(got, result{traces: traces, err: err})
	}
	require.Equal(t, want, got)

	// A yield after the consumer has stopped would panic.
	for stopAfter := 1; stopAfter <= len(want); stopAfter++ {
		results := 0
		for range UnwrapChunksForLegacyEndpoints(seq) {
			results++
			if results == stopAfter {
				break
			}
		}
		assert.Equal(t, stopAfter, results)
	}
}
