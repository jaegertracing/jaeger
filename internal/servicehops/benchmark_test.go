// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

const benchmarkServiceCount = 20

// benchmarkTrace builds a trace of spanCount spans in which every span has
// three children at most, and a span is in the same service as its
// parent two times out of three. A span without children is a CLIENT span, so
// the trace has nodes with inner spans, hops and synthetic nodes.
func benchmarkTrace(spanCount int) ptrace.Traces {
	spanID := func(i int) pcommon.SpanID {
		var id pcommon.SpanID
		binary.BigEndian.PutUint64(id[:], uint64(i+1))
		return id
	}
	traces := ptrace.NewTraces()
	spansOf := make([]ptrace.SpanSlice, benchmarkServiceCount)
	for service := range spansOf {
		resourceSpans := traces.ResourceSpans().AppendEmpty()
		resourceSpans.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, "service-"+strconv.Itoa(service))
		spansOf[service] = resourceSpans.ScopeSpans().AppendEmpty().Spans()
	}
	serviceOf := make([]int, spanCount)
	for i := range spanCount {
		parent := (i - 1) / 3
		if i > 0 {
			serviceOf[i] = serviceOf[parent]
			if i%3 == 0 {
				serviceOf[i] = (serviceOf[parent] + 1) % benchmarkServiceCount
			}
		}
		span := spansOf[serviceOf[i]].AppendEmpty()
		span.SetSpanID(spanID(i))
		if i > 0 {
			span.SetParentSpanID(spanID(parent))
		}
		span.SetName("operation-" + strconv.Itoa(i%50))
		span.SetStartTimestamp(pcommon.Timestamp(i))
		span.SetEndTimestamp(pcommon.Timestamp(i + spanCount))
		if 3*i+1 >= spanCount {
			span.SetKind(ptrace.SpanKindClient)
		}
	}
	return traces
}

// BenchmarkSplit shows how the time to split a trace grows with the number of
// spans. The metric ns/span is flat when the time is in proportion to it.
func BenchmarkSplit(b *testing.B) {
	for _, spanCount := range []int{10_000, 20_000, 40_000, 80_000} {
		traces := benchmarkTrace(spanCount)
		b.Run(fmt.Sprintf("spans=%d", spanCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				Split(traces)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(spanCount), "ns/span")
		})
	}
}

// The benchmark measures the paths of Split only if its trace has nodes with
// inner spans, hops and synthetic nodes.
func TestBenchmarkTrace(t *testing.T) {
	nodes := Split(benchmarkTrace(1000))
	var syntheticNodeCount, nodeWithInnerSpansCount, nodeWithParentCount int
	for _, node := range nodes {
		if node.Synthetic {
			syntheticNodeCount++
		}
		if len(node.Spans) > 1 {
			nodeWithInnerSpansCount++
		}
		if node.Parent != NoParent {
			nodeWithParentCount++
		}
	}
	require.Positive(t, syntheticNodeCount)
	require.Positive(t, nodeWithInnerSpansCount)
	require.Positive(t, nodeWithParentCount)
}
