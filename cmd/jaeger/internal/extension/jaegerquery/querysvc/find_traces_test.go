// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/adjuster"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/testutils"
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

func (s *stubTraceQuerier) GetTraces(ctx context.Context, params GetTraceParams) iter.Seq2[[]tracestore.TraceChunk, error] {
	s.gotGetTracesCtx = append(s.gotGetTracesCtx, ctx)
	s.gotGetTraces = append(s.gotGetTraces, params)
	return limitSpansPerTrace(s.traceBatches, math.MaxInt, false)
}

// serveFindTraces makes FindTraces answer for the rest of the test, which it refuses by default.
func serveFindTraces(t *testing.T) {
	testutils.SetFeatureGate(t, DisableFindTracesGate, false)
}

// TestFindTraces_RefusedByDefault leaves the gate alone, so that it also pins the default.
func TestFindTraces_RefusedByDefault(t *testing.T) {
	searched := false
	qs := &stubTraceQuerier{
		findTraceIDs: func(context.Context) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
			searched = true
			return func(func(PageChunk[[]tracestore.FoundTraceID], error) bool) {}
		},
	}

	var errs []error
	for traces, err := range FindTraces(t.Context(), qs, searchQuery(TraceQueryParams{ServiceName: "svc"})) {
		assert.Empty(t, traces)
		errs = append(errs, err)
	}
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], errors.ErrUnsupported)
	require.EqualError(t, errs[0], "FindTraces is disabled by the feature gate jaeger.query.disableFindTraces; "+
		"search for trace summaries or spans, and then request the traces by ID. "+
		"The operator can restore FindTraces with --feature-gates=-jaeger.query.disableFindTraces")
	assert.False(t, searched)
	assert.Empty(t, qs.gotGetTraces)
}

// TestFindTraces_LoadsTheTracesOfAllChunksInOneCall covers a search whose trace IDs arrive in
// several chunks, one of them empty: the traces of all chunks are loaded with one request,
// within the time range that the search returned for each trace.
func TestFindTraces_LoadsTheTracesOfAllChunksInOneCall(t *testing.T) {
	serveFindTraces(t)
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

// TestFindTraces_LoadsARepeatedTraceOnce covers a storage that repeats a trace ID within a chunk
// and in a later chunk: the trace is loaded once, within the time range of its first occurrence.
func TestFindTraces_LoadsARepeatedTraceOnce(t *testing.T) {
	serveFindTraces(t)
	var (
		traceA          = pcommon.TraceID([16]byte{0xa})
		traceB          = pcommon.TraceID([16]byte{0xb})
		firstOccurrence = tracestore.FoundTraceID{
			TraceID: traceA,
			Start:   time.Unix(100, 0),
			End:     time.Unix(200, 0),
		}
		repetition = tracestore.FoundTraceID{
			TraceID: traceA,
			Start:   time.Unix(300, 0),
			End:     time.Unix(400, 0),
		}
	)
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(foundTraceIDs(
			[]tracestore.FoundTraceID{firstOccurrence, repetition, {TraceID: traceB}},
			[]tracestore.FoundTraceID{repetition},
		)).Once()
	reader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{
		{
			TraceID: traceA,
			Start:   firstOccurrence.Start,
			End:     firstOccurrence.End,
		},
		{TraceID: traceB},
	}).
		Return(traceBatches([]ptrace.Traces{traceWithSpans(traceA, 1), traceWithSpans(traceB, 1)})).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	got, err := jiter.FlattenWithErrors(FindTraces(t.Context(), qs, searchQuery(TraceQueryParams{ServiceName: "svc"})))
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, traceA, got[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
	assert.Equal(t, traceB, got[1].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID())
	reader.AssertExpectations(t)
}

func TestFindTraces_RefusesMoreTracesThanMaxTraceIDsPerQuery(t *testing.T) {
	serveFindTraces(t)
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(foundTraceIDs(
			[]tracestore.FoundTraceID{{TraceID: pcommon.TraceID{1}}, {TraceID: pcommon.TraceID{2}}},
			[]tracestore.FoundTraceID{{TraceID: pcommon.TraceID{3}}},
		)).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{MaxTraceIDsPerQuery: 2})

	got, err := jiter.FlattenWithErrors(FindTraces(t.Context(), qs, searchQuery(TraceQueryParams{ServiceName: "svc"})))
	require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
	require.ErrorContains(t, err, "3 trace IDs, and the limit is 2")
	assert.Empty(t, got)
	reader.AssertNotCalled(t, "GetTraces", mock.Anything, mock.Anything)
}

// TestFindTraces_TruncatesOnlyTheOversizedTrace pins that max_trace_size applies to each
// trace alone: the oversized trace is cut and gets the warning, and the trace that
// follows it in the same chunk is returned whole.
func TestFindTraces_TruncatesOnlyTheOversizedTrace(t *testing.T) {
	serveFindTraces(t)
	var (
		oversizedTraceID = pcommon.TraceID([16]byte{0xa})
		smallTraceID     = pcommon.TraceID([16]byte{0xb})
	)
	secondPart := traceWithSpans(oversizedTraceID, 2)
	secondPartSpans := secondPart.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	secondPartSpans.At(0).SetSpanID(pcommon.SpanID([8]byte{3}))
	secondPartSpans.At(1).SetSpanID(pcommon.SpanID([8]byte{4}))
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(foundTraceIDs([]tracestore.FoundTraceID{{TraceID: oversizedTraceID}, {TraceID: smallTraceID}})).Once()
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(traceBatches(
			[]ptrace.Traces{traceWithSpans(oversizedTraceID, 2)},
			[]ptrace.Traces{secondPart},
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
	assert.Equal(t, "too many spans, showing first 3 only", warnings.Slice().At(0).Str())
	assert.Equal(t, 2, got[1].SpanCount())
}

func TestFindTraces_EmptySearchResultCausesNoRequestForTraces(t *testing.T) {
	serveFindTraces(t)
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
	serveFindTraces(t)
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
	serveFindTraces(t)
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
	serveFindTraces(t)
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
	serveFindTraces(t)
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

func TestFindTraces_Success(t *testing.T) {
	serveFindTraces(t)
	tqs := initializeTestService()

	duration := 20 * time.Millisecond
	now := time.Now()
	queryParams := tracestore.TraceQueryParams{
		ServiceName:   "service",
		OperationName: "operation",
		StartTimeMin:  now.Add(-time.Hour),
		StartTimeMax:  now,
		DurationMin:   duration,
		SearchDepth:   200,
	}
	mockTraceSearch(tqs.traceReader, queryParams, []ptrace.Traces{makeTestTrace()})

	query := TraceQueryParams{
		ServiceName:   "service",
		OperationName: "operation",
		StartTimeMin:  now.Add(-time.Hour),
		StartTimeMax:  now,
		DurationMin:   duration,
		SearchDepth:   200,
	}
	getTracesIter := FindTraces(context.Background(), tqs.queryService, query)
	gotTraces, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	require.Len(t, gotTraces, 1)

	gotSpans := gotTraces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	require.Equal(t, 2, gotSpans.Len())
	require.Equal(t, testTraceID, gotSpans.At(0).TraceID())
	require.EqualValues(t, [8]byte{1}, gotSpans.At(0).SpanID())
	require.Equal(t, testTraceID, gotSpans.At(1).TraceID())
	require.EqualValues(t, [8]byte{2}, gotSpans.At(1).SpanID())
}

func TestFindTraces_WithRawTraces_PerformsAdjustment(t *testing.T) {
	serveFindTraces(t)
	tests := []struct {
		rawTraces  bool
		attributes pcommon.Map
		expected   pcommon.Map
	}{
		{
			// tags should not get sorted by SortTagsAndLogFields adjuster
			rawTraces: true,
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				m.PutStr("z", "key")
				m.PutStr("a", "key")
				return m
			}(),
			expected: func() pcommon.Map {
				m := pcommon.NewMap()
				m.PutStr("z", "key")
				m.PutStr("a", "key")
				return m
			}(),
		},
		{
			// tags should get sorted by SortTagsAndLogFields adjuster
			rawTraces: false,
			attributes: func() pcommon.Map {
				m := pcommon.NewMap()
				m.PutStr("z", "key")
				m.PutStr("a", "key")
				return m
			}(),
			expected: func() pcommon.Map {
				m := pcommon.NewMap()
				m.PutStr("a", "key")
				m.PutStr("z", "key")
				return m
			}(),
		},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("rawTraces=%v", test.rawTraces), func(t *testing.T) {
			trace := makeTestTrace()
			test.attributes.CopyTo(trace.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes())

			tqs := initializeTestService()
			duration, err := time.ParseDuration("20ms")
			require.NoError(t, err)
			now := time.Now()
			mockTraceSearch(tqs.traceReader, tracestore.TraceQueryParams{
				ServiceName:   "service",
				OperationName: "operation",
				StartTimeMin:  now.Add(-time.Hour),
				StartTimeMax:  now,
				DurationMin:   duration,
				SearchDepth:   200,
			}, []ptrace.Traces{trace})

			query := TraceQueryParams{
				ServiceName:   "service",
				OperationName: "operation",
				StartTimeMin:  now.Add(-time.Hour),
				StartTimeMax:  now,
				DurationMin:   duration,
				SearchDepth:   200,
				RawTraces:     test.rawTraces,
			}
			getTracesIter := FindTraces(context.Background(), tqs.queryService, query)
			gotTraces, err := jiter.FlattenWithErrors(getTracesIter)
			require.NoError(t, err)

			require.Len(t, gotTraces, 1)
			gotAttributes := gotTraces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes()
			require.Equal(t, test.expected, gotAttributes)
		})
	}
}

func TestFindTraces_WithRawTraces_PerformsAggregation(t *testing.T) {
	serveFindTraces(t)
	tests := []struct {
		rawTraces           bool
		traces              []ptrace.Traces
		expected            []ptrace.Traces
		expectedAdjustCalls int
	}{
		{
			rawTraces: true,
			traces: func() []ptrace.Traces {
				traceA := ptrace.NewTraces()
				resourcesA := traceA.ResourceSpans().AppendEmpty()
				scopesA := resourcesA.ScopeSpans().AppendEmpty()
				spanA := scopesA.Spans().AppendEmpty()
				spanA.SetTraceID(testTraceID)
				spanA.SetName("spanA")
				spanA.SetSpanID(pcommon.SpanID([8]byte{1}))

				traceB := ptrace.NewTraces()
				resourcesB := traceB.ResourceSpans().AppendEmpty()
				scopesB := resourcesB.ScopeSpans().AppendEmpty()
				spanB := scopesB.Spans().AppendEmpty()
				spanB.SetTraceID(testTraceID)
				spanB.SetName("spanB")
				spanB.SetSpanID(pcommon.SpanID([8]byte{2}))

				return []ptrace.Traces{traceA, traceB}
			}(),
			expected: func() []ptrace.Traces {
				traceA := ptrace.NewTraces()
				resourcesA := traceA.ResourceSpans().AppendEmpty()
				scopesA := resourcesA.ScopeSpans().AppendEmpty()
				spanA := scopesA.Spans().AppendEmpty()
				spanA.SetTraceID(testTraceID)
				spanA.SetName("spanA")
				spanA.SetSpanID(pcommon.SpanID([8]byte{1}))

				traceB := ptrace.NewTraces()
				resourcesB := traceB.ResourceSpans().AppendEmpty()
				scopesB := resourcesB.ScopeSpans().AppendEmpty()
				spanB := scopesB.Spans().AppendEmpty()
				spanB.SetTraceID(testTraceID)
				spanB.SetName("spanB")
				spanB.SetSpanID(pcommon.SpanID([8]byte{2}))

				return []ptrace.Traces{traceA, traceB}
			}(),
			expectedAdjustCalls: 0,
		},
		{
			rawTraces: false,
			traces: func() []ptrace.Traces {
				traceA := ptrace.NewTraces()
				resourcesA := traceA.ResourceSpans().AppendEmpty()
				scopesA := resourcesA.ScopeSpans().AppendEmpty()
				spanA := scopesA.Spans().AppendEmpty()
				spanA.SetTraceID(testTraceID)
				spanA.SetSpanID(pcommon.SpanID([8]byte{1}))

				traceB := ptrace.NewTraces()
				resourcesB := traceB.ResourceSpans().AppendEmpty()
				scopesB := resourcesB.ScopeSpans().AppendEmpty()
				spanB := scopesB.Spans().AppendEmpty()
				spanB.SetTraceID(testTraceID)
				spanB.SetSpanID(pcommon.SpanID([8]byte{2}))

				return []ptrace.Traces{traceA, traceB}
			}(),
			expected: func() []ptrace.Traces {
				traceA := ptrace.NewTraces()
				resourcesA := traceA.ResourceSpans().AppendEmpty()
				scopesA := resourcesA.ScopeSpans().AppendEmpty()
				spanA := scopesA.Spans().AppendEmpty()
				spanA.SetTraceID(testTraceID)
				spanA.SetSpanID(pcommon.SpanID([8]byte{1}))

				resourcesB := ptrace.NewResourceSpans()
				scopesB := resourcesB.ScopeSpans().AppendEmpty()
				spanB := scopesB.Spans().AppendEmpty()
				spanB.SetTraceID(testTraceID)
				spanB.SetSpanID(pcommon.SpanID([8]byte{2}))

				resourcesB.CopyTo(traceA.ResourceSpans().AppendEmpty())

				return []ptrace.Traces{traceA}
			}(),
			// even though there are 2 input chunks, they are for the same trace,
			// so we expect only 1 call to Adjuster.
			expectedAdjustCalls: 1,
		},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("rawTraces=%v", test.rawTraces), func(t *testing.T) {
			adjustCalls := 0
			adj := adjuster.Func(func(_ ptrace.Traces) {
				adjustCalls++
			})

			tqs := initializeTestService()
			tqs.queryService.adjuster = adj
			duration, err := time.ParseDuration("20ms")
			require.NoError(t, err)
			now := time.Now()
			mockTraceSearch(tqs.traceReader, tracestore.TraceQueryParams{
				ServiceName:   "service",
				OperationName: "operation",
				StartTimeMin:  now.Add(-time.Hour),
				StartTimeMax:  now,
				DurationMin:   duration,
				SearchDepth:   200,
			}, test.traces)

			query := TraceQueryParams{
				ServiceName:   "service",
				OperationName: "operation",
				StartTimeMin:  now.Add(-time.Hour),
				StartTimeMax:  now,
				DurationMin:   duration,
				SearchDepth:   200,
				RawTraces:     test.rawTraces,
			}
			getTracesIter := FindTraces(context.Background(), tqs.queryService, query)
			gotTraces, err := jiter.FlattenWithErrors(getTracesIter)
			require.NoError(t, err)
			assert.Equal(t, test.expected, gotTraces)
			assert.Equal(t, test.expectedAdjustCalls, adjustCalls)
		})
	}
}

// TestFindTraces_EnvelopeIsSettledOnce covers the checks every trace search shares regardless
// of which API it arrived on. A refused query never reaches the reader: a search has no
// expectation, so a call to the reader would fail the test. The same rules apply to FindTraceSummaries,
// which shares prepareSearchQuery, so one call stands for both.
func TestFindTraces_EnvelopeIsSettledOnce(t *testing.T) {
	serveFindTraces(t)
	// window fills in what a case left unset, so a case about the time range sets its own.
	window := func(q TraceQueryParams) TraceQueryParams {
		q.Attributes = pcommon.NewMap()
		q.ServiceName = "svc"
		if q.StartTimeMin.IsZero() && q.StartTimeMax.IsZero() {
			q.StartTimeMin, q.StartTimeMax = testWindowStart, testWindowEnd
		}
		return q
	}
	refused := map[string]struct {
		query   TraceQueryParams
		wantErr string
	}{
		"no time range": {
			query:   TraceQueryParams{Attributes: pcommon.NewMap(), ServiceName: "svc"},
			wantErr: "min and max start time are required",
		},
		"no start_time_max": {
			query:   TraceQueryParams{Attributes: pcommon.NewMap(), ServiceName: "svc", StartTimeMin: testWindowStart},
			wantErr: "min and max start time are required",
		},
		"inverted time range": {
			query:   window(TraceQueryParams{StartTimeMin: testWindowEnd, StartTimeMax: testWindowStart}),
			wantErr: "min start time must be before max start time",
		},
		"empty time range": {
			query:   window(TraceQueryParams{StartTimeMin: testWindowEnd, StartTimeMax: testWindowEnd}),
			wantErr: "min start time must be before max start time",
		},
		"negative duration_min": {
			query:   window(TraceQueryParams{DurationMin: -time.Second}),
			wantErr: "cannot be negative",
		},
		"negative duration_max": {
			query:   window(TraceQueryParams{DurationMax: -time.Second}),
			wantErr: "cannot be negative",
		},
		"inverted duration bounds": {
			query:   window(TraceQueryParams{DurationMin: 10 * time.Second, DurationMax: 5 * time.Second}),
			wantErr: "max duration cannot be less than min duration",
		},

		"search depth above the maximum": {
			query:   window(TraceQueryParams{SearchDepth: tracestore.MaxSearchDepth + 1}),
			wantErr: "search depth must be in [0, 10000]",
		},
	}
	for name, test := range refused {
		t.Run(name, func(t *testing.T) {
			qs := NewQueryService(new(tracestoremocks.Reader), nil, QueryServiceOptions{})
			_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, test.query))
			require.ErrorIs(t, err, tracestore.ErrInvalidQuery, "the caller has to change the query")
			require.ErrorContains(t, err, test.wantErr)
		})
	}

	dispatched := map[string]struct {
		depth uint32
		want  uint32
	}{
		"an unset search depth gets the default": {depth: 0, want: DefaultSearchDepth},
		"an explicit search depth is kept":       {depth: 42, want: 42},
		"the maximum search depth is allowed":    {depth: tracestore.MaxSearchDepth, want: tracestore.MaxSearchDepth},
	}
	for name, test := range dispatched {
		t.Run(name, func(t *testing.T) {
			var got tracestore.TraceQueryParams
			reader := forwardsOneTrace(new(tracestoremocks.Reader), &got)
			qs := NewQueryService(reader, nil, QueryServiceOptions{})
			_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, window(TraceQueryParams{SearchDepth: test.depth})))
			require.NoError(t, err)
			assert.Equal(t, test.want, got.SearchDepth)
			// A zero duration bound is "no bound", not a negative one.
			assert.Zero(t, got.DurationMin)
		})
	}
}

// TestFindTraces_ServiceNameRequired covers the boundary RFC 0013 §3.3 puts here: a search
// that omits the service name is rejected unless the reader declares it can serve one, and
// the rejection happens before storage is touched — the search has no expectation set in
// the rejecting cases, so a call to the reader would fail the test.
func TestFindTraces_ServiceNameRequired(t *testing.T) {
	serveFindTraces(t)
	serviceless := filterQuery(nil)
	forwards := func(reader *tracestoremocks.Reader) *tracestoremocks.Reader {
		mockTraceSearch(reader, mock.AnythingOfType("tracestore.TraceQueryParams"), []ptrace.Traces{makeTestTrace()})
		return reader
	}

	// A reader that declares nothing, one that cannot say, and one whose backend is
	// unreachable are all treated the same: the least capable backend.
	for name, answer := range map[string]struct {
		caps tracestore.SearchCapabilities
		err  error
	}{
		"the backend requires a service name": {},
		"the reader cannot say":               {err: errors.ErrUnsupported},
		"the backend is unreachable":          {err: assert.AnError},
	} {
		t.Run("rejected when "+name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			reader.On("SearchCapabilities", mock.Anything).Return(answer.caps, answer.err)
			qs := NewQueryService(reader, nil, QueryServiceOptions{})

			_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, serviceless))
			require.ErrorIs(t, err, ErrServiceNameRequired)

			_, err = flattenPageChunks(qs.FindTraceSummaries(context.Background(), serviceless))
			require.ErrorIs(t, err, ErrServiceNameRequired)
		})
	}

	t.Run("forwarded when the backend accepts it", func(t *testing.T) {
		reader := declaresSearchWithoutServiceName(forwards(new(tracestoremocks.Reader)), true)
		qs := NewQueryService(reader, nil, QueryServiceOptions{})

		got, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, serviceless))
		require.NoError(t, err)
		assert.NotEmpty(t, got)
		reader.AssertExpectations(t)
	})

	// No expectation for SearchCapabilities: a named service must not provoke the check.
	t.Run("a named service is accepted without asking", func(t *testing.T) {
		reader := forwards(new(tracestoremocks.Reader))
		qs := NewQueryService(reader, nil, QueryServiceOptions{})

		named := serviceless
		named.ServiceName = "svc"
		_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, named))
		require.NoError(t, err)
		reader.AssertExpectations(t)
	})
}

// TestFindTraces_ServiceNameCapabilityAskedEveryTime pins that the query service keeps no
// copy of the answer: every service-less search asks the reader again, so a backend that was
// unreachable at startup is not written off for the life of the process.
func TestFindTraces_ServiceNameCapabilityAskedEveryTime(t *testing.T) {
	serveFindTraces(t)
	serviceless := filterQuery(nil)
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(foundTraceIDs([]tracestore.FoundTraceID{{TraceID: testTraceID}})).Maybe()
	reader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{{TraceID: testTraceID}}).
		Return(traceBatches([]ptrace.Traces{makeTestTrace()})).Maybe()
	// The backend is unreachable, then comes up and declares the capability.
	unreachable := reader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{}, assert.AnError).Once()
	reader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{WithoutServiceName: true}, nil).
		Times(3).NotBefore(unreachable)

	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, serviceless))
	require.ErrorIs(t, err, ErrServiceNameRequired, "nothing has vouched for the query yet")

	for range 3 {
		got, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, serviceless))
		require.NoError(t, err)
		assert.NotEmpty(t, got)
	}
	// Four expectations consumed: the reader was asked once per search, never cached here.
	reader.AssertExpectations(t)
}

// forwardsOneTrace sets the reader up to answer a search with a single trace, recording the
// query it was dispatched with.
func forwardsOneTrace(reader *tracestoremocks.Reader, dispatched *tracestore.TraceQueryParams) *tracestoremocks.Reader {
	mockTraceSearch(reader, mock.AnythingOfType("tracestore.TraceQueryParams"), []ptrace.Traces{makeTestTrace()}).
		Run(func(args mock.Arguments) {
			*dispatched = args.Get(1).(tracestore.TraceQueryParams)
		})
	return reader
}

// TestFindTraces_FilterReachesStorageAsLegacyFields covers the end of the plumbing for the
// backends that do not evaluate a filter yet: the reader receives the predicate fields it
// already understands and no filter at all.
func TestFindTraces_FilterReachesStorageAsLegacyFields(t *testing.T) {
	serveFindTraces(t)
	query := filterQuery(p.And(
		p.Resource().Service.Eq("cart"),
		tag(expression.OpEq, "http.status_code", "500")))

	var dispatched tracestore.TraceQueryParams
	reader := forwardsOneTrace(new(tracestoremocks.Reader), &dispatched)
	reader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{}, nil).Maybe()

	qs := NewQueryService(reader, nil, QueryServiceOptions{})
	got, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, query))
	require.NoError(t, err)
	assert.NotEmpty(t, got)

	assert.Equal(t, "cart", dispatched.ServiceName)
	assert.Nil(t, dispatched.Filter)
	value, ok := dispatched.Attributes.Get("http.status_code")
	require.True(t, ok)
	assert.Equal(t, "500", value.Str())
	reader.AssertExpectations(t)
}

// TestFindTraces_FilterReachesADeclaringReader covers the other branch: a reader that
// declares filter support gets the filter itself.
func TestFindTraces_FilterReachesADeclaringReader(t *testing.T) {
	serveFindTraces(t)
	filter := p.Span().Attr("http.route").Matches("/cart/.*")
	query := filterQuery(filter)

	var dispatched tracestore.TraceQueryParams
	reader := forwardsOneTrace(new(tracestoremocks.Reader), &dispatched)
	reader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{
		WithoutServiceName: true,
		Filter: &tracestore.FilterCapabilities{
			Levels:    []expression.Level{expression.LevelSpan},
			Operators: []expression.Operator{expression.OpRegex},
		},
	}, nil)

	qs := NewQueryService(reader, nil, QueryServiceOptions{})
	_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, query))
	require.NoError(t, err)
	assert.Equal(t, filter, dispatched.Filter)
	reader.AssertExpectations(t)
}

// TestFindTraces_FilterCanNameTheServiceForABackendThatRequiresOne pins the ordering: the
// filter is rewritten before the service name is checked, so a backend that cannot search
// every service is satisfied by a filter that names one — and still refuses a filter that
// does not.
func TestFindTraces_FilterCanNameTheServiceForABackendThatRequiresOne(t *testing.T) {
	serveFindTraces(t)
	filterOn := func(level expression.Level, name, value string) *expression.Call {
		return p.RefOf(&expression.FieldRef{Level: level, Name: name}).Eq(value)
	}

	t.Run("the filter names the service", func(t *testing.T) {
		var dispatched tracestore.TraceQueryParams
		reader := forwardsOneTrace(new(tracestoremocks.Reader), &dispatched)
		declaresSearchWithoutServiceName(reader, false)
		qs := NewQueryService(reader, nil, QueryServiceOptions{})

		_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs,
			filterQuery(filterOn(expression.LevelResource, expression.ResourceFieldService, "cart"))))
		require.NoError(t, err)
		assert.Equal(t, "cart", dispatched.ServiceName)
		reader.AssertExpectations(t)
	})

	// No expectation for a search: a call to the reader would fail the test.
	t.Run("the filter does not name the service", func(t *testing.T) {
		reader := declaresSearchWithoutServiceName(new(tracestoremocks.Reader), false)
		qs := NewQueryService(reader, nil, QueryServiceOptions{})

		attrFilter := tag(expression.OpEq, "http.method", "GET")
		_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, filterQuery(attrFilter)))
		require.ErrorIs(t, err, ErrServiceNameRequired)
	})
}

// TestFindTraces_UnservableFilterIsRefusedBeforeStorage pins that a refused filter never
// reaches the reader: a search has no expectation, so a call to the reader would fail the test. A
// reader that cannot report its capabilities reads as the least capable one, which is why an
// unreachable backend refuses the same filter.
func TestFindTraces_UnservableFilterIsRefusedBeforeStorage(t *testing.T) {
	serveFindTraces(t)
	query := filterQuery(p.Or(
		tag(expression.OpEq, "a", "1"),
		tag(expression.OpEq, "b", "2")))
	for name, answer := range map[string]struct {
		caps tracestore.SearchCapabilities
		err  error
	}{
		"the backend declares no filter support": {},
		"the backend is unreachable":             {err: assert.AnError},
	} {
		t.Run(name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			reader.On("SearchCapabilities", mock.Anything).Return(answer.caps, answer.err)
			qs := NewQueryService(reader, nil, QueryServiceOptions{})

			_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, query))
			require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)

			_, err = flattenPageChunks(qs.FindTraceSummaries(context.Background(), query))
			require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
		})
	}
}

// TestFindTraces_DoesNotLoadTracesWhenContextIsDoneAfterTheSearch covers a reader whose
// search for trace IDs ends without an error when the request is canceled.
func TestFindTraces_DoesNotLoadTracesWhenContextIsDoneAfterTheSearch(t *testing.T) {
	serveFindTraces(t)
	ctx, cancel := context.WithCancel(t.Context())
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(itemsThenCancel(
			cancel,
			tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{{TraceID: testTraceID}}},
		)).Once()
	loadStarted := false
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			loadStarted = true
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Maybe()
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	batches, err := collectTraces(FindTraces(ctx, qs, searchQuery(TraceQueryParams{ServiceName: "svc"})))
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, batches)
	assert.False(t, loadStarted)
}

func TestFindTraces_StopsWhenContextIsDone(t *testing.T) {
	serveFindTraces(t)
	var (
		traceA      = pcommon.TraceID([16]byte{0xa})
		traceB      = pcommon.TraceID([16]byte{0xb})
		firstBatch  = []ptrace.Traces{traceWithSpans(traceA, 1)}
		secondBatch = []ptrace.Traces{traceWithSpans(traceB, 1)}
	)
	tests := []struct {
		name string
		// mockReader sets what the reader returns; one of the returned sequences calls cancel.
		mockReader          func(reader *tracestoremocks.Reader, cancel context.CancelFunc)
		want                [][]ptrace.Traces
		wantResultHookCalls int
	}{
		{
			name: "during the search for trace IDs",
			mockReader: func(reader *tracestoremocks.Reader, cancel context.CancelFunc) {
				reader.On("FindTraceIDs", mock.Anything, mock.Anything).
					Return(itemsWithCancelBetween(
						cancel,
						tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{{TraceID: traceA}}},
						tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{{TraceID: traceB}}},
					)).Once()
			},
		},
		{
			name: "while the traces are loaded",
			mockReader: func(reader *tracestoremocks.Reader, cancel context.CancelFunc) {
				reader.On("FindTraceIDs", mock.Anything, mock.Anything).
					Return(foundTraceIDs([]tracestore.FoundTraceID{{TraceID: traceA}, {TraceID: traceB}})).Once()
				reader.On("GetTraces", mock.Anything, mock.Anything).
					Return(itemsWithCancelBetween(cancel, firstBatch, secondBatch)).Once()
			},
			want:                [][]ptrace.Traces{firstBatch},
			wantResultHookCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			reader := new(tracestoremocks.Reader)
			tt.mockReader(reader, cancel)
			resultHookCalls := 0
			qs := interceptedService(reader, resultCountingInterceptor(&resultHookCalls))

			batches, err := collectTraces(FindTraces(ctx, qs, searchQuery(TraceQueryParams{ServiceName: "svc"})))
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, tt.want, batches)
			assert.Equal(t, tt.wantResultHookCalls, resultHookCalls)
			reader.AssertExpectations(t)
		})
	}
}
