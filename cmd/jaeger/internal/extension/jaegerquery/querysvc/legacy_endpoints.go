// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"iter"

	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// UnwrapChunksForLegacyEndpoints exists because the responses of GetTrace and FindTraces have no
// field for TraceChunk.Truncated, and only the warning that GetTraces writes into the spans tells
// their clients that a trace was cut. A chunk without spans is left out.
func UnwrapChunksForLegacyEndpoints(
	seq iter.Seq2[[]tracestore.TraceChunk, error],
) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		for chunks, err := range seq {
			if err != nil {
				if !yield(nil, err) {
					return
				}
				continue
			}
			traces := make([]ptrace.Traces, 0, len(chunks))
			for _, chunk := range chunks {
				if chunk.Spans.SpanCount() > 0 {
					traces = append(traces, chunk.Spans)
				}
			}
			if len(traces) > 0 && !yield(traces, nil) {
				return
			}
		}
	}
}
