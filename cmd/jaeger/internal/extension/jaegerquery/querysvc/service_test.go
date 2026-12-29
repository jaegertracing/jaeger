// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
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
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/adjuster"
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
			gotTraces, err := jiter.FlattenWithErrors(getTracesIter)
			require.NoError(t, err)

			require.Len(t, gotTraces, 1)
			gotAttributes := gotTraces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes()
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
	gotTraces, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	require.Len(t, gotTraces, 1, "expected one aggregated trace")

	// Verify the trace was properly aggregated
	require.Equal(t, 2, gotTraces[0].ResourceSpans().Len(), "expected 2 resource spans after aggregation")

	gotSpan1 := gotTraces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, testTraceID, gotSpan1.TraceID())
	require.EqualValues(t, [8]byte{1}, gotSpan1.SpanID())
	require.Equal(t, "span1", gotSpan1.Name())

	gotSpan2 := gotTraces[0].ResourceSpans().At(1).ScopeSpans().At(0).Spans().At(0)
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
	gotTraces, err := jiter.FlattenWithErrors(getTracesIter)
	require.NoError(t, err)
	require.Len(t, gotTraces, 2, "expected two separate trace chunks with RawTraces=true")

	// Verify chunks are NOT aggregated when RawTraces is true
	gotSpan1 := gotTraces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, testTraceID, gotSpan1.TraceID())
	require.EqualValues(t, [8]byte{1}, gotSpan1.SpanID())
	require.Equal(t, "span1", gotSpan1.Name())

	gotSpan2 := gotTraces[1].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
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

func TestFindTraces_Success(t *testing.T) {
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
		name           string
		maxTraceSize   int
		createTraces   func() []ptrace.Traces
		expectedSpans  int
		expectWarning  bool
		warningPattern string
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
			expectedSpans:  3,
			expectWarning:  true,
			warningPattern: "trace has more than 3 spans",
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
			gotTraces, err := jiter.FlattenWithErrors(getTracesIter)
			require.NoError(t, err)
			require.Len(t, gotTraces, 1)

			// count total spans
			actualSpans := gotTraces[0].SpanCount()
			require.Equal(t, tt.expectedSpans, actualSpans)

			// check warning
			firstSpan := gotTraces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
			warningsAttr, hasWarning := firstSpan.Attributes().Get("@jaeger@warnings")

			if tt.expectWarning {
				require.True(t, hasWarning, "expected warning but none found")
				require.Equal(t, pcommon.ValueTypeSlice, warningsAttr.Type())
				warnings := warningsAttr.Slice()
				require.Positive(t, warnings.Len())
				require.Contains(t, warnings.At(warnings.Len()-1).Str(), tt.warningPattern)
			} else {
				require.False(t, hasWarning, "unexpected warning found")
			}
		})
	}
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
			name:                 "raw traces drain the reader",
			maxTraceSize:         maxTraceSize,
			traceIDs:             []tracestore.GetTraceParams{{TraceID: testTraceID}},
			rawTraces:            true,
			expectedPulledChunks: chunkCount,
			expectedSpans:        chunkCount,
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

			gotTraces, err := jiter.FlattenWithErrors(queryService.GetTraces(context.Background(), GetTraceParams{
				TraceIDs:  tt.traceIDs,
				RawTraces: tt.rawTraces,
			}))
			require.NoError(t, err)

			spanCount := 0
			interceptedSpanCount := 0
			for _, trace := range gotTraces {
				spanCount += trace.SpanCount()
				for _, span := range jptrace.SpanIter(trace) {
					if _, isIntercepted := span.Attributes().Get(interceptedAttribute); isIntercepted {
						interceptedSpanCount++
					}
				}
			}
			assert.Equal(t, tt.expectedSpans, spanCount)
			assert.Equal(t, tt.expectedInterceptedSpans, interceptedSpanCount)
			assert.Equal(t, tt.expectedPulledChunks, *pulledChunks)
			firstSpan := gotTraces[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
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
	gotTraces, err := jiter.FlattenWithErrors(queryService.GetTraces(context.Background(), GetTraceParams{
		TraceIDs: traceIDs,
	}))
	require.NoError(t, err)
	require.Len(t, gotTraces, 2)
	assert.Equal(t, maxTraceSize, gotTraces[1].SpanCount())
	assert.Equal(t, maxTraceSize+1, *pulledArchiveChunks)
}

func TestGetAggregatedTraces_ReportsTruncation(t *testing.T) {
	const maxTraceSize = 3
	otherTraceID := pcommon.TraceID([16]byte{2})
	tests := []struct {
		name              string
		maxTraceSize      int
		chunkCount        int
		traceIDs          []tracestore.GetTraceParams
		expectedSpans     int
		expectedTruncated bool
	}{
		{
			name:              "single trace over the limit",
			maxTraceSize:      maxTraceSize,
			chunkCount:        10,
			traceIDs:          []tracestore.GetTraceParams{{TraceID: testTraceID}},
			expectedSpans:     maxTraceSize,
			expectedTruncated: true,
		},
		{
			name:          "single trace at the limit",
			maxTraceSize:  maxTraceSize,
			chunkCount:    maxTraceSize,
			traceIDs:      []tracestore.GetTraceParams{{TraceID: testTraceID}},
			expectedSpans: maxTraceSize,
		},
		{
			name:              "several trace IDs",
			maxTraceSize:      maxTraceSize,
			chunkCount:        10,
			traceIDs:          []tracestore.GetTraceParams{{TraceID: testTraceID}, {TraceID: otherTraceID}},
			expectedSpans:     maxTraceSize,
			expectedTruncated: true,
		},
		{
			name:          "no limit",
			maxTraceSize:  0,
			chunkCount:    10,
			traceIDs:      []tracestore.GetTraceParams{{TraceID: testTraceID}},
			expectedSpans: 10,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks, _ := chunksOfTrace(testTraceID, tt.chunkCount)
			traceReader := &tracestoremocks.Reader{}
			traceReader.On("GetTraces", mock.Anything, tt.traceIDs).
				Return(chunks).Once()
			queryService := NewQueryService(traceReader, &depstoremocks.Reader{}, QueryServiceOptions{
				MaxSpansPerTrace: tt.maxTraceSize,
			})

			var results []TraceResult
			for result, err := range queryService.GetAggregatedTraces(context.Background(), tt.traceIDs...) {
				require.NoError(t, err)
				results = append(results, result)
			}
			require.Len(t, results, 1)
			assert.Equal(t, tt.expectedSpans, results[0].Trace.SpanCount())
			assert.Equal(t, tt.expectedTruncated, results[0].Truncated)
			// The span warning stays in place for GetTraces callers.
			firstSpan := results[0].Trace.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
			_, hasWarning := firstSpan.Attributes().Get(jptrace.WarningsAttribute)
			assert.Equal(t, tt.expectedTruncated, hasWarning)
		})
	}
}

func TestGetAggregatedTraces_ReportsTruncationOfArchiveTrace(t *testing.T) {
	const maxTraceSize = 3
	otherTraceID := pcommon.TraceID([16]byte{2})
	traceIDs := []tracestore.GetTraceParams{{TraceID: otherTraceID}, {TraceID: testTraceID}}

	primaryChunks, _ := chunksOfTrace(otherTraceID, 1)
	traceReader := &tracestoremocks.Reader{}
	traceReader.On("GetTraces", mock.Anything, traceIDs).
		Return(primaryChunks).Once()

	archiveChunks, _ := chunksOfTrace(testTraceID, 10)
	archiveTraceReader := &tracestoremocks.Reader{}
	archiveTraceReader.On("GetTraces", mock.Anything, traceIDs[1:]).
		Return(archiveChunks).Once()

	queryService := NewQueryService(traceReader, &depstoremocks.Reader{}, QueryServiceOptions{
		MaxSpansPerTrace:   maxTraceSize,
		ArchiveTraceReader: archiveTraceReader,
	})
	var results []TraceResult
	for result, err := range queryService.GetAggregatedTraces(context.Background(), traceIDs...) {
		require.NoError(t, err)
		results = append(results, result)
	}
	require.Len(t, results, 2)
	assert.False(t, results[0].Truncated)
	assert.True(t, results[1].Truncated)
	assert.Equal(t, maxTraceSize, results[1].Trace.SpanCount())
}

func TestGetAggregatedTraces_ReturnsReaderError(t *testing.T) {
	readerErr := errors.New("reader failed")
	traceIDs := []tracestore.GetTraceParams{{TraceID: testTraceID}}
	traceReader := &tracestoremocks.Reader{}
	traceReader.On("GetTraces", mock.Anything, traceIDs).
		Return(iter.Seq2[[]ptrace.Traces, error](func(yield func([]ptrace.Traces, error) bool) {
			yield(nil, readerErr)
		})).Once()
	queryService := NewQueryService(traceReader, &depstoremocks.Reader{}, QueryServiceOptions{})

	var gotErr error
	for result, err := range queryService.GetAggregatedTraces(context.Background(), traceIDs...) {
		assert.Equal(t, TraceResult{}, result)
		gotErr = err
	}
	require.ErrorIs(t, gotErr, readerErr)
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

// TestFindTraces_EnvelopeIsSettledOnce covers the checks every trace search shares regardless
// of which API it arrived on. A refused query never reaches the reader: a search has no
// expectation, so a call to the reader would fail the test. The same rules apply to FindTraceSummaries,
// which shares prepareSearchQuery, so one call stands for both.
func TestFindTraces_EnvelopeIsSettledOnce(t *testing.T) {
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

// TestFindTraceSummaries_PaginatedRequestLeavesSearchDepthUnset covers the other half of
// the search-depth default: FindTraceSummaries shares prepareSearchQuery with FindTraces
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

func flattenPageChunks[T any](seq iter.Seq2[PageChunk[[]T], error]) ([]T, error) {
	var results []T
	for chunk, err := range seq {
		if err != nil {
			return nil, err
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
	want := []tracestore.TraceSummary{{RootServiceName: "native"}}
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

// TestFindTraces_ServiceNameRequired covers the boundary RFC 0013 §3.3 puts here: a search
// that omits the service name is rejected unless the reader declares it can serve one, and
// the rejection happens before storage is touched — the search has no expectation set in
// the rejecting cases, so a call to the reader would fail the test.
func TestFindTraces_ServiceNameRequired(t *testing.T) {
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
