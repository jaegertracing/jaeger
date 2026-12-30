// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"iter"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// loadTraces is the only caller of tracestore.Reader.GetTraces in the query service, so that every
// load of traces by ID has to state its limit on spans per trace. The limit must be above 0, and
// math.MaxInt means no limit.
func (QueryService) loadTraces(
	ctx context.Context,
	reader tracestore.Reader,
	traceIDs []tracestore.GetTraceParams,
	maxSpansPerTrace int,
) iter.Seq2[[]tracestore.TraceChunk, error] {
	// Stopping a reader that was asked for several traces would lose the traces after the
	// truncated one.
	stopWhenTruncated := len(traceIDs) == 1
	return limitSpansPerTrace(
		stopWhenDone(
			ctx,
			reader.GetTraces(ctx, traceIDs...),
		),
		maxSpansPerTrace,
		stopWhenTruncated,
	)
}

// limitSpansPerTrace converts the output of a reader to chunks, drops the spans of each trace
// above maxSpansPerTrace, and sets Truncated on the last chunk of a trace that lost spans. With
// stopWhenTruncated, seq is not asked for more once a trace is truncated.
//
// When the last trace of a batch has reached the limit exactly, the chunks of that batch are held
// until the next spans, or the end, show whether the trace has more spans. The whole batch is held,
// because an interceptor must receive the batches as the reader made them. The held chunks are
// returned before an error of the reader, and are then not marked if the trace continues after it.
func limitSpansPerTrace(
	seq iter.Seq2[[]ptrace.Traces, error],
	maxSpansPerTrace int,
	stopWhenTruncated bool,
) iter.Seq2[[]tracestore.TraceChunk, error] {
	return func(yield func([]tracestore.TraceChunk, error) bool) {
		var (
			traceID          pcommon.TraceID
			seenSpanCount    int
			isTraceTruncated bool
			heldChunks       []tracestore.TraceChunk
		)
		for batch, err := range seq {
			if err != nil {
				if len(heldChunks) > 0 && !yield(heldChunks, nil) {
					return
				}
				heldChunks = nil
				if !yield(nil, err) {
					return
				}
				continue
			}
			chunks := make([]tracestore.TraceChunk, 0, len(batch))
			for _, spans := range batch {
				incomingSpanCount := spans.SpanCount()
				if incomingSpanCount == 0 {
					continue
				}
				if id := jptrace.GetTraceID(spans); id != traceID {
					traceID, seenSpanCount, isTraceTruncated = id, 0, false
				}
				if isTraceTruncated {
					continue
				}
				remainingSpanCount := maxSpansPerTrace - seenSpanCount
				if incomingSpanCount <= remainingSpanCount {
					chunks = append(chunks, tracestore.TraceChunk{TraceID: traceID, Spans: spans})
					seenSpanCount += incomingSpanCount
					continue
				}
				isTraceTruncated = true
				switch {
				case remainingSpanCount > 0:
					chunk := tracestore.TraceChunk{TraceID: traceID, Spans: ptrace.NewTraces(), Truncated: true}
					jptrace.CopySpansUpToLimit(chunk.Spans, spans, remainingSpanCount)
					chunks = append(chunks, chunk)
				case len(chunks) > 0:
					chunks[len(chunks)-1].Truncated = true
				case len(heldChunks) > 0:
					heldChunks[len(heldChunks)-1].Truncated = true
				default:
					// The last chunk of the trace was returned before an error of the reader.
				}
			}
			if len(chunks) == 0 && !isTraceTruncated {
				continue // a batch without spans does not show whether the trace has more
			}
			if len(heldChunks) > 0 && !yield(heldChunks, nil) {
				return
			}
			heldChunks = nil
			if seenSpanCount == maxSpansPerTrace && !isTraceTruncated {
				heldChunks = chunks
			} else if len(chunks) > 0 && !yield(chunks, nil) {
				return
			}
			if isTraceTruncated && stopWhenTruncated {
				return
			}
		}
		if len(heldChunks) > 0 {
			yield(heldChunks, nil)
		}
	}
}

// AggregateTraceChunks merges the chunks of each trace into one chunk, for the consumers that need every
// span of a trace at once. It modifies the spans of the first chunk of each trace, so the caller must
// not use the chunks of seq afterwards. The result is Truncated when any of the merged chunks is. A
// trace without spans is left out. After an error, only the trace that was being merged is still
// returned, without the spans that the error cut off.
func AggregateTraceChunks(seq iter.Seq2[[]tracestore.TraceChunk, error]) iter.Seq2[tracestore.TraceChunk, error] {
	return func(yield func(tracestore.TraceChunk, error) bool) {
		trace := tracestore.TraceChunk{Spans: ptrace.NewTraces()}
		for chunks, err := range seq {
			if err != nil {
				if !yield(tracestore.TraceChunk{}, err) {
					return
				}
				break
			}
			for _, chunk := range chunks {
				if chunk.TraceID == trace.TraceID {
					jptrace.MergeTraces(trace.Spans, chunk.Spans)
					trace.Truncated = trace.Truncated || chunk.Truncated
					continue
				}
				if trace.Spans.SpanCount() > 0 && !yield(trace, nil) {
					return
				}
				trace = chunk
			}
		}
		if trace.Spans.SpanCount() > 0 {
			yield(trace, nil)
		}
	}
}
