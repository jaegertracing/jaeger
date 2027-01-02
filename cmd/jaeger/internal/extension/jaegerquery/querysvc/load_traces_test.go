// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"fmt"
	"iter"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

var (
	traceIDA = pcommon.TraceID([16]byte{0xa})
	traceIDB = pcommon.TraceID([16]byte{0xb})
)

// spansOf returns one ptrace.Traces with the given span IDs of one trace.
func spansOf(traceID pcommon.TraceID, spanIDs ...byte) ptrace.Traces {
	traces := ptrace.NewTraces()
	spans := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for _, spanID := range spanIDs {
		span := spans.AppendEmpty()
		span.SetTraceID(traceID)
		span.SetSpanID(pcommon.SpanID([8]byte{spanID}))
	}
	return traces
}

// describeChunk writes a chunk as the first byte of its trace ID, its span IDs, and "truncated"
// when it is, so that a test can compare whole results.
func describeChunk(chunk tracestore.TraceChunk) string {
	var spanIDs []byte
	for _, span := range jptrace.SpanIter(chunk.Spans) {
		spanIDs = append(spanIDs, span.SpanID()[0])
	}
	description := fmt.Sprintf("%x%v", chunk.TraceID[0], spanIDs)
	if chunk.Truncated {
		description += " truncated"
	}
	return description
}

// describeChunks reads seq to its end and describes each slice of chunks, or the error in its place.
func describeChunks(seq iter.Seq2[[]tracestore.TraceChunk, error]) [][]string {
	var slices [][]string
	for chunks, err := range seq {
		if err != nil {
			slices = append(slices, []string{err.Error()})
			continue
		}
		descriptions := []string{}
		for _, chunk := range chunks {
			descriptions = append(descriptions, describeChunk(chunk))
		}
		slices = append(slices, descriptions)
	}
	return slices
}

func TestLimitSpansPerTrace(t *testing.T) {
	tests := []struct {
		name              string
		maxSpansPerTrace  int
		stopWhenTruncated bool
		batches           [][]ptrace.Traces
		err               error
		want              [][]string
		wantPulledBatches int
	}{
		{
			name:             "no batches",
			maxSpansPerTrace: 3,
		},
		{
			name:             "elements without spans are dropped",
			maxSpansPerTrace: 3,
			batches: [][]ptrace.Traces{
				{},
				{ptrace.NewTraces()},
				{spansOf(traceIDA), spansOf(traceIDA, 1)},
			},
			want:              [][]string{{"a[1]"}},
			wantPulledBatches: 3,
		},
		{
			name:             "no limit",
			maxSpansPerTrace: math.MaxInt,
			batches: [][]ptrace.Traces{
				{spansOf(traceIDA, 1, 2), spansOf(traceIDA, 3)},
				{spansOf(traceIDA, 4), spansOf(traceIDB, 1)},
			},
			want:              [][]string{{"a[1 2]", "a[3]"}, {"a[4]", "b[1]"}},
			wantPulledBatches: 2,
		},
		{
			name:              "one below the limit",
			maxSpansPerTrace:  3,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1)}, {spansOf(traceIDA, 2)}},
			want:              [][]string{{"a[1]"}, {"a[2]"}},
			wantPulledBatches: 2,
		},
		{
			name:              "exactly at the limit",
			maxSpansPerTrace:  3,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3)}},
			want:              [][]string{{"a[1 2]"}, {"a[3]"}},
			wantPulledBatches: 2,
		},
		{
			name:              "exactly at the limit before an element without spans",
			maxSpansPerTrace:  2,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {ptrace.NewTraces()}},
			want:              [][]string{{"a[1 2]"}},
			wantPulledBatches: 2,
		},
		{
			name:              "one above the limit in the next batch",
			maxSpansPerTrace:  3,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2, 3)}, {spansOf(traceIDA, 4)}},
			want:              [][]string{{"a[1 2 3] truncated"}},
			wantPulledBatches: 2,
		},
		{
			name:              "one element holds more spans than the limit",
			maxSpansPerTrace:  3,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2, 3, 4)}},
			want:              [][]string{{"a[1 2 3] truncated"}},
			wantPulledBatches: 1,
		},
		{
			name:              "the limit falls inside a later element",
			maxSpansPerTrace:  3,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2), spansOf(traceIDA, 3, 4)}},
			want:              [][]string{{"a[1 2]", "a[3] truncated"}},
			wantPulledBatches: 1,
		},
		{
			name:             "every trace has its own limit",
			maxSpansPerTrace: 2,
			batches: [][]ptrace.Traces{
				{spansOf(traceIDA, 1), spansOf(traceIDA, 2)},
				{spansOf(traceIDA, 3)},
				{spansOf(traceIDA, 4), spansOf(traceIDB, 1, 2)},
			},
			want:              [][]string{{"a[1]", "a[2] truncated"}, {"b[1 2]"}},
			wantPulledBatches: 3,
		},
		{
			name:              "a trace at the limit is returned when the next trace starts",
			maxSpansPerTrace:  2,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDB, 1)}},
			want:              [][]string{{"a[1 2]"}, {"b[1]"}},
			wantPulledBatches: 2,
		},
		{
			name:              "stops at the first span above the limit",
			maxSpansPerTrace:  2,
			stopWhenTruncated: true,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3)}, {spansOf(traceIDA, 4)}},
			want:              [][]string{{"a[1 2] truncated"}},
			wantPulledBatches: 2,
		},
		{
			name:              "does not stop at the limit",
			maxSpansPerTrace:  2,
			stopWhenTruncated: true,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1)}, {spansOf(traceIDA, 2)}},
			want:              [][]string{{"a[1]"}, {"a[2]"}},
			wantPulledBatches: 2,
		},
		{
			name:              "stops when the limit falls between two elements of one batch",
			maxSpansPerTrace:  2,
			stopWhenTruncated: true,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2), spansOf(traceIDA, 3)}, {spansOf(traceIDA, 4)}},
			want:              [][]string{{"a[1 2] truncated"}},
			wantPulledBatches: 1,
		},
		{
			name:              "a held chunk is returned before an error",
			maxSpansPerTrace:  2,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}},
			err:               assert.AnError,
			want:              [][]string{{"a[1 2]"}, {assert.AnError.Error()}},
			wantPulledBatches: 1,
		},
		{
			name:             "one above the limit in the same batch",
			maxSpansPerTrace: 2,
			batches: [][]ptrace.Traces{
				{spansOf(traceIDA, 1, 2), spansOf(traceIDA, 3), spansOf(traceIDB, 1)},
			},
			want:              [][]string{{"a[1 2] truncated", "b[1]"}},
			wantPulledBatches: 1,
		},
		{
			name:             "a batch is held whole and only its last chunk is marked",
			maxSpansPerTrace: 2,
			batches: [][]ptrace.Traces{
				{spansOf(traceIDB, 1, 2), spansOf(traceIDA, 1), spansOf(traceIDA, 2)},
				{ptrace.NewTraces()},
				{spansOf(traceIDA, 3)},
			},
			want:              [][]string{{"b[1 2]", "a[1]", "a[2] truncated"}},
			wantPulledBatches: 3,
		},
		{
			name:              "an error with no held chunk",
			maxSpansPerTrace:  2,
			batches:           [][]ptrace.Traces{{spansOf(traceIDA, 1)}},
			err:               assert.AnError,
			want:              [][]string{{"a[1]"}, {assert.AnError.Error()}},
			wantPulledBatches: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pulledBatches := 0
			seq := func(yield func([]ptrace.Traces, error) bool) {
				for _, batch := range test.batches {
					pulledBatches++
					if !yield(batch, nil) {
						return
					}
				}
				if test.err != nil {
					yield(nil, test.err)
				}
			}
			got := describeChunks(limitSpansPerTrace(seq, test.maxSpansPerTrace, test.stopWhenTruncated))
			assert.Equal(t, test.want, got)
			assert.Equal(t, test.wantPulledBatches, pulledBatches)
		})
	}
}

// TestLimitSpansPerTrace_ConsumerStops covers each place where the consumer can stop. A yield after
// that would panic.
func TestLimitSpansPerTrace_ConsumerStops(t *testing.T) {
	seq := func(yield func([]ptrace.Traces, error) bool) {
		_ = yield([]ptrace.Traces{spansOf(traceIDA, 1)}, nil) &&
			yield([]ptrace.Traces{spansOf(traceIDA, 2)}, nil) &&
			yield(nil, assert.AnError) &&
			yield([]ptrace.Traces{spansOf(traceIDB, 1, 2)}, nil) &&
			yield([]ptrace.Traces{spansOf(traceIDA, 3, 4)}, nil)
	}
	want := [][]string{{"a[1]"}, {"a[2]"}, {assert.AnError.Error()}, {"b[1 2]"}, {"a[3 4]"}}
	require.Equal(t, want, describeChunks(limitSpansPerTrace(seq, 2, false)))

	for stopAfter := 1; stopAfter <= len(want); stopAfter++ {
		t.Run(fmt.Sprintf("after result %d", stopAfter), func(t *testing.T) {
			results := 0
			for range limitSpansPerTrace(seq, 2, false) {
				results++
				if results == stopAfter {
					break
				}
			}
			assert.Equal(t, stopAfter, results)
		})
	}
}

// TestLimitSpansPerTrace_TraceContinuesAfterAnError covers a reader that breaks its contract and
// continues after an error, when the chunk that would be marked was already returned.
func TestLimitSpansPerTrace_TraceContinuesAfterAnError(t *testing.T) {
	seq := func(yield func([]ptrace.Traces, error) bool) {
		_ = yield([]ptrace.Traces{spansOf(traceIDA, 1, 2)}, nil) &&
			yield(nil, assert.AnError) &&
			yield([]ptrace.Traces{spansOf(traceIDA, 3)}, nil)
	}
	want := [][]string{{"a[1 2]"}, {assert.AnError.Error()}}
	assert.Equal(t, want, describeChunks(limitSpansPerTrace(seq, 2, false)))
}

// TestLimitSpansPerTrace_LeavesTheInputUnchanged covers a trace that is cut inside an element, so
// that a storage which kept the element would still hold the whole trace.
func TestLimitSpansPerTrace_LeavesTheInputUnchanged(t *testing.T) {
	first, second := spansOf(traceIDA, 1, 2), spansOf(traceIDA, 3, 4)
	got := describeChunks(limitSpansPerTrace(traceBatches([]ptrace.Traces{first, second}), 3, false))
	assert.Equal(t, [][]string{{"a[1 2]", "a[3] truncated"}}, got)
	assert.Equal(t, spansOf(traceIDA, 1, 2), first)
	assert.Equal(t, spansOf(traceIDA, 3, 4), second)
}

func TestLoadTraces_StopsTheReaderOnlyForOneTraceID(t *testing.T) {
	tests := []struct {
		name     string
		traceIDs []tracestore.GetTraceParams
		want     [][]string
	}{
		{
			name:     "one trace ID",
			traceIDs: []tracestore.GetTraceParams{{TraceID: traceIDA}},
			want:     [][]string{{"a[1] truncated"}},
		},
		{
			name:     "several trace IDs",
			traceIDs: []tracestore.GetTraceParams{{TraceID: traceIDA}, {TraceID: traceIDB}},
			want:     [][]string{{"a[1] truncated"}, {"b[1]"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			readerEnded := false
			reader := new(tracestoremocks.Reader)
			reader.On("GetTraces", t.Context(), test.traceIDs).
				Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					readerEnded = yield([]ptrace.Traces{spansOf(traceIDA, 1, 2)}, nil) &&
						yield([]ptrace.Traces{spansOf(traceIDB, 1)}, nil)
				})).Once()

			got := describeChunks(QueryService{}.loadTraces(t.Context(), reader, test.traceIDs, 1))
			assert.Equal(t, test.want, got)
			assert.Equal(t, len(test.traceIDs) > 1, readerEnded)
		})
	}
}

// TestLoadTraces_ReturnsTheHeldChunkBeforeTheContextError covers a request that is canceled while
// the chunk of a trace at the limit is held.
func TestLoadTraces_ReturnsTheHeldChunkBeforeTheContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	reader := new(tracestoremocks.Reader)
	traceIDs := []tracestore.GetTraceParams{{TraceID: traceIDA}}
	reader.On("GetTraces", ctx, traceIDs).
		Return(itemsWithCancelBetween(
			cancel,
			[]ptrace.Traces{spansOf(traceIDA, 1, 2)},
			[]ptrace.Traces{spansOf(traceIDA, 3)},
		)).Once()

	got := describeChunks(QueryService{}.loadTraces(ctx, reader, traceIDs, 2))
	assert.Equal(t, [][]string{{"a[1 2]"}, {context.Canceled.Error()}}, got)
}

func TestAggregateTraceChunks(t *testing.T) {
	chunk := func(truncated bool, traceID pcommon.TraceID, spanIDs ...byte) tracestore.TraceChunk {
		return tracestore.TraceChunk{TraceID: traceID, Spans: spansOf(traceID, spanIDs...), Truncated: truncated}
	}
	tests := []struct {
		name   string
		slices [][]tracestore.TraceChunk
		want   []string
	}{
		{name: "no chunks"},
		{
			name: "chunks of one trace in several slices",
			slices: [][]tracestore.TraceChunk{
				{chunk(false, traceIDA, 1), chunk(false, traceIDA, 2)},
				{chunk(true, traceIDA, 3)},
			},
			want: []string{"a[1 2 3] truncated"},
		},
		{
			name: "only the truncated trace is marked",
			slices: [][]tracestore.TraceChunk{
				{chunk(false, traceIDA, 1), chunk(true, traceIDB, 1), chunk(false, testTraceID, 1)},
			},
			want: []string{"a[1]", "b[1] truncated", "1[1]"},
		},
		{
			name: "the truncated chunk has no spans",
			slices: [][]tracestore.TraceChunk{
				{chunk(false, traceIDA, 1)},
				{chunk(true, traceIDA), chunk(false, traceIDB, 1)},
			},
			want: []string{"a[1] truncated", "b[1]"},
		},
		{
			name: "chunks without spans contribute no trace",
			slices: [][]tracestore.TraceChunk{
				{chunk(true, traceIDA), chunk(false, traceIDB, 1)},
				{chunk(true, testTraceID)},
			},
			want: []string{"b[1]"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			seq := func(yield func([]tracestore.TraceChunk, error) bool) {
				for _, chunks := range test.slices {
					if !yield(chunks, nil) {
						return
					}
				}
			}
			var got []string
			for trace, err := range AggregateTraceChunks(seq) {
				require.NoError(t, err)
				got = append(got, describeChunk(trace))
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestAggregateTraceChunks_Error(t *testing.T) {
	seq := func(yield func([]tracestore.TraceChunk, error) bool) {
		yield(nil, assert.AnError)
	}
	t.Run("consumer continues", func(t *testing.T) {
		var errs []error
		for trace, err := range AggregateTraceChunks(seq) {
			assert.Zero(t, trace)
			errs = append(errs, err)
		}
		assert.Equal(t, []error{assert.AnError}, errs)
	})
	t.Run("consumer stops", func(t *testing.T) {
		for _, err := range AggregateTraceChunks(seq) {
			require.ErrorIs(t, err, assert.AnError)
			break
		}
	})
}

// TestAggregateTraceChunks_ErrorInsideATrace covers a consumer that keeps ranging after an error. It
// receives the spans that came before the error, and nothing that comes after it.
func TestAggregateTraceChunks_ErrorInsideATrace(t *testing.T) {
	seq := func(yield func([]tracestore.TraceChunk, error) bool) {
		_ = yield([]tracestore.TraceChunk{chunkOf(traceIDA, 1)}, nil) &&
			yield(nil, assert.AnError) &&
			yield([]tracestore.TraceChunk{chunkOf(traceIDA, 2)}, nil)
	}
	var got []string
	for trace, err := range AggregateTraceChunks(seq) {
		if err != nil {
			got = append(got, err.Error())
			continue
		}
		got = append(got, describeChunk(trace))
	}
	assert.Equal(t, []string{assert.AnError.Error(), "a[1]"}, got)
}

func TestAggregateTraceChunks_ConsumerStops(t *testing.T) {
	pulledSlices := 0
	seq := func(yield func([]tracestore.TraceChunk, error) bool) {
		for _, traceID := range []pcommon.TraceID{traceIDA, traceIDB, testTraceID} {
			pulledSlices++
			if !yield([]tracestore.TraceChunk{{TraceID: traceID, Spans: spansOf(traceID, 1)}}, nil) {
				return
			}
		}
	}
	for trace, err := range AggregateTraceChunks(seq) {
		require.NoError(t, err)
		assert.Equal(t, traceIDA, trace.TraceID)
		break
	}
	assert.Equal(t, 2, pulledSlices)
}
