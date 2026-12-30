// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

const millisToNanosMultiplier = int64(time.Millisecond / time.Nanosecond)

var (
	defaultDependencyLookbackDuration = time.Hour * 24

	testTraceID = pcommon.TraceID([16]byte{1})
)

type testQueryService struct {
	queryService *QueryService
	traceReader  *tracestoremocks.Reader
	depsReader   *depstoremocks.Reader

	archiveTraceReader *tracestoremocks.Reader
	archiveTraceWriter *tracestoremocks.Writer
}

type testOption func(*testQueryService, *QueryServiceOptions)

func withArchiveTraceReader() testOption {
	return func(tqs *testQueryService, options *QueryServiceOptions) {
		r := &tracestoremocks.Reader{}
		tqs.archiveTraceReader = r
		options.ArchiveTraceReader = r
	}
}

func withArchiveTraceWriter() testOption {
	return func(tqs *testQueryService, options *QueryServiceOptions) {
		r := &tracestoremocks.Writer{}
		tqs.archiveTraceWriter = r
		options.ArchiveTraceWriter = r
	}
}

// declaresSearchWithoutServiceName sets the answer a reader gives when asked whether it can
// serve a search with no service name. Only service-less searches ask, so it is optional.
func declaresSearchWithoutServiceName(reader *tracestoremocks.Reader, withoutServiceName bool) *tracestoremocks.Reader {
	reader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{WithoutServiceName: withoutServiceName}, nil).Maybe()
	return reader
}

func initializeBareTestQueryService() testQueryService {
	tqs := testQueryService{
		traceReader: &tracestoremocks.Reader{},
		depsReader:  &depstoremocks.Reader{},
	}
	tqs.queryService = NewQueryService(tqs.traceReader, tqs.depsReader, QueryServiceOptions{})
	return tqs
}

func initializeTestService(opts ...testOption) *testQueryService {
	traceReader := declaresSearchWithoutServiceName(&tracestoremocks.Reader{}, true)
	dependencyStorage := &depstoremocks.Reader{}

	options := QueryServiceOptions{}

	tqs := testQueryService{
		traceReader: traceReader,
		depsReader:  dependencyStorage,
	}

	for _, opt := range opts {
		opt(&tqs, &options)
	}

	tqs.queryService = NewQueryService(traceReader, dependencyStorage, options)
	return &tqs
}

func makeTestTrace() ptrace.Traces {
	trace := ptrace.NewTraces()
	resources := trace.ResourceSpans().AppendEmpty()
	scopes := resources.ScopeSpans().AppendEmpty()

	spanA := scopes.Spans().AppendEmpty()
	spanA.SetTraceID(testTraceID)
	spanA.SetSpanID(pcommon.SpanID([8]byte{1}))

	spanB := scopes.Spans().AppendEmpty()
	spanB.SetTraceID(testTraceID)
	spanB.SetSpanID(pcommon.SpanID([8]byte{2}))

	return trace
}

func TestGetTraces_ErrorInReader(t *testing.T) {
	tqs := initializeTestService()
	tqs.traceReader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{{TraceID: testTraceID}}).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield(nil, assert.AnError)
		})).Once()

	params := GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{
			{
				TraceID: testTraceID,
			},
		},
	}
	getTracesIter := tqs.queryService.GetTraces(context.Background(), params)
	_, err := jiter.FlattenWithErrors(getTracesIter)
	require.ErrorIs(t, err, assert.AnError)
}

func TestGetTraces_Success(t *testing.T) {
	tqs := initializeTestService()
	params := GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{{TraceID: testTraceID}},
	}
	tqs.traceReader.On("GetTraces", mock.Anything, params.TraceIDs).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Once()

	getTracesIter := tqs.queryService.GetTraces(context.Background(), params)
	gotChunks, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	require.Len(t, gotChunks, 1)

	gotSpans := gotChunks[0].Spans.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	require.Equal(t, 2, gotSpans.Len())
	require.Equal(t, testTraceID, gotSpans.At(0).TraceID())
	require.EqualValues(t, [8]byte{1}, gotSpans.At(0).SpanID())
	require.Equal(t, testTraceID, gotSpans.At(1).TraceID())
	require.EqualValues(t, [8]byte{2}, gotSpans.At(1).SpanID())
}

func TestGetTraces_WithRawTraces(t *testing.T) {
	tests := []struct {
		rawTraces  bool
		attributes pcommon.Map
		expected   pcommon.Map
	}{
		{
			// tags should not get sorted by SortCollections adjuster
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
			// tags should get sorted by SortCollections adjuster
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
			responseIter := iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
				yield([]ptrace.Traces{trace}, nil)
			})

			tqs := initializeTestService()
			params := GetTraceParams{
				TraceIDs:  []tracestore.GetTraceParams{{TraceID: testTraceID}},
				RawTraces: test.rawTraces,
			}
			tqs.traceReader.On("GetTraces", mock.Anything, params.TraceIDs).
				Return(responseIter).Once()

			getTracesIter := tqs.queryService.GetTraces(context.Background(), params)
			gotChunks, err := jiter.FlattenWithErrors(getTracesIter)
			require.NoError(t, err)

			require.Len(t, gotChunks, 1)
			gotAttributes := gotChunks[0].Spans.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes()
			require.Equal(t, test.expected, gotAttributes)
		})
	}
}

func TestGetTraces_TraceInArchiveStorage(t *testing.T) {
	tqs := initializeTestService(withArchiveTraceReader())

	params := GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{{TraceID: testTraceID}},
	}

	tqs.traceReader.On("GetTraces", mock.Anything, params.TraceIDs).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{}, nil)
		})).Once()

	tqs.archiveTraceReader.On("GetTraces", mock.Anything, params.TraceIDs).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		})).Once()

	getTracesIter := tqs.queryService.GetTraces(context.Background(), params)
	gotChunks, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	require.Len(t, gotChunks, 1)

	gotSpans := gotChunks[0].Spans.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	require.Equal(t, 2, gotSpans.Len())
	require.Equal(t, testTraceID, gotSpans.At(0).TraceID())
	require.EqualValues(t, [8]byte{1}, gotSpans.At(0).SpanID())
	require.Equal(t, testTraceID, gotSpans.At(1).TraceID())
	require.EqualValues(t, [8]byte{2}, gotSpans.At(1).SpanID())
}

func TestGetTraces_SplitTraceInArchiveStorage(t *testing.T) {
	tqs := initializeTestService(withArchiveTraceReader())

	params := GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{{TraceID: testTraceID}},
	}

	// Primary reader returns no traces
	tqs.traceReader.On("GetTraces", mock.Anything, params.TraceIDs).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{}, nil)
		})).Once()

	// Archive reader returns the trace split across two chunks
	tqs.archiveTraceReader.On("GetTraces", mock.Anything, params.TraceIDs).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			// First chunk with span 1
			traceChunk1 := ptrace.NewTraces()
			resources1 := traceChunk1.ResourceSpans().AppendEmpty()
			scopes1 := resources1.ScopeSpans().AppendEmpty()
			span1 := scopes1.Spans().AppendEmpty()
			span1.SetTraceID(testTraceID)
			span1.SetSpanID(pcommon.SpanID([8]byte{1}))
			span1.SetName("span1")

			// Second chunk with span 2 (same trace ID)
			traceChunk2 := ptrace.NewTraces()
			resources2 := traceChunk2.ResourceSpans().AppendEmpty()
			scopes2 := resources2.ScopeSpans().AppendEmpty()
			span2 := scopes2.Spans().AppendEmpty()
			span2.SetTraceID(testTraceID)
			span2.SetSpanID(pcommon.SpanID([8]byte{2}))
			span2.SetName("span2")

			// Yield both chunks in the same batch
			yield([]ptrace.Traces{traceChunk1, traceChunk2}, nil)
		})).Once()

	getTracesIter := tqs.queryService.GetTraces(context.Background(), params)
	gotChunks, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	require.Len(t, gotChunks, 1, "expected one aggregated trace")

	// Verify the trace was properly aggregated
	require.Equal(t, 2, gotChunks[0].Spans.ResourceSpans().Len(), "expected 2 resource spans after aggregation")

	gotSpan1 := gotChunks[0].Spans.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, testTraceID, gotSpan1.TraceID())
	require.EqualValues(t, [8]byte{1}, gotSpan1.SpanID())
	require.Equal(t, "span1", gotSpan1.Name())

	gotSpan2 := gotChunks[0].Spans.ResourceSpans().At(1).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, testTraceID, gotSpan2.TraceID())
	require.EqualValues(t, [8]byte{2}, gotSpan2.SpanID())
	require.Equal(t, "span2", gotSpan2.Name())
}

func TestGetTraces_SplitTraceInArchiveStorageWithRawTraces(t *testing.T) {
	tqs := initializeTestService(withArchiveTraceReader())

	params := GetTraceParams{
		TraceIDs:  []tracestore.GetTraceParams{{TraceID: testTraceID}},
		RawTraces: true, // Request raw traces without aggregation
	}

	// Primary reader returns no traces
	tqs.traceReader.On("GetTraces", mock.Anything, params.TraceIDs).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{}, nil)
		})).Once()

	// Archive reader returns the trace split across two chunks
	tqs.archiveTraceReader.On("GetTraces", mock.Anything, params.TraceIDs).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			// First chunk with span 1
			traceChunk1 := ptrace.NewTraces()
			resources1 := traceChunk1.ResourceSpans().AppendEmpty()
			scopes1 := resources1.ScopeSpans().AppendEmpty()
			span1 := scopes1.Spans().AppendEmpty()
			span1.SetTraceID(testTraceID)
			span1.SetSpanID(pcommon.SpanID([8]byte{1}))
			span1.SetName("span1")

			// Second chunk with span 2 (same trace ID)
			traceChunk2 := ptrace.NewTraces()
			resources2 := traceChunk2.ResourceSpans().AppendEmpty()
			scopes2 := resources2.ScopeSpans().AppendEmpty()
			span2 := scopes2.Spans().AppendEmpty()
			span2.SetTraceID(testTraceID)
			span2.SetSpanID(pcommon.SpanID([8]byte{2}))
			span2.SetName("span2")

			// Yield both chunks in the same batch
			yield([]ptrace.Traces{traceChunk1, traceChunk2}, nil)
		})).Once()

	getTracesIter := tqs.queryService.GetTraces(context.Background(), params)
	gotChunks, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	require.Len(t, gotChunks, 2, "expected two separate trace chunks with RawTraces=true")

	// Verify chunks are NOT aggregated when RawTraces is true
	gotSpan1 := gotChunks[0].Spans.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, testTraceID, gotSpan1.TraceID())
	require.EqualValues(t, [8]byte{1}, gotSpan1.SpanID())
	require.Equal(t, "span1", gotSpan1.Name())

	gotSpan2 := gotChunks[1].Spans.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, testTraceID, gotSpan2.TraceID())
	require.EqualValues(t, [8]byte{2}, gotSpan2.SpanID())
	require.Equal(t, "span2", gotSpan2.Name())
}

func TestGetServices(t *testing.T) {
	tqs := initializeTestService()
	expected := []string{"trifle", "bling"}
	tqs.traceReader.On("GetServices", mock.Anything).Return(expected, nil).Once()

	actualServices, err := tqs.queryService.GetServices(context.Background())
	require.NoError(t, err)
	assert.Equal(t, expected, actualServices)
}

func TestGetServicesForwardsTheReaderError(t *testing.T) {
	tqs := initializeTestService()
	tqs.traceReader.On("GetServices", mock.Anything).Return(nil, assert.AnError).Once()

	_, err := tqs.queryService.GetServices(context.Background())
	require.ErrorIs(t, err, assert.AnError)
}

func TestGetOperations(t *testing.T) {
	tqs := initializeTestService()
	expected := []tracestore.Operation{{Name: "", SpanKind: ""}, {Name: "get", SpanKind: ""}}
	operationQuery := tracestore.OperationQueryParams{ServiceName: "abc/trifle"}
	tqs.traceReader.On(
		"GetOperations",
		mock.Anything,
		operationQuery,
	).Return(expected, nil).Once()

	actualOperations, err := tqs.queryService.GetOperations(context.Background(), operationQuery)
	require.NoError(t, err)
	assert.Equal(t, expected, actualOperations)
}

func TestGetOperationsForwardsTheReaderError(t *testing.T) {
	tqs := initializeTestService()
	operationQuery := tracestore.OperationQueryParams{ServiceName: "abc/trifle"}
	tqs.traceReader.On("GetOperations", mock.Anything, operationQuery).Return(nil, assert.AnError).Once()

	_, err := tqs.queryService.GetOperations(context.Background(), operationQuery)
	require.ErrorIs(t, err, assert.AnError)
}

func TestFindSpans_Success(t *testing.T) {
	tqs := initializeBareTestQueryService()

	tqs.traceReader.On("SearchCapabilities", context.Background()).Return(tracestore.SearchCapabilities{SpanSearch: true}, nil)

	expectedSpans := makeTestTrace()
	responseIter := iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
		yield(tracestore.PageChunk[ptrace.Traces]{Results: expectedSpans, NextPageToken: ""}, nil)
	})
	query := SpanQueryParams{StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd}
	bounded := tracestore.SpanQueryParams{
		StartTimeMin: testWindowStart,
		StartTimeMax: testWindowEnd,
		Pagination:   tracestore.Pagination{PageSize: DefaultPageSize},
	}
	tqs.traceReader.On("FindSpans", mock.Anything, bounded).Return(responseIter).Once()

	seq := tqs.queryService.FindSpans(context.Background(), query)
	result, err := jiter.CollectWithErrors(seq)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Equal(t, expectedSpans, result[0].Results)
	tqs.traceReader.AssertExpectations(t)
}

// TestFindSpans_RejectsMissingTimeRange pins that a span search is refused when either end of its time range is absent,
// before the reader is ever asked anything.
func TestFindSpans_RejectsMissingTimeRange(t *testing.T) {
	tests := []struct {
		name  string
		query SpanQueryParams
	}{
		{name: "no time range", query: SpanQueryParams{}},
		{name: "no start_time_min", query: SpanQueryParams{StartTimeMax: testWindowEnd}},
		{name: "no start_time_max", query: SpanQueryParams{StartTimeMin: testWindowStart}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tqs := initializeBareTestQueryService()

			seq := tqs.queryService.FindSpans(context.Background(), test.query)
			_, err := jiter.CollectWithErrors(seq)
			require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
			require.ErrorContains(t, err, "start_time_min and start_time_max are required")
		})
	}
}

// TestFindSpans_RejectsInvertedTimeRange pins the other half of the envelope check
// prepareSpanSearchQuery settles for a span search: a present but inverted range is refused the
// same as an absent one, before the reader is ever asked anything.
func TestFindSpans_RejectsInvertedTimeRange(t *testing.T) {
	tqs := initializeBareTestQueryService()

	query := SpanQueryParams{StartTimeMin: testWindowEnd, StartTimeMax: testWindowStart}
	seq := tqs.queryService.FindSpans(context.Background(), query)
	_, err := jiter.CollectWithErrors(seq)
	require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
	require.ErrorContains(t, err, "start_time_min must be before start_time_max")
}

// TestFindSpans_Pagination pins how a span search is bounded and paged, decided here rather than
// by the API handlers that decode it: the page size is the only bound, so an unset one gets the
// default and an oversized one is clamped; a page token is what the feature gate governs; and a
// reader that cannot paginate is never sent a token (RFC 0014 §6.2).
func TestFindSpans_Pagination(t *testing.T) {
	spanQuery := func(p tracestore.Pagination) tracestore.SpanQueryParams {
		return tracestore.SpanQueryParams{StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd, Pagination: p}
	}
	findSpans := func(tqs testQueryService, query tracestore.SpanQueryParams) error {
		request := SpanQueryParams{
			StartTimeMin: query.StartTimeMin,
			StartTimeMax: query.StartTimeMax,
			Pagination:   Pagination{PageSize: query.Pagination.PageSize, PageToken: string(query.Pagination.PageToken)},
		}
		_, err := jiter.CollectWithErrors(tqs.queryService.FindSpans(context.Background(), request))
		return err
	}
	expectDispatch := func(tqs testQueryService, caps tracestore.SearchCapabilities, want tracestore.SpanQueryParams) {
		tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(caps, nil)
		tqs.traceReader.On("FindSpans", mock.Anything, want).Return(emptySpanPage()).Once()
	}
	spanSearch := tracestore.SearchCapabilities{SpanSearch: true}
	paginating := tracestore.SearchCapabilities{SpanSearch: true, Paginated: true}

	t.Run("unset page size gets the default, gate or not", func(t *testing.T) {
		setPagination(t, false)
		tqs := initializeBareTestQueryService()
		expectDispatch(tqs, spanSearch, spanQuery(tracestore.Pagination{PageSize: DefaultPageSize}))
		require.NoError(t, findSpans(tqs, spanQuery(tracestore.Pagination{})))
		tqs.traceReader.AssertExpectations(t)
	})

	t.Run("oversized page size is clamped", func(t *testing.T) {
		tqs := initializeBareTestQueryService()
		expectDispatch(tqs, spanSearch, spanQuery(tracestore.Pagination{PageSize: tracestore.MaxPageSize}))
		require.NoError(t, findSpans(tqs, spanQuery(tracestore.Pagination{PageSize: tracestore.MaxPageSize + 1})))
		tqs.traceReader.AssertExpectations(t)
	})

	t.Run("token refused while the gate is disabled", func(t *testing.T) {
		setPagination(t, false)
		tqs := initializeBareTestQueryService()
		err := findSpans(tqs, spanQuery(tracestore.Pagination{PageSize: 10, PageToken: "opaque-cursor"}))
		require.ErrorIs(t, err, ErrPaginationDisabled)
		require.ErrorContains(t, err, PaginationGate.ID())
	})

	t.Run("token from the reader withheld while the gate is disabled", func(t *testing.T) {
		setPagination(t, false)
		tqs := initializeBareTestQueryService()
		tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(paginating, nil)
		tqs.traceReader.On("FindSpans", mock.Anything, mock.Anything).Return(spanPageWithToken("next-page"))
		chunks, err := jiter.CollectWithErrors(tqs.queryService.FindSpans(context.Background(),
			SpanQueryParams{StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd}))
		require.NoError(t, err)
		require.Len(t, chunks, 1)
		assert.Equal(t, 1, chunks[0].Results.SpanCount(), "the spans still come back")
		assert.Empty(t, chunks[0].NextPageToken, "the next request would refuse this token")
	})

	t.Run("token from the reader returned while the gate is enabled", func(t *testing.T) {
		enablePagination(t)
		tqs := initializeBareTestQueryService()
		tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(paginating, nil)
		tqs.traceReader.On("FindSpans", mock.Anything, mock.Anything).Return(spanPageWithToken("next-page"))
		chunks, err := jiter.CollectWithErrors(tqs.queryService.FindSpans(context.Background(),
			SpanQueryParams{StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd}))
		require.NoError(t, err)
		require.Len(t, chunks, 1)
		assert.Equal(t, tracestore.PageToken("next-page"), chunks[0].NextPageToken)
	})

	t.Run("token refused when the reader cannot paginate", func(t *testing.T) {
		enablePagination(t)
		tqs := initializeBareTestQueryService()
		tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(spanSearch, nil)
		err := findSpans(tqs, spanQuery(tracestore.Pagination{PageSize: 10, PageToken: "opaque-cursor"}))
		require.ErrorIs(t, err, tracestore.ErrPaginationUnsupported)
		tqs.traceReader.AssertNotCalled(t, "FindSpans", mock.Anything, mock.Anything)
	})

	t.Run("token with an unset page size reaches a paginating reader with the default", func(t *testing.T) {
		enablePagination(t)
		tqs := initializeBareTestQueryService()
		expectDispatch(tqs, paginating, spanQuery(tracestore.Pagination{PageSize: DefaultPageSize, PageToken: "opaque-cursor"}))
		require.NoError(t, findSpans(tqs, spanQuery(tracestore.Pagination{PageToken: "opaque-cursor"})))
		tqs.traceReader.AssertExpectations(t)
	})
}

func spanPageWithToken(token tracestore.PageToken) iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	traces := ptrace.NewTraces()
	traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	return func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
		yield(tracestore.PageChunk[ptrace.Traces]{Results: traces, NextPageToken: token}, nil)
	}
}

func emptySpanPage() iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	return func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
		yield(tracestore.PageChunk[ptrace.Traces]{Results: ptrace.NewTraces()}, nil)
	}
}

func TestFindSpans_WithLegacyBackend_UnsupportedError(t *testing.T) {
	tqs := initializeBareTestQueryService()
	tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{}, errors.New("unsupported")).Once()

	query := SpanQueryParams{StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd}
	seq := tqs.queryService.FindSpans(context.Background(), query)
	_, err := jiter.CollectWithErrors(seq)
	require.Equal(t, ErrSpanSearchUnsupported, err)
}

func TestFindSpans_WithUnsupportingBackend_UnsupportedError(t *testing.T) {
	tqs := initializeBareTestQueryService()
	tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{SpanSearch: false}, nil).Once()

	query := SpanQueryParams{StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd}
	seq := tqs.queryService.FindSpans(context.Background(), query)
	_, err := jiter.CollectWithErrors(seq)
	require.Equal(t, ErrSpanSearchUnsupported, err)
}

// TestFindSpans_ProjectionUnsupported pins that a column list is refused before the backend is
// consulted: the reader's capabilities are never asked for.
func TestFindSpans_ProjectionUnsupported(t *testing.T) {
	tqs := initializeBareTestQueryService()

	query := SpanQueryParams{
		StartTimeMin: testWindowStart,
		StartTimeMax: testWindowEnd,
		Projection:   []expression.Expression{p.Span().Duration.Term()},
	}
	seq := tqs.queryService.FindSpans(context.Background(), query)
	_, err := jiter.CollectWithErrors(seq)
	require.ErrorIs(t, err, ErrProjectionUnsupported)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	tqs.traceReader.AssertNotCalled(t, "SearchCapabilities", mock.Anything)
}

func TestArchiveTrace(t *testing.T) {
	paramsTraceIDs := []tracestore.GetTraceParams{{TraceID: testTraceID}}
	tests := []struct {
		name          string
		options       []testOption
		setupMocks    func(tqs *testQueryService)
		expectedError error
	}{
		{
			name:          "no options",
			options:       nil,
			setupMocks:    func(*testQueryService) {},
			expectedError: errNoArchiveSpanStorage,
		},
		{
			name:    "get trace error",
			options: []testOption{withArchiveTraceWriter()},
			setupMocks: func(tqs *testQueryService) {
				responseIter := iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					yield([]ptrace.Traces{}, assert.AnError)
				})
				tqs.traceReader.On("GetTraces", mock.Anything, paramsTraceIDs).
					Return(responseIter).Once()
			},
			expectedError: assert.AnError,
		},
		{
			name:    "archive writer error",
			options: []testOption{withArchiveTraceWriter()},
			setupMocks: func(tqs *testQueryService) {
				responseIter := iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					yield([]ptrace.Traces{makeTestTrace()}, nil)
				})
				tqs.traceReader.On("GetTraces", mock.Anything, paramsTraceIDs).
					Return(responseIter).Once()
				tqs.archiveTraceWriter.On("WriteTraces", mock.Anything, mock.AnythingOfType("ptrace.Traces")).
					Return(assert.AnError).Once()
			},
			expectedError: assert.AnError,
		},
		{
			name:    "success",
			options: []testOption{withArchiveTraceWriter()},
			setupMocks: func(tqs *testQueryService) {
				responseIter := iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					yield([]ptrace.Traces{makeTestTrace()}, nil)
				})
				tqs.traceReader.On("GetTraces", mock.Anything, paramsTraceIDs).
					Return(responseIter).Once()
				tqs.archiveTraceWriter.On("WriteTraces", mock.Anything, mock.AnythingOfType("ptrace.Traces")).
					Return(nil).Once()
			},
			expectedError: nil,
		},
		{
			name:    "trace not found",
			options: []testOption{withArchiveTraceWriter()},
			setupMocks: func(tqs *testQueryService) {
				responseIter := iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					yield([]ptrace.Traces{}, nil)
				})
				tqs.traceReader.On("GetTraces", mock.Anything, paramsTraceIDs).
					Return(responseIter).Once()
			},
			expectedError: spanstore.ErrTraceNotFound,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tqs := initializeTestService(test.options...)
			test.setupMocks(tqs)

			query := tracestore.GetTraceParams{
				TraceID: testTraceID,
			}

			err := tqs.queryService.ArchiveTrace(context.Background(), query)
			if test.expectedError != nil {
				require.ErrorIs(t, err, test.expectedError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestArchiveTrace_ArchiveOnlyTraceNotFound(t *testing.T) {
	query := tracestore.GetTraceParams{TraceID: testTraceID}
	tqs := initializeTestService(withArchiveTraceReader(), withArchiveTraceWriter())
	// mocks.Reader.GetTraces packs variadic params into a single slice argument.
	tqs.traceReader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{query}).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield(nil, nil)
		})).Once()

	err := tqs.queryService.ArchiveTrace(t.Context(), query)

	require.ErrorIs(t, err, spanstore.ErrTraceNotFound)
	tqs.traceReader.AssertExpectations(t)
	tqs.archiveTraceReader.AssertNotCalled(t, "GetTraces")
	tqs.archiveTraceWriter.AssertNotCalled(t, "WriteTraces")
}

func TestGetDependencies(t *testing.T) {
	tqs := initializeTestService()
	expected := []model.DependencyLink{
		{Parent: "killer", Child: "queen", CallCount: 12},
	}
	endTs := time.Unix(0, 1476374248550*millisToNanosMultiplier)
	tqs.depsReader.On("GetDependencies", mock.Anything, depstore.QueryParameters{
		StartTime: endTs.Add(-defaultDependencyLookbackDuration),
		EndTime:   endTs,
	}).Return(expected, nil).Once()

	actualDependencies, err := tqs.queryService.GetDependencies(context.Background(), endTs, defaultDependencyLookbackDuration)
	require.NoError(t, err)
	assert.Equal(t, expected, actualDependencies)
}

func TestGetDependenciesForwardsTheReaderError(t *testing.T) {
	tqs := initializeTestService()
	endTs := time.Unix(0, 1476374248550*millisToNanosMultiplier)
	tqs.depsReader.On("GetDependencies", mock.Anything, depstore.QueryParameters{
		StartTime: endTs.Add(-defaultDependencyLookbackDuration),
		EndTime:   endTs,
	}).Return(nil, assert.AnError).Once()

	_, err := tqs.queryService.GetDependencies(context.Background(), endTs, defaultDependencyLookbackDuration)
	require.ErrorIs(t, err, assert.AnError)
}

// Consolidate Underlimit, Overlimit and Exactly at limit tests
func TestMaxSpansPerTrace(t *testing.T) {
	tests := []struct {
		name          string
		maxTraceSize  int
		createTraces  func() []ptrace.Traces
		expectedSpans int
		expectWarning bool
		warning       string
	}{
		{
			name:         "under_limit",
			maxTraceSize: 5,
			createTraces: func() []ptrace.Traces {
				trace := ptrace.NewTraces()
				scopes := trace.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty()
				for i := 0; i < 3; i++ {
					span := scopes.Spans().AppendEmpty()
					span.SetTraceID(testTraceID)
					span.SetSpanID(pcommon.SpanID([8]byte{byte(i + 1)}))
					span.SetName(fmt.Sprintf("span-%d", i))
				}
				return []ptrace.Traces{trace}
			},
			expectedSpans: 3,
			expectWarning: false,
		},
		{
			name:         "over_limit",
			maxTraceSize: 3,
			createTraces: func() []ptrace.Traces {
				trace1 := ptrace.NewTraces()
				scopes1 := trace1.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty()
				for i := 0; i < 3; i++ {
					span := scopes1.Spans().AppendEmpty()
					span.SetTraceID(testTraceID)
					span.SetSpanID(pcommon.SpanID([8]byte{byte(i + 1)}))
					span.SetName(fmt.Sprintf("span-%d", i))
				}

				trace2 := ptrace.NewTraces()
				scopes2 := trace2.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty()
				for i := 3; i < 5; i++ {
					span := scopes2.Spans().AppendEmpty()
					span.SetTraceID(testTraceID)
					span.SetSpanID(pcommon.SpanID([8]byte{byte(i + 1)}))
					span.SetName(fmt.Sprintf("span-%d", i))
				}
				return []ptrace.Traces{trace1, trace2}
			},
			expectedSpans: 3,
			expectWarning: true,
			warning:       "too many spans, showing first 3 only",
		},
		{
			name:         "exactly_at_limit",
			maxTraceSize: 3,
			createTraces: func() []ptrace.Traces {
				trace := ptrace.NewTraces()
				scopes := trace.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty()
				for i := 0; i < 3; i++ {
					span := scopes.Spans().AppendEmpty()
					span.SetTraceID(testTraceID)
					span.SetSpanID(pcommon.SpanID([8]byte{byte(i + 1)}))
					span.SetName(fmt.Sprintf("span-%d", i))
				}
				return []ptrace.Traces{trace}
			},
			expectedSpans: 3,
			expectWarning: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			traces := tt.createTraces()
			responseIter := iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
				for _, trace := range traces {
					if !yield([]ptrace.Traces{trace}, nil) {
						return
					}
				}
			})

			traceReader := &tracestoremocks.Reader{}
			dependencyStorage := &depstoremocks.Reader{}
			options := QueryServiceOptions{
				MaxSpansPerTrace: tt.maxTraceSize,
			}
			tqs := &testQueryService{}
			tqs.queryService = NewQueryService(traceReader, dependencyStorage, options)

			params := GetTraceParams{
				TraceIDs: []tracestore.GetTraceParams{{TraceID: testTraceID}},
			}
			traceReader.On("GetTraces", mock.Anything, params.TraceIDs).
				Return(responseIter).Once()

			getTracesIter := tqs.queryService.GetTraces(context.Background(), params)
			gotChunks, err := jiter.FlattenWithErrors(getTracesIter)
			require.NoError(t, err)
			require.Len(t, gotChunks, 1)
			require.Equal(t, tt.expectWarning, gotChunks[0].Truncated)

			// count total spans
			actualSpans := gotChunks[0].Spans.SpanCount()
			require.Equal(t, tt.expectedSpans, actualSpans)

			// check warning
			firstSpan := gotChunks[0].Spans.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
			warningsAttr, hasWarning := firstSpan.Attributes().Get("@jaeger@warnings")

			if tt.expectWarning {
				require.True(t, hasWarning, "expected warning but none found")
				require.Equal(t, pcommon.ValueTypeSlice, warningsAttr.Type())
				require.Equal(t, []any{tt.warning}, warningsAttr.Slice().AsRaw())
			} else {
				require.False(t, hasWarning, "unexpected warning found")
			}
		})
	}
}

func TestGetTraces_TruncatedTraceLosesCopyOfFirstSpan(t *testing.T) {
	trace := ptrace.NewTraces()
	spans := trace.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for _, name := range []string{"a", "a", "b", "c"} {
		span := spans.AppendEmpty()
		span.SetTraceID(testTraceID)
		span.SetSpanID(pcommon.SpanID([8]byte{name[0]}))
		span.SetName(name)
	}
	missingParentID := pcommon.SpanID([8]byte{9})
	spans.At(0).SetParentSpanID(missingParentID)
	spans.At(1).SetParentSpanID(missingParentID)
	reader := new(tracestoremocks.Reader)
	reader.On("GetTraces", mock.Anything, mock.Anything).Return(traceBatches([]ptrace.Traces{trace})).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{MaxSpansPerTrace: 3})

	chunks, err := jiter.FlattenWithErrors(
		qs.GetTraces(context.Background(), GetTraceParams{
			TraceIDs: []tracestore.GetTraceParams{{TraceID: testTraceID}},
		}),
	)
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.True(t, chunks[0].Truncated)
	var names []string
	var warnings [][]string
	for _, span := range jptrace.SpanIter(chunks[0].Spans) {
		names = append(names, span.Name())
		warnings = append(warnings, jptrace.GetWarnings(span))
	}
	assert.Equal(t, []string{"a", "b"}, names)
	assert.Equal(t, [][]string{
		{
			"parent span ID=0900000000000000 is not in the trace; skipping clock skew adjustment",
			"too many spans, showing first 3 only",
		},
		nil,
	}, warnings)
}

// chunksOfTrace returns a storage iterator that yields the trace in single-span chunks,
// and a counter of the chunks that the consumer pulled from it.
func chunksOfTrace(traceID pcommon.TraceID, chunkCount int) (iter.Seq2[[]ptrace.Traces, error], *int) {
	pulledChunks := 0
	return func(yield func([]ptrace.Traces, error) bool) {
		for i := range chunkCount {
			trace := ptrace.NewTraces()
			span := trace.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
			span.SetTraceID(traceID)
			span.SetSpanID(pcommon.SpanID([8]byte{byte(i + 1)}))
			pulledChunks++
			if !yield([]ptrace.Traces{trace}, nil) {
				return
			}
		}
	}, &pulledChunks
}

func TestGetTraces_StopsReaderAtMaxSpansPerTrace(t *testing.T) {
	const (
		chunkCount   = 10
		maxTraceSize = 3
	)
	otherTraceID := pcommon.TraceID([16]byte{2})
	const interceptedAttribute = "intercepted"
	markSpansIntercepted := fakeInterceptor{
		onResult: func(traces []ptrace.Traces) ([]ptrace.Traces, error) {
			for _, trace := range traces {
				for _, span := range jptrace.SpanIter(trace) {
					span.Attributes().PutBool(interceptedAttribute, true)
				}
			}
			return traces, nil
		},
	}
	tests := []struct {
		name                     string
		maxTraceSize             int
		traceIDs                 []tracestore.GetTraceParams
		rawTraces                bool
		interceptors             []queryinterceptor.Interceptor
		expectedPulledChunks     int
		expectedSpans            int
		expectedInterceptedSpans int
		expectedTruncated        bool
	}{
		{
			name:                 "single trace over the limit stops the reader",
			maxTraceSize:         maxTraceSize,
			traceIDs:             []tracestore.GetTraceParams{{TraceID: testTraceID}},
			expectedPulledChunks: maxTraceSize + 1,
			expectedSpans:        maxTraceSize,
			expectedTruncated:    true,
		},
		{
			name:                 "single trace at the limit is loaded whole",
			maxTraceSize:         chunkCount,
			traceIDs:             []tracestore.GetTraceParams{{TraceID: testTraceID}},
			expectedPulledChunks: chunkCount,
			expectedSpans:        chunkCount,
		},
		{
			name:                 "several trace IDs drain the reader",
			maxTraceSize:         maxTraceSize,
			traceIDs:             []tracestore.GetTraceParams{{TraceID: testTraceID}, {TraceID: otherTraceID}},
			expectedPulledChunks: chunkCount,
			expectedSpans:        maxTraceSize,
			expectedTruncated:    true,
		},
		{
			name:                 "raw trace over the limit stops the reader",
			maxTraceSize:         maxTraceSize,
			traceIDs:             []tracestore.GetTraceParams{{TraceID: testTraceID}},
			rawTraces:            true,
			expectedPulledChunks: maxTraceSize + 1,
			expectedSpans:        maxTraceSize,
			expectedTruncated:    true,
		},
		{
			name:                 "no limit drains the reader",
			maxTraceSize:         0,
			traceIDs:             []tracestore.GetTraceParams{{TraceID: testTraceID}},
			expectedPulledChunks: chunkCount,
			expectedSpans:        chunkCount,
		},
		{
			name:                 "single trace with a query interceptor stops the reader",
			maxTraceSize:         maxTraceSize,
			traceIDs:             []tracestore.GetTraceParams{{TraceID: testTraceID}},
			interceptors:         []queryinterceptor.Interceptor{markSpansIntercepted},
			expectedPulledChunks: maxTraceSize + 1,
			expectedSpans:        maxTraceSize,
			// Every returned span has passed through the interceptor.
			expectedInterceptedSpans: maxTraceSize,
			expectedTruncated:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks, pulledChunks := chunksOfTrace(testTraceID, chunkCount)
			traceReader := &tracestoremocks.Reader{}
			traceReader.On("GetTraces", mock.Anything, tt.traceIDs).
				Return(chunks).Once()
			queryService := NewQueryService(traceReader, &depstoremocks.Reader{}, QueryServiceOptions{
				MaxSpansPerTrace: tt.maxTraceSize,
				Interceptors:     tt.interceptors,
			})

			gotChunks, err := jiter.FlattenWithErrors(queryService.GetTraces(context.Background(), GetTraceParams{
				TraceIDs:  tt.traceIDs,
				RawTraces: tt.rawTraces,
			}))
			require.NoError(t, err)

			spanCount := 0
			interceptedSpanCount := 0
			for _, chunk := range gotChunks {
				spanCount += chunk.Spans.SpanCount()
				for _, span := range jptrace.SpanIter(chunk.Spans) {
					if _, isIntercepted := span.Attributes().Get(interceptedAttribute); isIntercepted {
						interceptedSpanCount++
					}
				}
			}
			assert.Equal(t, tt.expectedSpans, spanCount)
			assert.Equal(t, tt.expectedInterceptedSpans, interceptedSpanCount)
			assert.Equal(t, tt.expectedPulledChunks, *pulledChunks)
			lastChunk := gotChunks[len(gotChunks)-1]
			assert.Equal(t, tt.expectedTruncated, lastChunk.Truncated)
			firstSpan := lastChunk.Spans.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
			_, hasWarning := firstSpan.Attributes().Get(jptrace.WarningsAttribute)
			assert.Equal(t, tt.expectedTruncated, hasWarning)
		})
	}
}

func TestGetTraces_StopsArchiveReaderAtMaxSpansPerTrace(t *testing.T) {
	const maxTraceSize = 3
	otherTraceID := pcommon.TraceID([16]byte{2})
	traceIDs := []tracestore.GetTraceParams{{TraceID: otherTraceID}, {TraceID: testTraceID}}

	primaryChunks, _ := chunksOfTrace(otherTraceID, 1)
	traceReader := &tracestoremocks.Reader{}
	traceReader.On("GetTraces", mock.Anything, traceIDs).
		Return(primaryChunks).Once()

	archiveChunks, pulledArchiveChunks := chunksOfTrace(testTraceID, 10)
	archiveTraceReader := &tracestoremocks.Reader{}
	archiveTraceReader.On("GetTraces", mock.Anything, traceIDs[1:]).
		Return(archiveChunks).Once()

	queryService := NewQueryService(traceReader, &depstoremocks.Reader{}, QueryServiceOptions{
		MaxSpansPerTrace:   maxTraceSize,
		ArchiveTraceReader: archiveTraceReader,
	})
	gotChunks, err := jiter.FlattenWithErrors(queryService.GetTraces(context.Background(), GetTraceParams{
		TraceIDs: traceIDs,
	}))
	require.NoError(t, err)
	require.Len(t, gotChunks, 2)
	assert.Equal(t, maxTraceSize, gotChunks[1].Spans.SpanCount())
	assert.Equal(t, maxTraceSize+1, *pulledArchiveChunks)
}

// truncationWarnings lists the spans that have warnings, each as the first byte of its trace ID,
// its span ID and the warnings.
func truncationWarnings(chunks []tracestore.TraceChunk) []string {
	var descriptions []string
	for _, chunk := range chunks {
		for _, span := range jptrace.SpanIter(chunk.Spans) {
			if warnings := jptrace.GetWarnings(span); len(warnings) > 0 {
				descriptions = append(descriptions, fmt.Sprintf("%x[%d] %v", chunk.TraceID[0], span.SpanID()[0], warnings))
			}
		}
	}
	return descriptions
}

func TestGetTraces_LimitsRawTraces(t *testing.T) {
	const warningAtLimit3 = " [too many spans, showing first 3 only]"
	tests := []struct {
		name             string
		maxSpansPerTrace int
		batches          [][]ptrace.Traces
		hiddenSpanIDs    []byte
		want             [][]string
		wantWarnings     []string
	}{
		{
			name:             "trace not found",
			maxSpansPerTrace: 3,
		},
		{
			name:             "exactly at the limit",
			maxSpansPerTrace: 3,
			batches:          [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3)}},
			want:             [][]string{{"a[1 2]"}, {"a[3]"}},
		},
		{
			name:             "one above the limit",
			maxSpansPerTrace: 3,
			batches:          [][]ptrace.Traces{{spansOf(traceIDA, 1)}, {spansOf(traceIDA, 2, 3)}, {spansOf(traceIDA, 4)}},
			want:             [][]string{{"a[1]"}, {"a[2 3] truncated"}},
			wantWarnings:     []string{"a[2]" + warningAtLimit3},
		},
		{
			name:             "several traces",
			maxSpansPerTrace: 3,
			batches: [][]ptrace.Traces{
				{spansOf(traceIDA, 1, 2)},
				{spansOf(traceIDA, 3, 4)},
				{spansOf(traceIDB, 1, 2, 3)},
			},
			want:         [][]string{{"a[1 2]"}, {"a[3] truncated"}, {"b[1 2 3]"}},
			wantWarnings: []string{"a[3]" + warningAtLimit3},
		},
		{
			name:    "no limit",
			batches: [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3, 4)}},
			want:    [][]string{{"a[1 2]"}, {"a[3 4]"}},
		},
		{
			name:             "an interceptor removes the first span of the last chunk",
			maxSpansPerTrace: 3,
			batches:          [][]ptrace.Traces{{spansOf(traceIDA, 1)}, {spansOf(traceIDA, 2, 3)}, {spansOf(traceIDA, 4)}},
			hiddenSpanIDs:    []byte{2},
			want:             [][]string{{"a[1]"}, {"a[3] truncated"}},
			wantWarnings:     []string{"a[3]" + warningAtLimit3},
		},
		{
			name:             "an interceptor removes every span of the last chunk",
			maxSpansPerTrace: 3,
			batches:          [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3, 4)}},
			hiddenSpanIDs:    []byte{3},
			want:             [][]string{{"a[1 2]"}, {"a[] truncated"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			qs := NewQueryService(
				&multiBatchReader{fakeReader: &fakeReader{}, batches: tt.batches},
				nil,
				QueryServiceOptions{
					MaxSpansPerTrace: tt.maxSpansPerTrace,
					Interceptors:     []queryinterceptor.Interceptor{fakeInterceptor{onResult: hideSpans(tt.hiddenSpanIDs...)}},
				},
			)
			var chunks []tracestore.TraceChunk
			got := describeChunks(func(yield func([]tracestore.TraceChunk, error) bool) {
				for batch, err := range qs.GetTraces(t.Context(), GetTraceParams{
					TraceIDs:  []tracestore.GetTraceParams{{TraceID: traceIDA}, {TraceID: traceIDB}},
					RawTraces: true,
				}) {
					chunks = append(chunks, batch...)
					if !yield(batch, err) {
						return
					}
				}
			})
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantWarnings, truncationWarnings(chunks))
		})
	}
}

func TestGetTraces_LimitsRawTracesOfTheArchive(t *testing.T) {
	archiveReader := &multiBatchReader{
		fakeReader: &fakeReader{},
		batches:    [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3, 4)}},
	}
	qs := NewQueryService(&multiBatchReader{fakeReader: &fakeReader{}}, nil, QueryServiceOptions{
		MaxSpansPerTrace:   3,
		ArchiveTraceReader: archiveReader,
	})
	chunks, err := jiter.FlattenWithErrors(qs.GetTraces(t.Context(), GetTraceParams{
		TraceIDs:  []tracestore.GetTraceParams{{TraceID: traceIDA}},
		RawTraces: true,
	}))
	require.NoError(t, err)
	require.Len(t, chunks, 2)
	assert.Equal(t, "a[3] truncated", describeChunk(chunks[1]))
	assert.Equal(t, []string{"a[3] [too many spans, showing first 3 only]"}, truncationWarnings(chunks))
}

func TestGetTraces_MaxSpansPerTraceOfTheRequest(t *testing.T) {
	tests := []struct {
		name           string
		operatorLimit  int
		requestedLimit int
		want           string
		wantWarnings   []string
		wantErr        string
	}{
		{
			name:          "not set",
			operatorLimit: 3,
			want:          "a[1 2 3] truncated",
			wantWarnings:  []string{"a[1] [too many spans, showing first 3 only]"},
		},
		{
			name:           "below the limit of the operator",
			operatorLimit:  3,
			requestedLimit: 2,
			want:           "a[1 2] truncated",
			wantWarnings:   []string{"a[1] [too many spans, showing first 2 only]"},
		},
		{
			name:           "equal to the limit of the operator",
			operatorLimit:  3,
			requestedLimit: 3,
			want:           "a[1 2 3] truncated",
			wantWarnings:   []string{"a[1] [too many spans, showing first 3 only]"},
		},
		{
			name:           "one above the limit of the operator",
			operatorLimit:  3,
			requestedLimit: 4,
			wantErr:        "max_spans_per_trace is above the limit of the server: requested 4, the limit is 3",
		},
		{
			name:           "the operator set no limit",
			requestedLimit: 2,
			want:           "a[1 2] truncated",
			wantWarnings:   []string{"a[1] [too many spans, showing first 2 only]"},
		},
		{
			name: "neither is set",
			want: "a[1 2 3 4]",
		},
	}
	for _, storage := range []string{"primary", "archive"} {
		for _, tt := range tests {
			t.Run(storage+"/"+tt.name, func(t *testing.T) {
				reader := &multiBatchReader{
					fakeReader: &fakeReader{},
					batches:    [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3, 4)}},
				}
				primaryReader := reader
				options := QueryServiceOptions{MaxSpansPerTrace: tt.operatorLimit}
				if storage == "archive" {
					primaryReader = &multiBatchReader{fakeReader: &fakeReader{}}
					options.ArchiveTraceReader = reader
				}
				chunks, err := jiter.FlattenWithErrors(NewQueryService(primaryReader, nil, options).GetTraces(t.Context(), GetTraceParams{
					TraceIDs:         []tracestore.GetTraceParams{{TraceID: traceIDA}},
					MaxSpansPerTrace: tt.requestedLimit,
				}))
				if tt.wantErr != "" {
					require.ErrorIs(t, err, ErrMaxSpansPerTraceTooHigh)
					require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
					require.EqualError(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				require.Len(t, chunks, 1)
				assert.Equal(t, tt.want, describeChunk(chunks[0]))
				assert.Equal(t, tt.wantWarnings, truncationWarnings(chunks))
			})
		}
	}
}

func TestGetTraces_ValidatesTraceIDs(t *testing.T) {
	distinctTraceIDs := func(count int) []tracestore.GetTraceParams {
		traceIDs := make([]tracestore.GetTraceParams, count)
		for i := range traceIDs {
			binary.BigEndian.PutUint64(traceIDs[i].TraceID[8:], uint64(i+1))
		}
		return traceIDs
	}
	tests := []struct {
		name     string
		limit    int
		traceIDs []tracestore.GetTraceParams
		wantErr  string
	}{
		{
			name:    "no trace IDs",
			limit:   3,
			wantErr: "invalid query: the request contains no trace IDs",
		},
		{
			name:     "at the limit",
			limit:    3,
			traceIDs: distinctTraceIDs(3),
		},
		{
			name:     "one trace ID above the limit",
			limit:    3,
			traceIDs: distinctTraceIDs(4),
			wantErr:  "invalid query: the request contains 4 trace IDs, and the limit is 3",
		},
		{
			name:     "at the default limit",
			traceIDs: distinctTraceIDs(DefaultMaxTraceIDsPerQuery),
		},
		{
			name:     "one trace ID above the default limit",
			traceIDs: distinctTraceIDs(DefaultMaxTraceIDsPerQuery + 1),
			wantErr:  "invalid query: the request contains 10001 trace IDs, and the limit is 10000",
		},
		{
			name:  "repeated trace ID with another time range",
			limit: 3,
			traceIDs: []tracestore.GetTraceParams{
				{TraceID: pcommon.TraceID{15: 0xa}},
				{TraceID: pcommon.TraceID{15: 2}},
				{
					TraceID: pcommon.TraceID{15: 0xa},
					Start:   time.Unix(1, 0),
				},
			},
			wantErr: "invalid query: the request contains the trace ID \"0000000000000000000000000000000a\" more than once",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := new(tracestoremocks.Reader)
			if tt.wantErr == "" {
				reader.On("GetTraces", mock.Anything, tt.traceIDs).Return(traceBatches()).Once()
			}
			qs := NewQueryService(reader, nil, QueryServiceOptions{MaxTraceIDsPerQuery: tt.limit})
			_, err := jiter.FlattenWithErrors(qs.GetTraces(t.Context(), GetTraceParams{TraceIDs: tt.traceIDs}))
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
				require.EqualError(t, err, tt.wantErr)
				reader.AssertNotCalled(t, "GetTraces", mock.Anything, mock.Anything)
			}
			reader.AssertExpectations(t)
		})
	}
}

// recordingWriter keeps what it is asked to write.
type recordingWriter struct {
	writtenChunks []tracestore.TraceChunk
}

func (w *recordingWriter) WriteTraces(_ context.Context, spans ptrace.Traces) error {
	w.writtenChunks = append(w.writtenChunks, tracestore.TraceChunk{TraceID: jptrace.GetTraceID(spans), Spans: spans})
	return nil
}

func TestArchiveTrace_LimitsSpans(t *testing.T) {
	tests := []struct {
		name             string
		maxSpansPerTrace int
		batches          [][]ptrace.Traces
		readerErr        error
		want             []string
	}{
		{
			name:             "exactly at the limit",
			maxSpansPerTrace: 4,
			batches:          [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3, 4)}},
			want:             []string{"a[1 2]", "a[3 4]"},
		},
		{
			name:             "one above the limit",
			maxSpansPerTrace: 3,
			batches:          [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3, 4)}},
			want:             []string{"a[1 2]", "a[3]"},
		},
		{
			name:    "no limit",
			batches: [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}, {spansOf(traceIDA, 3, 4)}},
			want:    []string{"a[1 2]", "a[3 4]"},
		},
		{
			name:             "the reader fails after a part of the trace",
			maxSpansPerTrace: 2,
			batches:          [][]ptrace.Traces{{spansOf(traceIDA, 1, 2)}},
			readerErr:        assert.AnError,
			want:             []string{"a[1 2]"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := tracestore.GetTraceParams{TraceID: traceIDA}
			tqs := initializeTestService()
			tqs.traceReader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{query}).
				Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
					for _, batch := range tt.batches {
						if !yield(batch, nil) {
							return
						}
					}
					if tt.readerErr != nil {
						yield(nil, tt.readerErr)
					}
				})).Once()
			writer := &recordingWriter{}
			qs := NewQueryService(tqs.traceReader, nil, QueryServiceOptions{
				MaxSpansPerTrace:   tt.maxSpansPerTrace,
				ArchiveTraceWriter: writer,
			})

			require.ErrorIs(t, qs.ArchiveTrace(t.Context(), query), tt.readerErr)
			var got []string
			for _, chunk := range writer.writtenChunks {
				got = append(got, describeChunk(chunk))
			}
			assert.Equal(t, tt.want, got)
			assert.Empty(t, truncationWarnings(writer.writtenChunks))
		})
	}
}

// twoTraceReader finds traceIDA and traceIDB, so that the query service loads both in one call.
type twoTraceReader struct {
	*multiBatchReader
}

func (twoTraceReader) FindTraceIDs(
	context.Context,
	tracestore.TraceQueryParams,
) iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
		yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
			Results: []tracestore.FoundTraceID{{TraceID: traceIDA}, {TraceID: traceIDB}},
		}, nil)
	}
}

func TestFindTraceSummaries_ErrUnsupported_LimitsSpans(t *testing.T) {
	batches := func() [][]ptrace.Traces {
		return [][]ptrace.Traces{
			{spansOf(traceIDA, 1, 2)},
			{spansOf(traceIDA, 3, 4)},
			{spansOf(traceIDB, 1, 2, 3)},
		}
	}
	type summaryFields struct {
		TraceID   pcommon.TraceID
		SpanCount int
		Truncated bool
	}
	tests := []struct {
		name             string
		maxSpansPerTrace int
		hiddenSpanIDs    []byte
		want             []summaryFields
	}{
		{
			name:             "one trace above the limit and one exactly at it",
			maxSpansPerTrace: 3,
			want: []summaryFields{
				{TraceID: traceIDA, SpanCount: 3, Truncated: true},
				{TraceID: traceIDB, SpanCount: 3},
			},
		},
		{
			name: "no limit",
			want: []summaryFields{
				{TraceID: traceIDA, SpanCount: 4},
				{TraceID: traceIDB, SpanCount: 3},
			},
		},
		{
			name:             "an interceptor removes every span of the last chunk",
			maxSpansPerTrace: 3,
			hiddenSpanIDs:    []byte{3},
			want: []summaryFields{
				{TraceID: traceIDA, SpanCount: 2, Truncated: true},
				{TraceID: traceIDB, SpanCount: 2},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			qs := NewQueryService(
				twoTraceReader{&multiBatchReader{
					fakeReader: &fakeReader{summaryErr: errors.ErrUnsupported},
					batches:    batches(),
				}},
				nil,
				QueryServiceOptions{
					MaxSpansPerTrace: tt.maxSpansPerTrace,
					Interceptors:     []queryinterceptor.Interceptor{fakeInterceptor{onResult: hideSpans(tt.hiddenSpanIDs...)}},
				},
			)
			summaries, err := flattenPageChunks(qs.FindTraceSummaries(t.Context(), searchQuery(TraceQueryParams{})))
			require.NoError(t, err)
			var got []summaryFields
			for _, summary := range summaries {
				got = append(got, summaryFields{
					TraceID:   summary.TraceID,
					SpanCount: summary.SpanCount,
					Truncated: summary.Truncated,
				})
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestQueryServiceGetServicesReturnsEmptySlice(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	reader.
		On("GetServices", mock.Anything).
		Return(nil, nil).Once()

	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	services, err := qs.GetServices(context.Background())

	require.NoError(t, err)
	require.NotNil(t, services)
	require.Empty(t, services)
}

// mockSummaryReader is a tracestore.Reader whose FindTraceSummaries computes
// summaries natively (rather than yielding ErrUnsupported).
// testWindowStart and testWindowEnd are the time range a search carries when the test is about
// something other than its envelope.
var (
	testWindowEnd   = time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	testWindowStart = testWindowEnd.Add(-time.Hour)
)

// TestFindTraceSummaries_PaginatedRequestLeavesSearchDepthUnset covers the half of the
// search-depth default that TestFindTraces_EnvelopeIsSettledOnce leaves out:
// FindTraceSummaries shares prepareSearchQuery with FindTraces
// but does admit Pagination (RFC 0014 §4), so a paginated request must not also get
// DefaultSearchDepth — the two bounds are mutually exclusive, and the caller sent only one.
func TestFindTraceSummaries_PaginatedRequestLeavesSearchDepthUnset(t *testing.T) {
	enablePagination(t)
	var got tracestore.TraceQueryParams
	reader := new(tracestoremocks.Reader)
	reader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}, nil)
	reader.On("FindTraceSummaries", mock.Anything, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Run(func(args mock.Arguments) {
			got = args.Get(1).(tracestore.TraceQueryParams)
		}).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{Results: []tracestore.TraceSummary{{RootServiceName: "svc"}}}, nil)
		})).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	_, err := flattenPageChunks(qs.FindTraceSummaries(context.Background(), TraceQueryParams{
		Attributes:   pcommon.NewMap(),
		StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd,
		Pagination: &Pagination{PageSize: 20},
	}))
	require.NoError(t, err)
	assert.Zero(t, got.SearchDepth, "the default must not be applied alongside Pagination")
	assert.Equal(t, &tracestore.Pagination{PageSize: 20}, got.Pagination)
}

type mockSummaryReader struct {
	tracestoremocks.Reader
	summaries     []tracestore.TraceSummary
	nextPageToken string
	err           error
}

func (m *mockSummaryReader) FindTraceSummaries(_ context.Context, _ tracestore.TraceQueryParams) iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
		if m.err != nil {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, m.err)
			return
		}
		if len(m.summaries) > 0 {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{
				Results:       m.summaries,
				NextPageToken: tracestore.PageToken(m.nextPageToken),
			}, nil)
		}
	}
}

// flattenPageChunks returns the results that seq yields before its first error, together
// with that error.
func flattenPageChunks[T any](seq iter.Seq2[PageChunk[[]T], error]) ([]T, error) {
	var results []T
	for chunk, err := range seq {
		if err != nil {
			return results, err
		}
		results = append(results, chunk.Results...)
	}
	return results, nil
}

func TestFindTraceIDs_ReturnsEveryChunk(t *testing.T) {
	var (
		firstChunk  = []tracestore.FoundTraceID{{TraceID: pcommon.TraceID([16]byte{0xa})}}
		secondChunk = []tracestore.FoundTraceID{{TraceID: pcommon.TraceID([16]byte{0xb}), Start: time.Unix(100, 0), End: time.Unix(200, 0)}}
	)
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			_ = yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: firstChunk}, nil) &&
				yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: secondChunk, NextPageToken: "next-page"}, nil)
		})).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	chunks, err := jiter.CollectWithErrors(qs.FindTraceIDs(t.Context(), searchQuery(TraceQueryParams{ServiceName: "svc"})))
	require.NoError(t, err)
	assert.Equal(t, []PageChunk[[]tracestore.FoundTraceID]{
		{Results: firstChunk},
		{Results: secondChunk, NextPageToken: "next-page"},
	}, chunks)
}

func TestFindTraceIDs_RefusedQuerySkipsStorage(t *testing.T) {
	reader := declaresSearchWithoutServiceName(new(tracestoremocks.Reader), false)
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	_, err := jiter.CollectWithErrors(qs.FindTraceIDs(t.Context(), searchQuery(TraceQueryParams{})))
	require.ErrorIs(t, err, ErrServiceNameRequired)
	reader.AssertNotCalled(t, "FindTraceIDs")
}

func TestFindTraceIDs_ReaderError(t *testing.T) {
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, assert.AnError)
		})).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	_, err := jiter.CollectWithErrors(qs.FindTraceIDs(t.Context(), searchQuery(TraceQueryParams{ServiceName: "svc"})))
	require.ErrorIs(t, err, assert.AnError)
}

// TestFindTraceIDs_StoresTheContextOfTheQueryHooks pins what FindTraces relies on to give
// the result hooks the context that the query hooks returned.
func TestFindTraceIDs_StoresTheContextOfTheQueryHooks(t *testing.T) {
	tests := []struct {
		name       string
		onQueryCtx func(context.Context) context.Context
	}{
		{
			name: "a query hook derives its context from the one it received",
			onQueryCtx: func(ctx context.Context) context.Context {
				return context.WithValue(ctx, ctxKey{}, "from-onquery")
			},
		},
		{
			// The context of the query hook does not carry the holder, so the holder is
			// found only in the context that FindTraceIDs received.
			name: "a query hook returns a context that it did not derive",
			onQueryCtx: func(context.Context) context.Context {
				return context.WithValue(context.Background(), ctxKey{}, "from-onquery")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			next := &fakeReader{}
			qs := interceptedService(next, fakeInterceptor{onQueryCtx: test.onQueryCtx})
			ctx := queryContextHolderKey{}.withHolder(t.Context())

			_, err := jiter.CollectWithErrors(qs.FindTraceIDs(ctx, searchQuery(TraceQueryParams{})))
			require.NoError(t, err)
			assert.Equal(t, "from-onquery", queryContextHolderKey{}.load(ctx).Value(ctxKey{}))
			assert.Equal(t, "from-onquery", next.gotFindTraceIDsCtx.Value(ctxKey{}))
		})
	}
}

func TestFindTraceSummaries_NativePath(t *testing.T) {
	want := []tracestore.TraceSummary{{RootServiceName: "native", Truncated: true}}
	nativeReader := &mockSummaryReader{summaries: want, nextPageToken: "next-page"}
	declaresSearchWithoutServiceName(&nativeReader.Reader, true)

	depsMock := initializeTestService().depsReader
	qs := NewQueryService(nativeReader, depsMock, QueryServiceOptions{})

	chunks, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), filterQuery(nil)))
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.Equal(t, want, chunks[0].Results)
	assert.Equal(t, "next-page", chunks[0].NextPageToken)
	// The fallback should NOT have searched for trace IDs on the native reader.
	nativeReader.AssertNotCalled(t, "FindTraceIDs")
}

// TestFindTraceSummaries_NativeError verifies that a non-ErrUnsupported error
// yielded by FindTraceSummaries is propagated to the caller without the fallback.
func TestFindTraceSummaries_NativeError(t *testing.T) {
	errReader := &mockSummaryReader{
		err: assert.AnError,
	}
	declaresSearchWithoutServiceName(&errReader.Reader, true)
	depsMock := initializeTestService().depsReader
	qs := NewQueryService(errReader, depsMock, QueryServiceOptions{})

	_, err := flattenPageChunks(qs.FindTraceSummaries(context.Background(), filterQuery(nil)))
	require.ErrorIs(t, err, assert.AnError)
	errReader.AssertNotCalled(t, "FindTraceIDs")
}

// TestFindTraceSummaries_CapabilityRefusalIsNotAFallback pins that a reader refusing the
// query for a capability it lacks, which also matches errors.ErrUnsupported, reaches the
// caller rather than triggering the fallback that would only be refused again.
func TestFindTraceSummaries_CapabilityRefusalIsNotAFallback(t *testing.T) {
	enablePagination(t)
	for name, query := range map[string]TraceQueryParams{
		"unpaginated": filterQuery(nil),
		"paginated":   paginatedQuery(10),
	} {
		t.Run(name, func(t *testing.T) {
			refusingReader := &mockSummaryReader{
				err: fmt.Errorf("%w: level scope", tracestore.ErrFilterUnsupported),
			}
			refusingReader.On("SearchCapabilities", mock.Anything).
				Return(tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}, nil)
			depsMock := initializeTestService().depsReader
			qs := NewQueryService(refusingReader, depsMock, QueryServiceOptions{})

			_, err := flattenPageChunks(qs.FindTraceSummaries(context.Background(), query))
			require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
			refusingReader.AssertNotCalled(t, "FindTraceIDs")
		})
	}
}

// TestFindTraceSummaries_ErrUnsupported verifies that when FindTraceSummaries yields
// errors.ErrUnsupported as the first error, QueryService returns the summaries of the
// matching traces rather than the error. The search keeps the depth of the query, and each
// trace is loaded within the time range that the search returned for it.
func TestFindTraceSummaries_ErrUnsupported(t *testing.T) {
	unsupportedReader := &mockSummaryReader{
		err: fmt.Errorf("remote storage does not support FindTraceSummaries: %w", errors.ErrUnsupported),
	}
	declaresSearchWithoutServiceName(&unsupportedReader.Reader, true)
	trace := makeTestTrace()
	start := time.Unix(100, 0)
	end := time.Unix(200, 0)
	var searchedQuery tracestore.TraceQueryParams
	unsupportedReader.On("FindTraceIDs", mock.Anything, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Run(func(args mock.Arguments) {
			searchedQuery = args.Get(1).(tracestore.TraceQueryParams)
		}).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
				Results: []tracestore.FoundTraceID{{TraceID: testTraceID, Start: start, End: end}},
			}, nil)
		})).Once()
	unsupportedReader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{{TraceID: testTraceID, Start: start, End: end}}).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{trace}, nil)
		})).Once()

	depsMock := initializeTestService().depsReader
	qs := NewQueryService(unsupportedReader, depsMock, QueryServiceOptions{})

	chunks, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), filterQuery(nil)))
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.Empty(t, chunks[0].NextPageToken)
	require.Len(t, chunks[0].Results, 1, "expected one summary from fallback aggregation")
	// Verify the fallback produced a real summary from the trace data.
	assert.Equal(t, trace.SpanCount(), chunks[0].Results[0].SpanCount)
	assert.Equal(t, DefaultSearchDepth, searchedQuery.SearchDepth)
	assert.Nil(t, searchedQuery.Pagination)
	unsupportedReader.AssertExpectations(t)
}

// paginatedUnsupportedReader is a reader that paginates but cannot compute summaries, which is
// the shape of the in-memory backend. FindTraceIDs serves one page ending in nextPageToken.
func paginatedUnsupportedReader(t *testing.T, ids []tracestore.FoundTraceID, nextPageToken string) *mockSummaryReader {
	t.Helper()
	reader := &mockSummaryReader{err: fmt.Errorf("not supported: %w", errors.ErrUnsupported)}
	reader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}, nil)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
				Results:       ids,
				NextPageToken: tracestore.PageToken(nextPageToken),
			}, nil)
		}))
	return reader
}

func paginatedQuery(pageSize uint32) TraceQueryParams {
	query := filterQuery(nil)
	query.Pagination = &Pagination{PageSize: pageSize}
	return query
}

// TestFindTraceSummaries_ErrUnsupported_Paginated pins that a paginated query against a reader
// that paginates but cannot compute summaries still gets a page token: the fallback
// passes on the token that the reader returned with the page of trace IDs.
func TestFindTraceSummaries_ErrUnsupported_Paginated(t *testing.T) {
	enablePagination(t)
	trace := makeTestTrace()
	traceID := trace.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID()
	start := time.Unix(100, 0)
	end := time.Unix(200, 0)
	reader := paginatedUnsupportedReader(t,
		[]tracestore.FoundTraceID{{TraceID: traceID, Start: start, End: end}}, "next-page")
	reader.On("GetTraces", mock.Anything, []tracestore.GetTraceParams{{TraceID: traceID, Start: start, End: end}}).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{trace}, nil)
		})).Once()

	qs := NewQueryService(reader, initializeTestService().depsReader, QueryServiceOptions{})

	chunks, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), paginatedQuery(1)))
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.Equal(t, "next-page", chunks[0].NextPageToken)
	require.Len(t, chunks[0].Results, 1)
	assert.Equal(t, trace.SpanCount(), chunks[0].Results[0].SpanCount)
	reader.AssertExpectations(t)
}

// TestFindTraceSummaries_ErrUnsupported_PaginatedEmptyPage pins that an empty page of trace IDs
// yields an empty page of summaries without calling GetTraces, so the caller still sees the
// page token that ends the search.
func TestFindTraceSummaries_ErrUnsupported_PaginatedEmptyPage(t *testing.T) {
	enablePagination(t)
	reader := paginatedUnsupportedReader(t, nil, "")

	qs := NewQueryService(reader, initializeTestService().depsReader, QueryServiceOptions{})

	chunks, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), paginatedQuery(1)))
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.Empty(t, chunks[0].Results)
	assert.Empty(t, chunks[0].NextPageToken)
	reader.AssertNotCalled(t, "GetTraces", mock.Anything, mock.Anything)
}

// TestFindTraceSummaries_ErrUnsupported_PaginatedRelaysEveryChunk pins that the fallback keeps
// the reader's chunking: when FindTraceIDs delivers a page in two chunks with the token only on
// the last, the caller sees two summary chunks with the token only on the last.
func TestFindTraceSummaries_ErrUnsupported_PaginatedRelaysEveryChunk(t *testing.T) {
	enablePagination(t)
	trace := makeTestTrace()
	traceID := trace.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID()
	reader := &mockSummaryReader{err: fmt.Errorf("not supported: %w", errors.ErrUnsupported)}
	reader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}, nil)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			if !yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{{TraceID: traceID}}}, nil) {
				return
			}
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
				Results:       []tracestore.FoundTraceID{{TraceID: traceID}},
				NextPageToken: "next-page",
			}, nil)
		}))
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{trace}, nil)
		})).Twice()

	qs := NewQueryService(reader, initializeTestService().depsReader, QueryServiceOptions{})

	chunks, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), paginatedQuery(2)))
	require.NoError(t, err)
	require.Len(t, chunks, 2)
	assert.Len(t, chunks[0].Results, 1)
	assert.Empty(t, chunks[0].NextPageToken)
	assert.Len(t, chunks[1].Results, 1)
	assert.Equal(t, "next-page", chunks[1].NextPageToken)
	reader.AssertExpectations(t)
}

// TestFindTraceSummaries_ErrUnsupported_PaginatedStreamsEachTrace pins that a page of several
// traces comes back one summary per chunk, with the page token on the last chunk only.
func TestFindTraceSummaries_ErrUnsupported_PaginatedStreamsEachTrace(t *testing.T) {
	enablePagination(t)
	first := makeTestTrace()
	second := makeTestTrace()
	otherID := pcommon.TraceID([16]byte{9})
	for _, span := range second.ResourceSpans().At(0).ScopeSpans().At(0).Spans().All() {
		span.SetTraceID(otherID)
	}
	reader := paginatedUnsupportedReader(t, []tracestore.FoundTraceID{{TraceID: testTraceID}, {TraceID: otherID}}, "next-page")
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{first, second}, nil)
		}))
	qs := NewQueryService(reader, initializeTestService().depsReader, QueryServiceOptions{})

	chunks, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), paginatedQuery(2)))
	require.NoError(t, err)
	require.Len(t, chunks, 2)
	assert.Len(t, chunks[0].Results, 1)
	assert.Empty(t, chunks[0].NextPageToken)
	assert.Len(t, chunks[1].Results, 1)
	assert.Equal(t, "next-page", chunks[1].NextPageToken)

	var count int
	for _, err := range qs.FindTraceSummaries(context.Background(), paginatedQuery(2)) {
		require.NoError(t, err)
		count++
		break
	}
	assert.Equal(t, 1, count, "stopping after the first chunk stops the page")
}

// TestFindTraceSummaries_ErrUnsupported_PaginatedAppliesResultHook pins that the traces the
// fallback loads for a paginated query pass through the result interceptors.
func TestFindTraceSummaries_ErrUnsupported_PaginatedAppliesResultHook(t *testing.T) {
	enablePagination(t)
	reader := paginatedUnsupportedReader(t, []tracestore.FoundTraceID{{TraceID: pcommon.TraceID([16]byte{1})}}, "")
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		}))
	qs := interceptedService(reader, fakeInterceptor{
		onResult: func([]ptrace.Traces) ([]ptrace.Traces, error) { return nil, assert.AnError },
	})

	_, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), paginatedQuery(1)))
	require.ErrorIs(t, err, assert.AnError)
}

// resultCountKey is the context key under which countingInterceptor carries the number of
// batches it has seen, so a test can tell whether one context threaded through a whole stream.
type resultCountKey struct{}

type countingInterceptor struct {
	fakeInterceptor
	batches *int
}

func (c countingInterceptor) OnTraceResult(ctx context.Context, traces []ptrace.Traces) (context.Context, []ptrace.Traces, error) {
	seen, _ := ctx.Value(resultCountKey{}).(int)
	seen++
	*c.batches = seen
	return context.WithValue(ctx, resultCountKey{}, seen), traces, nil
}

// TestFindTraceSummaries_ErrUnsupported_PaginatedThreadsInterceptorContext pins that the
// paginated fallback runs one interceptor chain over the whole stream: the context OnTraceResult
// returns for the traces of one chunk of IDs is the context it receives for the next chunk's.
func TestFindTraceSummaries_ErrUnsupported_PaginatedThreadsInterceptorContext(t *testing.T) {
	enablePagination(t)
	traceID := pcommon.TraceID([16]byte{1})
	reader := &mockSummaryReader{err: fmt.Errorf("not supported: %w", errors.ErrUnsupported)}
	reader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}, nil)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			for range 2 {
				if !yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{{TraceID: traceID}}}, nil) {
					return
				}
			}
		}))
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{makeTestTrace()}, nil)
		}))
	batches := 0
	qs := interceptedService(reader, countingInterceptor{batches: &batches})

	chunks, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), paginatedQuery(1)))
	require.NoError(t, err)
	require.Len(t, chunks, 2)
	assert.Equal(t, 2, batches, "the second chunk's context carried the count from the first")
}

func TestFindTraceSummaries_ErrUnsupported_PaginatedErrors(t *testing.T) {
	traceID := pcommon.TraceID([16]byte{1})
	t.Run("FindTraceIDs fails", func(t *testing.T) {
		enablePagination(t)
		reader := &mockSummaryReader{err: fmt.Errorf("not supported: %w", errors.ErrUnsupported)}
		reader.On("SearchCapabilities", mock.Anything).
			Return(tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}, nil)
		reader.On("FindTraceIDs", mock.Anything, mock.Anything).
			Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
				yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, assert.AnError)
			}))
		qs := NewQueryService(reader, initializeTestService().depsReader, QueryServiceOptions{})

		_, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), paginatedQuery(1)))
		require.ErrorIs(t, err, assert.AnError)
	})
	t.Run("GetTraces fails", func(t *testing.T) {
		enablePagination(t)
		reader := paginatedUnsupportedReader(t, []tracestore.FoundTraceID{{TraceID: traceID}}, "")
		reader.On("GetTraces", mock.Anything, mock.Anything).
			Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
				yield(nil, assert.AnError)
			}))
		qs := NewQueryService(reader, initializeTestService().depsReader, QueryServiceOptions{})

		_, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), paginatedQuery(1)))
		require.ErrorIs(t, err, assert.AnError)
	})
	t.Run("yield stops iteration", func(t *testing.T) {
		enablePagination(t)
		reader := paginatedUnsupportedReader(t, nil, "next-page")
		qs := NewQueryService(reader, initializeTestService().depsReader, QueryServiceOptions{})

		var count int
		for _, err := range qs.FindTraceSummaries(context.Background(), paginatedQuery(1)) {
			require.NoError(t, err)
			count++
			break
		}
		assert.Equal(t, 1, count)
	})
}

func TestFindTraceSummaries_NativePath_YieldStopsIteration(t *testing.T) {
	want := []tracestore.TraceSummary{{RootServiceName: "native"}}
	nativeReader := &mockSummaryReader{summaries: want}
	declaresSearchWithoutServiceName(&nativeReader.Reader, true)

	depsMock := initializeTestService().depsReader
	qs := NewQueryService(nativeReader, depsMock, QueryServiceOptions{})

	var count int
	for _, err := range qs.FindTraceSummaries(context.Background(), filterQuery(nil)) {
		require.NoError(t, err)
		count++
		break
	}
	assert.Equal(t, 1, count)
}

func TestFindTraceSummaries_ErrUnsupported_YieldStopsIteration(t *testing.T) {
	unsupportedReader := &mockSummaryReader{
		err: fmt.Errorf("not supported: %w", errors.ErrUnsupported),
	}
	declaresSearchWithoutServiceName(&unsupportedReader.Reader, true)
	trace := makeTestTrace()
	unsupportedReader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
			for range 2 {
				if !yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{{TraceID: testTraceID}}}, nil) {
					return
				}
			}
		})).Once()
	unsupportedReader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{trace}, nil)
		})).Once()

	depsMock := initializeTestService().depsReader
	qs := NewQueryService(unsupportedReader, depsMock, QueryServiceOptions{})

	var count int
	for _, err := range qs.FindTraceSummaries(context.Background(), filterQuery(nil)) {
		require.NoError(t, err)
		count++
		break
	}
	assert.Equal(t, 1, count)
	unsupportedReader.AssertNumberOfCalls(t, "GetTraces", 1)
}

func TestFindSpansOrdering(t *testing.T) {
	for _, supported := range []bool{false, true} {
		t.Run(strconv.FormatBool(supported), func(t *testing.T) {
			tqs := initializeBareTestQueryService()
			tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{SpanSearch: true, SpanSorting: supported}, nil)
			query := SpanQueryParams{
				StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd,
				OrderBy: []tracestore.SpanSortOrder{tracestore.OrderBySpanField("duration", "")},
			}
			if supported {
				expected := tracestore.SpanQueryParams{
					StartTimeMin: testWindowStart, StartTimeMax: testWindowEnd,
					OrderBy:    []tracestore.SpanSortOrder{tracestore.OrderBySpanField("duration", tracestore.SortAscending)},
					Pagination: tracestore.Pagination{PageSize: DefaultPageSize},
				}
				tqs.traceReader.On("FindSpans", mock.Anything, expected).Return(iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(func(tracestore.PageChunk[ptrace.Traces], error) bool) {})).Once()
			}
			_, err := jiter.CollectWithErrors(tqs.queryService.FindSpans(t.Context(), query))
			if supported {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tracestore.ErrSpanOrderUnsupported)
				require.ErrorIs(t, err, errors.ErrUnsupported)
			}
			assert.Empty(t, query.OrderBy[0].Direction)
			tqs.traceReader.AssertExpectations(t)
		})
	}
	tqs := initializeBareTestQueryService()
	_, err := jiter.CollectWithErrors(tqs.queryService.FindSpans(t.Context(), SpanQueryParams{OrderBy: []tracestore.SpanSortOrder{{}}}))
	require.ErrorIs(t, err, tracestore.ErrSpanOrderInvalid)
	tqs.traceReader.AssertNotCalled(t, "FindSpans", mock.Anything, mock.Anything)
}

func TestSearchCapabilitiesForwardsTheReaderDeclaration(t *testing.T) {
	tqs := initializeBareTestQueryService()
	want := tracestore.SearchCapabilities{WithoutServiceName: true, SpanSearch: true}
	tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(want, nil).Once()

	got, err := tqs.queryService.SearchCapabilities(context.Background())
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestSearchCapabilitiesForwardsTheReaderError(t *testing.T) {
	tqs := initializeBareTestQueryService()
	readerErr := fmt.Errorf("cannot ask: %w", errors.ErrUnsupported)
	tqs.traceReader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{}, readerErr).Once()

	_, err := tqs.queryService.SearchCapabilities(context.Background())
	require.ErrorIs(t, err, readerErr)
}

func TestSearchCapabilities_PaginatedFollowsTheGate(t *testing.T) {
	tests := []struct {
		name        string
		gateEnabled bool
		paginated   bool
	}{
		{name: "gate disabled", gateEnabled: false, paginated: false},
		{name: "gate enabled", gateEnabled: true, paginated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setPagination(t, tt.gateEnabled)
			tqs := initializeBareTestQueryService()
			tqs.traceReader.On("SearchCapabilities", mock.Anything).
				Return(tracestore.SearchCapabilities{SpanSearch: true, Paginated: true}, nil)

			got, err := tqs.queryService.SearchCapabilities(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tracestore.SearchCapabilities{SpanSearch: true, Paginated: tt.paginated}, got)
		})
	}
}

// itemsWithCancelBetween is the answer of a reader that ignores the cancellation of the request:
// it yields first, cancel is called, and it yields second all the same.
func itemsWithCancelBetween[T any](cancel context.CancelFunc, first, second T) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		if !yield(first, nil) {
			return
		}
		cancel()
		yield(second, nil)
	}
}

// itemsThenCancel is the answer of a reader that stops when the request is canceled and
// reports no error: it yields items, cancel is called, and the sequence ends.
func itemsThenCancel[T any](cancel context.CancelFunc, items ...T) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
		cancel()
	}
}

// resultCountingInterceptor is an interceptor that counts the batches given to its OnTraceResult hook.
func resultCountingInterceptor(calls *int) fakeInterceptor {
	return fakeInterceptor{
		onResult: func(traces []ptrace.Traces) ([]ptrace.Traces, error) {
			*calls++
			return traces, nil
		},
	}
}

func TestGetTraces_StopsReaderWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	firstBatch, secondBatch := tracesWith("k", "1"), tracesWith("k", "2")
	reader := new(tracestoremocks.Reader)
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(cancel, firstBatch, secondBatch)).Once()
	resultHookCalls := 0
	qs := interceptedService(reader, resultCountingInterceptor(&resultHookCalls))

	batches, err := collectTraces(qs.GetTraces(ctx, GetTraceParams{
		TraceIDs:  []tracestore.GetTraceParams{{TraceID: testTraceID}},
		RawTraces: true,
	}))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, [][]tracestore.TraceChunk{wrapInTraceChunks(firstBatch)}, batches)
	assert.Equal(t, 1, resultHookCalls)
}

func TestGetTraces_StopsArchiveReaderWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	firstBatch, secondBatch := tracesWith("k", "1"), tracesWith("k", "2")
	reader := new(tracestoremocks.Reader)
	reader.On("GetTraces", mock.Anything, mock.Anything).Return(traceBatches()).Once()
	archiveReader := new(tracestoremocks.Reader)
	archiveReader.On("GetTraces", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(cancel, firstBatch, secondBatch)).Once()
	resultHookCalls := 0
	qs := NewQueryService(reader, nil, QueryServiceOptions{
		ArchiveTraceReader: archiveReader,
		Interceptors:       []queryinterceptor.Interceptor{resultCountingInterceptor(&resultHookCalls)},
	})

	batches, err := collectTraces(qs.GetTraces(ctx, GetTraceParams{
		TraceIDs:  []tracestore.GetTraceParams{{TraceID: testTraceID}},
		RawTraces: true,
	}))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, [][]tracestore.TraceChunk{wrapInTraceChunks(firstBatch)}, batches)
	assert.Equal(t, 1, resultHookCalls)
}

// TestGetTraces_DoesNotStartArchiveReaderWhenContextIsDone covers a primary reader that
// stops without an error when the request is canceled, and a consumer that keeps ranging
// after an error.
func TestGetTraces_DoesNotStartArchiveReaderWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	reader := new(tracestoremocks.Reader)
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(itemsThenCancel[[]ptrace.Traces](cancel)).Once()
	archiveStarted := false
	archiveReader := new(tracestoremocks.Reader)
	archiveReader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			archiveStarted = true
			yield(tracesWith("k", "1"), nil)
		})).Maybe()
	qs := NewQueryService(reader, nil, QueryServiceOptions{ArchiveTraceReader: archiveReader})

	var errs []error
	batches := 0
	for _, err := range qs.GetTraces(ctx, GetTraceParams{
		TraceIDs:  []tracestore.GetTraceParams{{TraceID: testTraceID}},
		RawTraces: true,
	}) {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		batches++
	}
	assert.Equal(t, []error{context.Canceled}, errs)
	assert.Zero(t, batches)
	assert.False(t, archiveStarted)
}

// TestGetTraces_EndsAfterContextErrorWithoutPartialTrace covers an aggregated primary read
// that is canceled mid-trace while the consumer keeps ranging. The buffered partial trace
// must not be yielded after the context error, and the archive must not be read.
func TestGetTraces_EndsAfterContextErrorWithoutPartialTrace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	reader := new(tracestoremocks.Reader)
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(cancel, tracesWith("k", "1"), tracesWith("k", "2"))).Once()
	archiveStarted := false
	archiveReader := new(tracestoremocks.Reader)
	archiveReader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			archiveStarted = true
			yield(tracesWith("k", "3"), nil)
		})).Maybe()
	qs := NewQueryService(reader, nil, QueryServiceOptions{ArchiveTraceReader: archiveReader})

	var errs []error
	batches := 0
	for _, err := range qs.GetTraces(ctx, GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{{TraceID: testTraceID}},
	}) {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		batches++
	}
	assert.Equal(t, []error{context.Canceled}, errs)
	assert.Zero(t, batches)
	assert.False(t, archiveStarted)
}

// TestGetTraces_EndsAfterContextErrorInArchiveWithoutPartialTrace is the archive branch of
// TestGetTraces_EndsAfterContextErrorWithoutPartialTrace.
func TestGetTraces_EndsAfterContextErrorInArchiveWithoutPartialTrace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	reader := new(tracestoremocks.Reader)
	reader.On("GetTraces", mock.Anything, mock.Anything).Return(traceBatches()).Once()
	archiveReader := new(tracestoremocks.Reader)
	archiveReader.On("GetTraces", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(cancel, tracesWith("k", "1"), tracesWith("k", "2"))).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{ArchiveTraceReader: archiveReader})

	var errs []error
	batches := 0
	for _, err := range qs.GetTraces(ctx, GetTraceParams{
		TraceIDs: []tracestore.GetTraceParams{{TraceID: testTraceID}},
	}) {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		batches++
	}
	assert.Equal(t, []error{context.Canceled}, errs)
	assert.Zero(t, batches)
}

// TestGetTraces_SkipsArchiveAfterPrimaryContextError covers a raw primary read that fails
// with a context error while the consumer keeps ranging. The archive must not run, so the
// stream must not end with a second context error.
func TestGetTraces_SkipsArchiveAfterPrimaryContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	firstBatch := tracesWith("k", "1")
	reader := new(tracestoremocks.Reader)
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(cancel, firstBatch, tracesWith("k", "2"))).Once()
	archiveStarted := false
	archiveReader := new(tracestoremocks.Reader)
	archiveReader.On("GetTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			archiveStarted = true
			yield(tracesWith("k", "3"), nil)
		})).Maybe()
	qs := NewQueryService(reader, nil, QueryServiceOptions{ArchiveTraceReader: archiveReader})

	var errs []error
	var batches [][]tracestore.TraceChunk
	for batch, err := range qs.GetTraces(ctx, GetTraceParams{
		TraceIDs:  []tracestore.GetTraceParams{{TraceID: testTraceID}},
		RawTraces: true,
	}) {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		batches = append(batches, batch)
	}
	assert.Equal(t, []error{context.Canceled}, errs)
	assert.Equal(t, [][]tracestore.TraceChunk{wrapInTraceChunks(firstBatch)}, batches)
	assert.False(t, archiveStarted)
}

func TestFindSpans_StopsWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	firstChunk := tracestore.PageChunk[ptrace.Traces]{Results: tracesWith("k", "1")[0]}
	secondChunk := tracestore.PageChunk[ptrace.Traces]{Results: tracesWith("k", "2")[0]}
	reader := new(tracestoremocks.Reader)
	reader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{SpanSearch: true}, nil)
	reader.On("FindSpans", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(cancel, firstChunk, secondChunk)).Once()
	resultHookCalls := 0
	qs := interceptedService(reader, fakeInterceptor{
		onSpanResult: func(spans ptrace.Traces) (ptrace.Traces, error) {
			resultHookCalls++
			return spans, nil
		},
	})

	chunks, err := collectSpans(qs.FindSpans(ctx, searchSpansQuery(SpanQueryParams{})))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []tracestore.PageChunk[ptrace.Traces]{firstChunk}, chunks)
	assert.Equal(t, 1, resultHookCalls)
}

func TestFindTraceIDs_StopsWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	firstChunk := []tracestore.FoundTraceID{{TraceID: pcommon.TraceID([16]byte{0xa})}}
	secondChunk := []tracestore.FoundTraceID{{TraceID: pcommon.TraceID([16]byte{0xb})}}
	reader := new(tracestoremocks.Reader)
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(
			cancel,
			tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: firstChunk},
			tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: secondChunk},
		)).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	var chunks []PageChunk[[]tracestore.FoundTraceID]
	var err error
	for chunk, chunkErr := range qs.FindTraceIDs(ctx, searchQuery(TraceQueryParams{ServiceName: "svc"})) {
		if chunkErr != nil {
			err = chunkErr
			break
		}
		chunks = append(chunks, chunk)
	}
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []PageChunk[[]tracestore.FoundTraceID]{{Results: firstChunk}}, chunks)
}

func TestFindTraceSummaries_NativePath_StopsWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	firstChunk := []tracestore.TraceSummary{{RootServiceName: "first"}}
	secondChunk := []tracestore.TraceSummary{{RootServiceName: "second"}}
	reader := declaresSearchWithoutServiceName(new(tracestoremocks.Reader), true)
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(
			cancel,
			tracestore.PageChunk[[]tracestore.TraceSummary]{Results: firstChunk},
			tracestore.PageChunk[[]tracestore.TraceSummary]{Results: secondChunk},
		)).Once()
	qs := NewQueryService(reader, nil, QueryServiceOptions{})

	summaries, err := flattenPageChunks(qs.FindTraceSummaries(ctx, filterQuery(nil)))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, firstChunk, summaries)
}

func TestFindTraceSummaries_ErrUnsupported_StopsWhenContextIsDone(t *testing.T) {
	var (
		traceA = pcommon.TraceID([16]byte{0xa})
		traceB = pcommon.TraceID([16]byte{0xb})
		idsOfA = tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{{TraceID: traceA}}}
		idsOfB = tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{{TraceID: traceB}}}
	)
	tests := []struct {
		name string
		// mockReader sets what the reader returns; one of the returned sequences calls cancel.
		mockReader    func(reader *mockSummaryReader, cancel context.CancelFunc)
		wantSummaries int
	}{
		{
			name: "during the search for trace IDs",
			mockReader: func(reader *mockSummaryReader, cancel context.CancelFunc) {
				reader.On("FindTraceIDs", mock.Anything, mock.Anything).
					Return(itemsWithCancelBetween(cancel, idsOfA, idsOfB)).Once()
				reader.On("GetTraces", mock.Anything, mock.Anything).
					Return(traceBatches([]ptrace.Traces{traceWithSpans(traceA, 1)})).Once()
			},
			wantSummaries: 1,
		},
		{
			// The summary of the first trace is not computed, because a trace is emitted only
			// when the next trace or the end of the sequence arrives, and the error arrives first.
			name: "while the traces are loaded",
			mockReader: func(reader *mockSummaryReader, cancel context.CancelFunc) {
				reader.On("FindTraceIDs", mock.Anything, mock.Anything).
					Return(foundTraceIDs([]tracestore.FoundTraceID{{TraceID: traceA}, {TraceID: traceB}})).Once()
				reader.On("GetTraces", mock.Anything, mock.Anything).
					Return(itemsWithCancelBetween(
						cancel,
						[]ptrace.Traces{traceWithSpans(traceA, 1)},
						[]ptrace.Traces{traceWithSpans(traceB, 1)},
					)).Once()
			},
			wantSummaries: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			reader := &mockSummaryReader{err: fmt.Errorf("not supported: %w", errors.ErrUnsupported)}
			declaresSearchWithoutServiceName(&reader.Reader, true)
			tt.mockReader(reader, cancel)
			resultHookCalls := 0
			qs := interceptedService(reader, resultCountingInterceptor(&resultHookCalls))

			summaries, err := flattenPageChunks(qs.FindTraceSummaries(ctx, filterQuery(nil)))
			require.ErrorIs(t, err, context.Canceled)
			assert.Len(t, summaries, tt.wantSummaries)
			assert.Equal(t, 1, resultHookCalls)
			reader.AssertExpectations(t)
		})
	}
}

func TestArchiveTrace_StopsWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	firstTrace, secondTrace := makeTestTrace(), makeTestTrace()
	tqs := initializeTestService(withArchiveTraceWriter())
	tqs.traceReader.On("GetTraces", mock.Anything, mock.Anything).
		Return(itemsWithCancelBetween(cancel, []ptrace.Traces{firstTrace}, []ptrace.Traces{secondTrace})).Once()
	tqs.archiveTraceWriter.On("WriteTraces", mock.Anything, mock.Anything).Return(nil)

	err := tqs.queryService.ArchiveTrace(ctx, tracestore.GetTraceParams{TraceID: testTraceID})
	require.ErrorIs(t, err, context.Canceled)
	tqs.archiveTraceWriter.AssertNumberOfCalls(t, "WriteTraces", 1)
}

func TestStopWhenDone(t *testing.T) {
	// items yields 1, an error and 2, and counts the pairs that the consumer took.
	items := func(taken *int) iter.Seq2[int, error] {
		return func(yield func(int, error) bool) {
			for _, item := range []struct {
				value int
				err   error
			}{{value: 1}, {err: assert.AnError}, {value: 2}} {
				*taken++
				if !yield(item.value, item.err) {
					return
				}
			}
		}
	}

	t.Run("a live context passes values and errors through", func(t *testing.T) {
		var (
			taken  int
			values []int
			errs   []error
		)
		for value, err := range stopWhenDone(t.Context(), items(&taken)) {
			values = append(values, value)
			errs = append(errs, err)
		}
		assert.Equal(t, []int{1, 0, 2}, values)
		assert.Equal(t, []error{nil, assert.AnError, nil}, errs)
	})

	t.Run("a done context ends the sequence with its error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var (
			taken  int
			values []int
			errs   []error
		)
		for value, err := range stopWhenDone(ctx, items(&taken)) {
			values = append(values, value)
			errs = append(errs, err)
			cancel()
		}
		assert.Equal(t, []int{1, 0}, values)
		assert.Equal(t, []error{nil, context.Canceled}, errs)
		assert.Equal(t, 1, taken, "the sequence is not asked for more after the context is done")
	})

	t.Run("a sequence that ends by itself is not given the context's error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var (
			values []int
			errs   []error
		)
		for value, err := range stopWhenDone(ctx, itemsThenCancel(cancel, 1)) {
			values = append(values, value)
			errs = append(errs, err)
		}
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		assert.Equal(t, []int{1}, values)
		assert.Equal(t, []error{nil}, errs)
	})

	t.Run("a context that is done before the call does not start the sequence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var (
			taken int
			errs  []error
		)
		for _, err := range stopWhenDone(ctx, items(&taken)) {
			errs = append(errs, err)
		}
		assert.Equal(t, []error{context.Canceled}, errs)
		assert.Zero(t, taken)
	})

	t.Run("a consumer that stops early stops the sequence", func(t *testing.T) {
		taken := 0
		for range stopWhenDone(t.Context(), items(&taken)) {
			break
		}
		assert.Equal(t, 1, taken)
	})
}

// TestSearch_ContextDoneWhileReadingCapabilities covers a storage that does not report its
// capabilities before the request ends. The error must say that and not that the storage lacks
// a capability.
func TestSearch_ContextDoneWhileReadingCapabilities(t *testing.T) {
	serveFindTraces(t)
	withoutServiceName := filterQuery(nil)
	withFilter := filterQuery(p.Or(
		tag(expression.OpEq, "a", "1"),
		tag(expression.OpEq, "b", "2"),
	))
	searches := []struct {
		name string
		run  func(ctx context.Context, qs *QueryService) error
	}{
		{
			name: "FindSpans",
			run: func(ctx context.Context, qs *QueryService) error {
				var searchErr error
				for _, err := range qs.FindSpans(ctx, SpanQueryParams{
					StartTimeMin: time.Unix(0, 0),
					StartTimeMax: time.Unix(1, 0),
				}) {
					searchErr = err
				}
				return searchErr
			},
		},
		{
			name: "FindTraceSummaries without a service name",
			run: func(ctx context.Context, qs *QueryService) error {
				_, err := flattenPageChunks(qs.FindTraceSummaries(ctx, withoutServiceName))
				return err
			},
		},
		{
			name: "FindTraceSummaries with a filter",
			run: func(ctx context.Context, qs *QueryService) error {
				_, err := flattenPageChunks(qs.FindTraceSummaries(ctx, withFilter))
				return err
			},
		},
		{
			name: "FindTraces without a service name",
			run: func(ctx context.Context, qs *QueryService) error {
				_, err := jiter.FlattenWithErrors(FindTraces(ctx, qs, withoutServiceName))
				return err
			},
		},
		{
			name: "FindTraces with a filter",
			run: func(ctx context.Context, qs *QueryService) error {
				_, err := jiter.FlattenWithErrors(FindTraces(ctx, qs, withFilter))
				return err
			},
		},
	}
	for _, search := range searches {
		t.Run(search.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
			defer cancel()
			reader := new(tracestoremocks.Reader)
			reader.On("SearchCapabilities", mock.Anything).
				Run(func(mock.Arguments) { <-ctx.Done() }).
				Return(tracestore.SearchCapabilities{}, errors.New("storage client: no answer"))
			qs := NewQueryService(reader, nil, QueryServiceOptions{})

			err := search.run(ctx, qs)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, errors.ErrUnsupported)
		})
	}
}
