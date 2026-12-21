// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// foundTraceIDs is the answer of a reader to a search for trace IDs: one chunk for each
// element of chunks.
func foundTraceIDs(chunks ...[]tracestore.FoundTraceID) iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
		for _, ids := range chunks {
			if !yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: ids}, nil) {
				return
			}
		}
	}
}

func traceBatches(batches ...[]ptrace.Traces) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		for _, batch := range batches {
			if !yield(batch, nil) {
				return
			}
		}
	}
}

// mockTraceSearch expects one search for trace IDs that matches query and one request for
// that trace. The reader answers them with testTraceID and with batches.
func mockTraceSearch(reader *tracestoremocks.Reader, query any, batches ...[]ptrace.Traces) *mock.Call {
	search := reader.On("FindTraceIDs", mock.Anything, query).
		Return(foundTraceIDs([]tracestore.FoundTraceID{{TraceID: testTraceID}})).Once()
	reader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{{TraceID: testTraceID}}).
		Return(traceBatches(batches...)).Once()
	return search
}

func traceWithSpans(traceID pcommon.TraceID, spanCount int) ptrace.Traces {
	trace := ptrace.NewTraces()
	spans := trace.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for i := range spanCount {
		span := spans.AppendEmpty()
		span.SetTraceID(traceID)
		span.SetSpanID(pcommon.SpanID([8]byte{byte(i + 1)}))
	}
	return trace
}

// stubTraceQuerier answers FindTraces without a query service behind it. It records the
// requests for traces and answers each with traceBatches.
type stubTraceQuerier struct {
	findTraceIDs func(ctx context.Context) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error]
	traceBatches iter.Seq2[[]ptrace.Traces, error]

	gotGetTracesCtx []context.Context
	gotGetTraces    []GetTraceParams
}

func (s *stubTraceQuerier) FindTraceIDs(ctx context.Context, _ TraceQueryParams) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
	return s.findTraceIDs(ctx)
}

func (s *stubTraceQuerier) GetTraces(ctx context.Context, params GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
	s.gotGetTracesCtx = append(s.gotGetTracesCtx, ctx)
	s.gotGetTraces = append(s.gotGetTraces, params)
	return s.traceBatches
}

// TestFindTraces_LoadsTheTracesOfAllChunksInOneCall covers a search whose trace IDs arrive in
// several chunks, one of them empty: the traces of all chunks are loaded with one request,
// within the time range that the search returned for each trace.
func TestFindTraces_LoadsTheTracesOfAllChunksInOneCall(t *testing.T) {
	var (
		traceA = pcommon.TraceID([16]byte{0xa})
		traceB = pcommon.TraceID([16]byte{0xb})
		traceC = pcommon.TraceID([16]byte{0xc})
		start  = time.Unix(100, 0)
		end    = time.Unix(200, 0)
	)
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(foundTraceIDs(
			[]tracestore.FoundTraceID{{TraceID: traceA, Start: start, End: end}, {TraceID: traceB}},
			nil,
			[]tracestore.FoundTraceID{{TraceID: traceC}},
		)).Once()
	reader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{{TraceID: traceA, Start: start, End: end}, {TraceID: traceB}, {TraceID: traceC}}).
		Return(traceBatches(
			[]ptrace.Traces{traceWithSpans(traceA, 1), traceWithSpans(traceB, 1)},
			[]ptrace.Traces{traceWithSpans(traceC, 1)},
		)).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	got, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, searchQuery(TraceQueryParams{ServiceName: "svc"})))
	require.NoError(t, err)
	var gotIDs []pcommon.TraceID
	for _, trace := range got {
		gotIDs = append(gotIDs, trace.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
	}
	assert.Equal(t, []pcommon.TraceID{traceA, traceB, traceC}, gotIDs)
	reader.AssertExpectations(t)
}

// TestFindTraces_TruncatesOnlyTheOversizedTrace pins that max_trace_size applies to each
// trace alone: the oversized trace is cut and gets the warning, and the trace that
// follows it in the same chunk is returned whole.
func TestFindTraces_TruncatesOnlyTheOversizedTrace(t *testing.T) {
	var (
		oversizedTraceID = pcommon.TraceID([16]byte{0xa})
		smallTraceID     = pcommon.TraceID([16]byte{0xb})
	)
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(foundTraceIDs([]tracestore.FoundTraceID{{TraceID: oversizedTraceID}, {TraceID: smallTraceID}})).Once()
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(traceBatches(
			[]ptrace.Traces{traceWithSpans(oversizedTraceID, 2)},
			[]ptrace.Traces{traceWithSpans(oversizedTraceID, 2)},
			[]ptrace.Traces{traceWithSpans(smallTraceID, 2)},
		)).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{MaxSpansPerTrace: 3})

	query := searchQuery(TraceQueryParams{ServiceName: "svc"})
	query.RawTraces = false
	got, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, query))
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, 3, got[0].SpanCount())
	firstSpan := got[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	warnings, ok := firstSpan.Attributes().Get("@jaeger@warnings")
	require.True(t, ok)
	assert.Contains(t, warnings.Slice().At(0).Str(), "trace has more than 3 spans")
	assert.Equal(t, 2, got[1].SpanCount())
}

func TestFindTraces_EmptySearchResultCausesNoRequestForTraces(t *testing.T) {
	qs := &stubTraceQuerier{
		findTraceIDs: func(context.Context) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
			return func(yield func(PageChunk[[]tracestore.FoundTraceID], error) bool) {
				yield(PageChunk[[]tracestore.FoundTraceID]{}, nil)
			}
		},
	}

	got, err := jiter.FlattenWithErrors(FindTraces(t.Context(), qs, TraceQueryParams{}))
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, qs.gotGetTraces)
}

// TestFindTraces_SearchErrorEndsTheStreamBeforeAnyRequestForTraces covers a search that fails
// after it found a trace, read by a consumer that keeps ranging after the error.
func TestFindTraces_SearchErrorEndsTheStreamBeforeAnyRequestForTraces(t *testing.T) {
	qs := &stubTraceQuerier{
		findTraceIDs: func(context.Context) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
			return func(yield func(PageChunk[[]tracestore.FoundTraceID], error) bool) {
				chunkOfOneID := PageChunk[[]tracestore.FoundTraceID]{
					Results: []tracestore.FoundTraceID{{TraceID: testTraceID}},
				}
				_ = yield(chunkOfOneID, nil) &&
					yield(PageChunk[[]tracestore.FoundTraceID]{}, assert.AnError) &&
					yield(chunkOfOneID, nil)
			}
		},
	}

	var errCount, batchCount int
	for _, err := range FindTraces(t.Context(), qs, TraceQueryParams{}) {
		if err != nil {
			require.ErrorIs(t, err, assert.AnError)
			errCount++
			continue
		}
		batchCount++
	}
	assert.Equal(t, 1, errCount)
	assert.Zero(t, batchCount)
	assert.Empty(t, qs.gotGetTraces)
}

// TestFindTraces_RequestsTracesWithTheContextOfTheSearch covers the context that FindTraces
// gives to the request for the traces: the context that the search for trace IDs
// stored, and the context of the caller when the search stored none.
func TestFindTraces_RequestsTracesWithTheContextOfTheSearch(t *testing.T) {
	oneTraceID := func(yield func(PageChunk[[]tracestore.FoundTraceID], error) bool) {
		yield(PageChunk[[]tracestore.FoundTraceID]{
			Results: []tracestore.FoundTraceID{{TraceID: testTraceID}},
		}, nil)
	}
	callerCtx := context.WithValue(t.Context(), ctxKey{}, "caller")
	tests := []struct {
		name         string
		findTraceIDs func(ctx context.Context) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error]
		want         string
	}{
		{
			name: "the search stored a context",
			findTraceIDs: func(ctx context.Context) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
				queryContextHolderKey{}.store(ctx, context.WithValue(ctx, ctxKey{}, "search"))
				return oneTraceID
			},
			want: "search",
		},
		{
			name: "the search stored no context",
			findTraceIDs: func(context.Context) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
				return oneTraceID
			},
			want: "caller",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			qs := &stubTraceQuerier{
				findTraceIDs: test.findTraceIDs,
				traceBatches: traceBatches([]ptrace.Traces{makeTestTrace()}),
			}

			got, err := jiter.FlattenWithErrors(FindTraces(callerCtx, qs, TraceQueryParams{RawTraces: true}))
			require.NoError(t, err)
			assert.Len(t, got, 1)
			require.Len(t, qs.gotGetTracesCtx, 1)
			assert.Equal(t, test.want, qs.gotGetTracesCtx[0].Value(ctxKey{}))
			assert.NotNil(t, qs.gotGetTracesCtx[0].Value(skipArchiveLookupKey{}), "the request for the traces must not look in the archive storage")
			assert.Equal(t, []GetTraceParams{{
				TraceIDs:  []tracestore.GetTraceParams{{TraceID: testTraceID}},
				RawTraces: true,
			}}, qs.gotGetTraces)
		})
	}
}

// TestFindTraces_ErrorOfTheRequestForTracesEndsTheStream covers a consumer that keeps ranging
// after GetTraces yields an error, when GetTraces has another batch to yield after the error.
func TestFindTraces_ErrorOfTheRequestForTracesEndsTheStream(t *testing.T) {
	qs := &stubTraceQuerier{
		findTraceIDs: func(context.Context) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
			return func(yield func(PageChunk[[]tracestore.FoundTraceID], error) bool) {
				yield(PageChunk[[]tracestore.FoundTraceID]{
					Results: []tracestore.FoundTraceID{{TraceID: testTraceID}},
				}, nil)
			}
		},
		traceBatches: func(yield func([]ptrace.Traces, error) bool) {
			_ = yield(nil, assert.AnError) && yield([]ptrace.Traces{makeTestTrace()}, nil)
		},
	}

	var gotErrs []error
	for _, err := range FindTraces(t.Context(), qs, TraceQueryParams{}) {
		gotErrs = append(gotErrs, err)
	}
	assert.Equal(t, []error{assert.AnError}, gotErrs)
}

// TestFindTraces_DoesNotLookInTheArchiveForATraceThatAResultHookDropped covers a search with
// an archive storage configured, where a result hook drops the only trace that the primary
// storage returned.
func TestFindTraces_DoesNotLookInTheArchiveForATraceThatAResultHookDropped(t *testing.T) {
	archive := &fakeReader{batch: tracesWith("k", "archived")}
	qs := NewQueryService(&fakeReader{batch: tracesWith("k", "v")}, nil, QueryServiceOptions{
		ArchiveTraceReader: archive,
		Interceptors: []queryinterceptor.Interceptor{fakeInterceptor{
			onResult: func([]ptrace.Traces) ([]ptrace.Traces, error) { return nil, nil },
		}},
	})

	got, err := jiter.FlattenWithErrors(FindTraces(t.Context(), qs, searchQuery(TraceQueryParams{})))
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Nil(t, archive.gotGetTracesCtx, "the archive storage must not be asked for a trace of a search")
}
