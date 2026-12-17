// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	esclientmocks "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	esquery "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/snapshottest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

const (
	defaultMaxDocCount = 10_000
	testingTraceId     = "testing-id"
)

var exampleESSpan = []byte(
	`{
	   "traceID": "1",
	   "parentSpanID": "2",
	   "spanID": "3",
	   "flags": 0,
	   "operationName": "op",
	   "references": [],
	   "startTime": 812965625,
	   "duration": 3290114992,
	   "tags": [
	      {
		 "key": "tag",
		 "value": "1965806585",
		 "type": "int64"
	      }
	   ],
	   "logs": [
	      {
		 "timestamp": 812966073,
		 "fields": [
		    {
		       "key": "logtag",
		       "value": "helloworld",
		       "type": "string"
		    }
		 ]
	      }
	   ],
	   "process": {
	      "serviceName": "serv",
	      "tags": [
		 {
		    "key": "processtag",
		    "value": "false",
		    "type": "bool"
		 }
	      ]
	   }
	}`,
)

type spanReaderTest struct {
	searcher    *esclientmocks.Searcher
	logger      *zap.Logger
	logBuffer   *testutils.Buffer
	traceBuffer *tracetest.InMemoryExporter
	reader      *SpanReader
}

func tracerProvider(t *testing.T) (trace.TracerProvider, *tracetest.InMemoryExporter, func()) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSyncer(exporter),
	)
	closer := func() {
		require.NoError(t, tp.Shutdown(context.Background()))
	}
	return tp, exporter, closer
}

func withSpanReader(t *testing.T, fn func(r *spanReaderTest)) {
	searcher := esclientmocks.NewSearcher(t)
	tracer, exp, closer := tracerProvider(t)
	defer closer()
	logger, logBuffer := testutils.NewLogger()
	r := &spanReaderTest{
		searcher:    searcher,
		logger:      logger,
		logBuffer:   logBuffer,
		traceBuffer: exp,
		reader: NewSpanReader(SpanReaderParams{
			Searcher:               searcher,
			Logger:                 zap.NewNop(),
			Tracer:                 tracer.Tracer("test"),
			MaxSpanAge:             0,
			MaxTraceDuration:       24 * time.Hour,
			TagDotReplacement:      "@",
			MaxDocCount:            defaultMaxDocCount,
			SpanSearchTieBreakByID: true,
			SpanRotation:           indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour),
			ServiceRotation:        indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
		}),
	}
	fn(r)
}

func withArchiveSpanReader(t *testing.T, readAlias bool, readAliasSuffix string, fn func(r *spanReaderTest)) {
	searcher := esclientmocks.NewSearcher(t)
	tracer, exp, closer := tracerProvider(t)
	defer closer()
	logger, logBuffer := testutils.NewLogger()

	var spanRotation, serviceRotation indices.Rotation
	if readAlias {
		suffix := "read"
		if readAliasSuffix != "" {
			suffix = readAliasSuffix
		}
		spanRotation = indices.NewAliasedRotation(config.SpanIndexName+config.IndexSeparator+suffix, config.SpanIndexName+config.IndexSeparator+suffix)
		serviceRotation = indices.NewAliasedRotation(config.ServiceIndexName+config.IndexSeparator+suffix, config.ServiceIndexName+config.IndexSeparator+suffix)
	} else {
		spanRotation = indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour)
		serviceRotation = indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour)
	}

	r := &spanReaderTest{
		searcher:    searcher,
		logger:      logger,
		logBuffer:   logBuffer,
		traceBuffer: exp,
		reader: NewSpanReader(SpanReaderParams{
			Searcher:          searcher,
			Logger:            zap.NewNop(),
			Tracer:            tracer.Tracer("test"),
			MaxSpanAge:        0,
			MaxTraceDuration:  24 * time.Hour,
			TagDotReplacement: "@",
			SpanRotation:      spanRotation,
			ServiceRotation:   serviceRotation,
		}),
	}
	fn(r)
}

func TestNewSpanReader(t *testing.T) {
	params := SpanReaderParams{
		MaxSpanAge: time.Hour * 72,
		Logger:     zaptest.NewLogger(t),
	}
	reader := NewSpanReader(params)
	require.NotNil(t, reader)
	assert.Equal(t, time.Hour*72, reader.maxSpanAge)
}

func TestSpanReader_ServiceQueriesUseBoundedLookback(t *testing.T) {
	searcher := esclientmocks.NewSearcher(t)
	searcher.On(
		"Search",
		mock.Anything,
		mock.Anything,
		mock.Anything,
	).Run(func(args mock.Arguments) {
		assert.Len(t, args.Get(1).([]string), 4)
	}).Return(&esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
		servicesAggregation:   {},
		operationsAggregation: {},
	})}, nil).Twice()

	reader := NewSpanReader(SpanReaderParams{
		Searcher:            searcher,
		MaxSpanAge:          DawnOfTimeSpanAge,
		ServicesMaxLookback: 72 * time.Hour,
		MaxDocCount:         defaultMaxDocCount,
		Logger:              zap.NewNop(),
		Tracer:              noop.NewTracerProvider().Tracer("test"),
		ServiceRotation:     indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
	})

	_, err := reader.GetServices(context.Background())
	require.NoError(t, err)
	_, err = reader.GetOperations(context.Background(), dbmodel.OperationQueryParameters{ServiceName: "service"})
	require.NoError(t, err)
}

func TestSpanReaderRotations(t *testing.T) {
	date := time.Date(2019, 10, 10, 5, 0, 0, 0, time.UTC)

	logger, _ := testutils.NewLogger()
	tracer, _, closer := tracerProvider(t)
	defer closer()

	testCases := []struct {
		name            string
		spanRotation    indices.Rotation
		serviceRotation indices.Rotation
		expectedIndices []string
	}{
		{
			name:            "periodic rotations",
			spanRotation:    indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02-15", 24*time.Hour),
			serviceRotation: indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
			expectedIndices: []string{"jaeger-span-2019-10-10-05", "jaeger-service-2019-10-10"},
		},
		{
			name:            "aliased rotations",
			spanRotation:    indices.NewAliasedRotation("jaeger-span-write", "jaeger-span-read"),
			serviceRotation: indices.NewAliasedRotation("jaeger-service-write", "jaeger-service-read"),
			expectedIndices: []string{"jaeger-span-read", "jaeger-service-read"},
		},
		{
			name: "with remote clusters",
			spanRotation: indices.NewRemoteClusterRotation(
				indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02-15", 24*time.Hour),
				[]string{"cluster_one", "cluster_two"},
			),
			serviceRotation: indices.NewRemoteClusterRotation(
				indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
				[]string{"cluster_one", "cluster_two"},
			),
			expectedIndices: []string{
				"jaeger-span-2019-10-10-05",
				"cluster_one:jaeger-span-2019-10-10-05",
				"cluster_two:jaeger-span-2019-10-10-05",
				"jaeger-service-2019-10-10",
				"cluster_one:jaeger-service-2019-10-10",
				"cluster_two:jaeger-service-2019-10-10",
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewSpanReader(SpanReaderParams{
				Logger:          logger,
				Tracer:          tracer.Tracer("test"),
				SpanRotation:    tc.spanRotation,
				ServiceRotation: tc.serviceRotation,
			})
			actualSpan := r.spanRotation.ReadTargets(date, date)
			actualService := r.serviceRotation.ReadTargets(date, date)
			assert.Equal(t, tc.expectedIndices, append(actualSpan, actualService...))
		})
	}
}

func TestSpanReader_GetTrace(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		hits := []esclient.SearchHit{{Source: exampleESSpan}}
		mockMultiSearchService(r).Return([]esclient.SearchResponse{
			{Hits: esclient.HitsResult{Hits: hits}},
		}, nil)
		query := []dbmodel.TraceID{dbmodel.TraceID(testingTraceId)}
		trace, err := collectTraces(r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange(query...)))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.NoError(t, err)
		require.NotNil(t, trace)
		assert.Len(t, trace, 1)
		expectedSpans, err := r.reader.collectSpans(hits)
		require.NoError(t, err)

		require.Len(t, trace[0].Spans, 1)
		assert.Equal(t, trace[0].Spans[0], expectedSpans[0])
	})
}

func TestSpanReader_multiRead_followUp_query(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		traceID1 := dbmodel.TraceID(testingTraceId + "1")
		traceID2 := dbmodel.TraceID(testingTraceId + "2")
		date := time.Date(2019, 10, 10, 5, 0, 0, 0, time.UTC)
		spanID1 := dbmodel.Span{
			SpanID:    "0",
			TraceID:   traceID1,
			StartTime: model.TimeAsEpochMicroseconds(date),
			Tags:      []dbmodel.KeyValue{},
			Process: dbmodel.Process{
				Tags: []dbmodel.KeyValue{},
			},
		}
		spanBytesID1, err := json.Marshal(spanID1)
		require.NoError(t, err)
		spanID2 := dbmodel.Span{
			SpanID:    "0",
			TraceID:   traceID2,
			StartTime: model.TimeAsEpochMicroseconds(date),
			Tags:      []dbmodel.KeyValue{},
			Process: dbmodel.Process{
				Tags: []dbmodel.KeyValue{},
			},
		}
		spanBytesID2, err := json.Marshal(spanID2)
		require.NoError(t, err)

		// Round 1: two searches (one per trace ID). traceID1's response reports two
		// total hits but returns only one span, which triggers a follow-up search;
		// traceID2's response is complete.
		firstRound := []esclient.SearchResponse{
			{Hits: esclient.HitsResult{Total: esclient.TotalHits{Value: 2}, Hits: []esclient.SearchHit{{Source: spanBytesID1}}}},
			{Hits: esclient.HitsResult{Total: esclient.TotalHits{Value: 1}, Hits: []esclient.SearchHit{{Source: spanBytesID2}}}},
		}
		// Round 2: the single follow-up search for traceID1, now fully fetched.
		secondRound := []esclient.SearchResponse{
			{Hits: esclient.HitsResult{Total: esclient.TotalHits{Value: 2}, Hits: []esclient.SearchHit{{Source: spanBytesID1}}}},
		}

		// Every sub-request must sort (startTime, spanID)-ascending and track total
		// hits. The first page carries no search_after; the follow-up resumes from the
		// last span's (startTime, spanID).
		hasSort := func(s esclient.SearchRequest) bool {
			return len(s.Sort) == 2 &&
				s.Sort[0] == esclient.SortOrder{Field: startTimeField, Order: esquery.Ascending} &&
				s.Sort[1] == esclient.SortOrder{Field: spanIDField, Order: esquery.Ascending} &&
				s.TrackTotalHits
		}
		firstPage := func(req esclient.MultiSearchRequest) bool {
			return hasSort(req.Search) && len(req.Search.SearchAfter) == 0
		}
		paginates := func(req esclient.MultiSearchRequest, wantTime uint64, wantSpanID string) bool {
			s := req.Search
			return hasSort(s) &&
				len(s.SearchAfter) == 2 &&
				s.SearchAfter[0] == any(wantTime) && s.SearchAfter[1] == any(wantSpanID)
		}

		r.searcher.On("MultiSearch", mock.Anything, mock.MatchedBy(func(reqs []esclient.MultiSearchRequest) bool {
			return len(reqs) == 2 && firstPage(reqs[0]) && firstPage(reqs[1])
		})).Return(firstRound, nil).Once()
		r.searcher.On("MultiSearch", mock.Anything, mock.MatchedBy(func(reqs []esclient.MultiSearchRequest) bool {
			return len(reqs) == 1 && paginates(reqs[0], spanID1.StartTime, string(spanID1.SpanID))
		})).Return(secondRound, nil).Once()

		timeRanges := []TimeRange{{Start: date, End: date}}
		traces, err := collectTraces(r.reader.multiRead(context.Background(), []traceTimeRanges{
			{traceID: traceID1, timeRanges: timeRanges},
			{traceID: traceID2, timeRanges: timeRanges},
		}))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.NoError(t, err)
		require.NotNil(t, traces)
		require.Len(t, traces, 2)

		// traceID2 comes first, because the first request returned all its spans.
		for i, s := range []dbmodel.Span{spanID2, spanID1} {
			actual := traces[i].Spans[0]
			actualData, err := json.Marshal(actual)
			require.NoError(t, err)
			expectedData, err := json.Marshal(s)
			require.NoError(t, err)
			assert.Equal(t, string(expectedData), string(actualData))
		}
	})
}

// searchAfterFake is a Searcher that implements Elasticsearch/OpenSearch
// search_after paging over a fixed, pre-sorted span corpus, honoring exactly the
// sort keys and cursor each request declares. It lets multiRead's real paging
// loop run end-to-end: with the (startTime, spanID) tie-breaker the whole trace
// is returned; paging on startTime alone skips spans that share the boundary
// timestamp — the bug this reproduces. The corpus may hold several traces, and
// each search gets the spans of the trace that its traceID term names.
type searchAfterFake struct {
	esclient.Searcher // only Search and MultiSearch are exercised
	corpus            []dbmodel.Span
	// spansAddedBeforeRequest adds spans to traces just before the fake answers the
	// _msearch request with the given index, as a trace that is still being written does.
	spansAddedBeforeRequest map[int]map[dbmodel.TraceID]int
	errByRequestIndex       map[int]error
	requests                [][]esclient.MultiSearchRequest // one entry per call of MultiSearch
}

// searchOfTrace is one search of an _msearch request, as searchAfterFake records it.
type searchOfTrace struct {
	traceID dbmodel.TraceID
	// size is the largest number of spans that the search may return.
	size int
	// afterStartTime is the start time of the span after which the search continues,
	// or 0 for a search from the first span of the trace.
	afterStartTime uint64
}

// addSpans appends spanCount spans to the trace. In a trace that only addSpans
// built, the start times of the spans are 1, 2, 3 and so on, so a test names a
// span of such a trace by its start time.
func (f *searchAfterFake) addSpans(traceID dbmodel.TraceID, spanCount int) {
	startTime := uint64(0)
	for i := range f.corpus {
		if f.corpus[i].TraceID == traceID {
			startTime++
		}
	}
	for range spanCount {
		startTime++
		f.corpus = append(f.corpus, dbmodel.Span{
			TraceID:   traceID,
			SpanID:    dbmodel.SpanID(fmt.Sprintf("span%d", startTime)),
			StartTime: startTime,
		})
	}
}

// Search answers the search for trace IDs with every trace of the corpus.
func (f *searchAfterFake) Search(context.Context, []string, esclient.SearchRequest) (*esclient.SearchResponse, error) {
	traceIDs := make([]string, len(f.corpus))
	for i := range f.corpus {
		traceIDs[i] = string(f.corpus[i].TraceID)
	}
	slices.Sort(traceIDs)
	traceIDs = slices.Compact(traceIDs)
	buckets := make([]esclient.AggregationBucket, len(traceIDs))
	for i, traceID := range traceIDs {
		buckets[i] = esclient.AggregationBucket{Key: traceID}
	}
	return &esclient.SearchResponse{
		Aggregations: termsAggregations(map[string]esclient.AggregationResult{
			traceIDAggregation: {Buckets: buckets},
		}),
	}, nil
}

func (f *searchAfterFake) MultiSearch(_ context.Context, reqs []esclient.MultiSearchRequest) ([]esclient.SearchResponse, error) {
	requestIndex := len(f.requests)
	f.requests = append(f.requests, reqs)
	for traceID, spanCount := range f.spansAddedBeforeRequest[requestIndex] {
		f.addSpans(traceID, spanCount)
	}
	if err := f.errByRequestIndex[requestIndex]; err != nil {
		return nil, err
	}
	resps := make([]esclient.SearchResponse, len(reqs))
	for i, req := range reqs {
		resps[i] = f.page(req.Search)
	}
	return resps, nil
}

// searchedTraceID returns the trace ID in the traceID term of the search.
func searchedTraceID(req esclient.SearchRequest) dbmodel.TraceID {
	query, err := req.Query.Source()
	if err != nil {
		panic(err)
	}
	queryJSON, err := json.Marshal(query)
	if err != nil {
		panic(err)
	}
	var traceQuery struct {
		Bool struct {
			Must []struct {
				Term struct {
					TraceID dbmodel.TraceID `json:"traceID"`
				} `json:"term"`
			} `json:"must"`
		} `json:"bool"`
	}
	if err := json.Unmarshal(queryJSON, &traceQuery); err != nil {
		panic(err)
	}
	return traceQuery.Bool.Must[0].Term.TraceID
}

func (f *searchAfterFake) page(req esclient.SearchRequest) esclient.SearchResponse {
	// The request declares whether spanID is a sort key; page accordingly so the
	// fake models both the fixed and the pre-fix behavior faithfully. The first
	// page carries no search_after, so it starts from the beginning of the corpus.
	tieBreak := len(req.Sort) > 1 && req.Sort[1].Field == spanIDField
	var afterTime uint64
	afterSpanID := ""
	if len(req.SearchAfter) > 0 {
		afterTime, _ = req.SearchAfter[0].(uint64)
		if tieBreak && len(req.SearchAfter) > 1 {
			afterSpanID, _ = req.SearchAfter[1].(string)
		}
	}
	traceID := searchedTraceID(req)
	traceSpanCount := 0
	var hits []esclient.SearchHit
	for i := range f.corpus {
		sp := &f.corpus[i]
		if sp.TraceID != traceID {
			continue
		}
		traceSpanCount++
		after := sp.StartTime > afterTime
		if !after && tieBreak {
			after = sp.StartTime == afterTime && string(sp.SpanID) > afterSpanID
		}
		if !after || len(hits) == req.Size {
			continue
		}
		src, err := json.Marshal(sp)
		if err != nil {
			panic(err)
		}
		hits = append(hits, esclient.SearchHit{Source: src})
	}
	return esclient.SearchResponse{
		Hits: esclient.HitsResult{Total: esclient.TotalHits{Value: traceSpanCount}, Hits: hits},
	}
}

// allSearches returns the searches of every _msearch request that the fake received.
func (f *searchAfterFake) allSearches() [][]searchOfTrace {
	searches := make([][]searchOfTrace, len(f.requests))
	for requestIndex, reqs := range f.requests {
		for _, req := range reqs {
			search := searchOfTrace{
				traceID: searchedTraceID(req.Search),
				size:    req.Search.Size,
			}
			if len(req.Search.SearchAfter) > 0 {
				search.afterStartTime, _ = req.Search.SearchAfter[0].(uint64)
			}
			searches[requestIndex] = append(searches[requestIndex], search)
		}
	}
	return searches
}

// TestSpanReader_multiRead_tieBreakerAvoidsSpanLoss is the regression test for the
// search_after tie-breaker: a trace whose spans share a startTime across a page
// boundary. The corpus has three spans at the same startTime and a page size of
// two, so the second page begins inside the equal-timestamp run. With the
// (startTime, spanID) tie-breaker all three spans are returned; paging on
// startTime alone drops the third, because search_after excludes every span at
// the boundary timestamp.
func TestSpanReader_multiRead_tieBreakerAvoidsSpanLoss(t *testing.T) {
	const traceID = dbmodel.TraceID("1234567890abcdef")
	base := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	ts := model.TimeAsEpochMicroseconds(base)
	corpus := []dbmodel.Span{
		{TraceID: traceID, SpanID: "aa", StartTime: ts},
		{TraceID: traceID, SpanID: "bb", StartTime: ts},
		{TraceID: traceID, SpanID: "cc", StartTime: ts},
	}
	reader := NewSpanReader(SpanReaderParams{
		Searcher:         &searchAfterFake{corpus: corpus},
		MaxSpanAge:       72 * time.Hour,
		MaxTraceDuration: 24 * time.Hour,
		MaxDocCount:      2, // page size < corpus, so a page boundary falls inside the equal-timestamp run
		Logger:           zap.NewNop(),
		Tracer:           noop.NewTracerProvider().Tracer("test"),
		SpanRotation:     indices.NewAliasedRotation("jaeger-span-write-000001", "jaeger-span-read"),
		ServiceRotation:  indices.NewAliasedRotation("jaeger-service-write-000001", "jaeger-service-read"),
	})

	traces, err := collectTraces(reader.multiRead(context.Background(), []traceTimeRanges{
		{
			traceID:    traceID,
			timeRanges: []TimeRange{{Start: base, End: base.Add(time.Hour)}},
		},
	}))
	require.NoError(t, err)
	require.Len(t, traces, 1)

	gotSpanIDs := make([]string, 0, len(traces[0].Spans))
	for _, sp := range traces[0].Spans {
		gotSpanIDs = append(gotSpanIDs, string(sp.SpanID))
	}
	assert.ElementsMatch(t, []string{"aa", "bb", "cc"}, gotSpanIDs,
		"all spans sharing the boundary startTime must be returned; a missing span means search_after paged without a tie-breaker")
}

// collectTraces joins the consecutive batches of each trace into one trace.
func collectTraces(batches iter.Seq2[[]dbmodel.Span, error]) ([]dbmodel.Trace, error) {
	traces := []dbmodel.Trace{}
	for spans, err := range batches {
		if err != nil {
			return nil, err
		}
		if lastTraceIndex := len(traces) - 1; lastTraceIndex >= 0 && traces[lastTraceIndex].Spans[0].TraceID == spans[0].TraceID {
			traces[lastTraceIndex].Spans = append(traces[lastTraceIndex].Spans, spans...)
		} else {
			traces = append(traces, dbmodel.Trace{Spans: spans})
		}
	}
	return traces, nil
}

// lookupsWithoutTimeRange returns one lookup for each trace ID, with a time range
// whose start and end are not set.
func lookupsWithoutTimeRange(traceIDs ...dbmodel.TraceID) []TraceLookup {
	lookups := make([]TraceLookup, len(traceIDs))
	for i, traceID := range traceIDs {
		lookups[i] = TraceLookup{
			TraceID: traceID,
		}
	}
	return lookups
}

// spanKeys names each span of each batch as "traceID/spanID", so that a test can
// state which spans every batch holds and in which order the batches arrive.
func spanKeys(batches [][]dbmodel.Span) [][]string {
	keys := make([][]string, len(batches))
	for i, batch := range batches {
		for j := range batch {
			keys[i] = append(keys[i], string(batch[j].TraceID)+"/"+string(batch[j].SpanID))
		}
	}
	return keys
}

func spanHits(t *testing.T, spans ...dbmodel.Span) []esclient.SearchHit {
	hits := make([]esclient.SearchHit, len(spans))
	for i := range spans {
		source, err := json.Marshal(&spans[i])
		require.NoError(t, err)
		hits[i] = esclient.SearchHit{Source: source}
	}
	return hits
}

func fiveSpanTraceReader() (*SpanReader, *searchAfterFake) {
	const traceID = dbmodel.TraceID("1234567890abcdef")
	searcher := &searchAfterFake{
		corpus: []dbmodel.Span{
			{TraceID: traceID, SpanID: "aa", StartTime: 1},
			{TraceID: traceID, SpanID: "bb", StartTime: 2},
			{TraceID: traceID, SpanID: "cc", StartTime: 3},
			{TraceID: traceID, SpanID: "dd", StartTime: 4},
			{TraceID: traceID, SpanID: "ee", StartTime: 5},
		},
	}
	reader := newSnapshotReaderWithParams(searcher, func(p *SpanReaderParams) {
		p.MaxDocCount = 2
	})
	return reader, searcher
}

func TestSpanReader_GetTraces_YieldsOneBatchPerSearch(t *testing.T) {
	reader, searcher := fiveSpanTraceReader()

	var batches [][]dbmodel.Span
	// The number of _msearch requests sent by the time each batch arrives shows that a batch
	// is yielded before the next one is requested.
	var requestCounts []int
	for spans, err := range reader.GetTraces(context.Background(), lookupsWithoutTimeRange("1234567890abcdef")) {
		require.NoError(t, err)
		batches = append(batches, spans)
		requestCounts = append(requestCounts, len(searcher.requests))
	}

	assert.Equal(t, [][]string{
		{"1234567890abcdef/aa", "1234567890abcdef/bb"},
		{"1234567890abcdef/cc", "1234567890abcdef/dd"},
		{"1234567890abcdef/ee"},
	}, spanKeys(batches))
	assert.Equal(t, []int{1, 2, 3}, requestCounts)
	assert.Len(t, searcher.requests, 3, "a trace that is complete needs no further search")
}

func TestSpanReader_GetTraces_StopsSearchingWhenConsumerStops(t *testing.T) {
	reader, searcher := fiveSpanTraceReader()

	for _, err := range reader.GetTraces(context.Background(), lookupsWithoutTimeRange("1234567890abcdef")) {
		require.NoError(t, err)
		break
	}

	assert.Len(t, searcher.requests, 1, "the second batch must not be requested after the consumer stopped")
}

func TestSpanReader_GetTraces_KeepsBatchesOfOneTraceConsecutive(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		const (
			traceID1 = dbmodel.TraceID("trace1")
			traceID2 = dbmodel.TraceID("trace2")
		)
		batch := func(total int, span dbmodel.Span) esclient.SearchResponse {
			return esclient.SearchResponse{
				Hits: esclient.HitsResult{
					Total: esclient.TotalHits{Value: total},
					Hits:  spanHits(t, span),
				},
			}
		}
		// The first request asks for both traces; each later request asks for the
		// next batch of the first trace alone.
		r.searcher.On("MultiSearch", mock.Anything, mock.MatchedBy(func(reqs []esclient.MultiSearchRequest) bool {
			return len(reqs) == 2
		})).Return([]esclient.SearchResponse{
			batch(3, dbmodel.Span{TraceID: traceID1, SpanID: "aa", StartTime: 1}),
			batch(1, dbmodel.Span{TraceID: traceID2, SpanID: "zz", StartTime: 1}),
		}, nil).Once()
		hasSingleSearch := func(reqs []esclient.MultiSearchRequest) bool {
			return len(reqs) == 1
		}
		r.searcher.On("MultiSearch", mock.Anything, mock.MatchedBy(hasSingleSearch)).Return([]esclient.SearchResponse{
			batch(3, dbmodel.Span{TraceID: traceID1, SpanID: "bb", StartTime: 2}),
		}, nil).Once()
		r.searcher.On("MultiSearch", mock.Anything, mock.MatchedBy(hasSingleSearch)).Return([]esclient.SearchResponse{
			batch(3, dbmodel.Span{TraceID: traceID1, SpanID: "cc", StartTime: 3}),
		}, nil).Once()

		var batches [][]dbmodel.Span
		for spans, err := range r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange(traceID1, traceID2)) {
			require.NoError(t, err)
			batches = append(batches, spans)
		}

		// The second trace comes first, because the first request returned all its spans.
		assert.Equal(t, [][]string{
			{"trace2/zz"},
			{"trace1/aa"},
			{"trace1/bb"},
			{"trace1/cc"},
		}, spanKeys(batches))
	})
}

// lookupsWithRepeatedTraceID names trace2 three times, each time with another time
// range, and trace1 before the last of them. A time range is one hour of a day of
// January 2020.
func lookupsWithRepeatedTraceID() []TraceLookup {
	day := func(dayOfMonth int) TimeRange {
		return TimeRange{
			Start: time.Date(2020, 1, dayOfMonth, 12, 0, 0, 0, time.UTC),
			End:   time.Date(2020, 1, dayOfMonth, 13, 0, 0, 0, time.UTC),
		}
	}
	return []TraceLookup{
		{TraceID: "trace2", TimeRange: day(12)},
		{TraceID: "trace2", TimeRange: day(14)},
		{TraceID: "trace1", TimeRange: day(12)},
		{TraceID: "trace2", TimeRange: day(10)},
	}
}

// A trace ID that the caller names several times is searched once, in all the time ranges that
// the caller gave for it, so the trace is yielded once. TestReaderRequestSnapshots
// holds the time filter of the search.
func TestSpanReader_GetTraces_GroupsTimeRangesOfRepeatedTraceID(t *testing.T) {
	// The searcher answers each search with the trace that its query names, so a
	// trace ID that is searched twice is yielded twice.
	searcher := &searchAfterFake{
		corpus: []dbmodel.Span{
			{TraceID: "trace1", SpanID: "aa", StartTime: 1},
			{TraceID: "trace2", SpanID: "aa", StartTime: 1},
		},
	}
	reader := newSnapshotReaderWithParams(searcher, func(p *SpanReaderParams) {
		p.MaxSpanAge = DawnOfTimeSpanAge
		p.SpanRotation = indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour)
	})

	var batches [][]dbmodel.Span
	for spans, err := range reader.GetTraces(context.Background(), lookupsWithRepeatedTraceID()) {
		require.NoError(t, err)
		batches = append(batches, spans)
	}

	assert.Equal(t, [][]string{
		{"trace2/aa"},
		{"trace1/aa"},
	}, spanKeys(batches))

	requests := searcher.requests
	require.Len(t, requests, 1)
	require.Len(t, requests[0], 2)
	// The indices of trace2 cover the time from the start of its earliest range to
	// the end of its latest range, each widened by the MaxTraceDuration of the
	// reader, 24 hours.
	assert.Equal(t, []string{
		"jaeger-span-2020-01-15",
		"jaeger-span-2020-01-14",
		"jaeger-span-2020-01-13",
		"jaeger-span-2020-01-12",
		"jaeger-span-2020-01-11",
		"jaeger-span-2020-01-10",
		"jaeger-span-2020-01-09",
	}, requests[0][0].Indices)
	assert.Equal(t, []string{
		"jaeger-span-2020-01-13",
		"jaeger-span-2020-01-12",
		"jaeger-span-2020-01-11",
	}, requests[0][1].Indices)
}

// searchQueryJSON returns the query of the search as JSON.
func searchQueryJSON(t *testing.T, search esclient.MultiSearchRequest) string {
	query, err := search.Search.Query.Source()
	require.NoError(t, err)
	queryJSON, err := json.Marshal(query)
	require.NoError(t, err)
	return string(queryJSON)
}

// A time range without a start begins MaxSpanAge before now, and a time range without
// an end ends now. A start or an end that the caller set is used as given. The reader
// of this test has a MaxSpanAge of 72 hours and widens every time range by its
// MaxTraceDuration of 24 hours.
func TestSpanReader_GetTraces_TimeRangeDefaults(t *testing.T) {
	// recentTime is younger than the MaxSpanAge of the reader.
	recentTime := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	recentTimeMs := recentTime.UnixMilli()
	// oldTime is older than the MaxSpanAge of the reader.
	oldTime := time.Date(2020, 1, 10, 12, 0, 0, 0, time.UTC)
	const dayMillis = 24 * 60 * 60 * 1000
	// expectedBound is a bound of the time filter: either a fixed time in epoch
	// milliseconds, or a distance from the time at which the lookup runs.
	type expectedBound struct {
		millis  int64
		fromNow time.Duration
	}
	// expectedIndices is the index list of the search, for a case whose time range
	// does not depend on the time at which the lookup runs.
	tests := []struct {
		name            string
		timeRange       TimeRange
		expectedGte     expectedBound
		expectedLte     expectedBound
		expectedIndices []string
	}{
		{
			name:        "start and end are not set",
			timeRange:   TimeRange{},
			expectedGte: expectedBound{fromNow: -96 * time.Hour},
			expectedLte: expectedBound{fromNow: 24 * time.Hour},
		},
		{
			name:        "only start is set",
			timeRange:   TimeRange{Start: recentTime},
			expectedGte: expectedBound{millis: recentTimeMs - dayMillis},
			expectedLte: expectedBound{fromNow: 24 * time.Hour},
		},
		{
			name:        "only end is set",
			timeRange:   TimeRange{End: recentTime},
			expectedGte: expectedBound{fromNow: -96 * time.Hour},
			expectedLte: expectedBound{millis: recentTimeMs + dayMillis},
		},
		{
			name:        "start and end are set",
			timeRange:   TimeRange{Start: recentTime.Add(-time.Hour), End: recentTime},
			expectedGte: expectedBound{millis: recentTimeMs - dayMillis - 60*60*1000},
			expectedLte: expectedBound{millis: recentTimeMs + dayMillis},
		},
		{
			name:            "start and end are older than MaxSpanAge",
			timeRange:       TimeRange{Start: oldTime, End: oldTime.Add(time.Hour)},
			expectedGte:     expectedBound{millis: oldTime.UnixMilli() - dayMillis},
			expectedLte:     expectedBound{millis: oldTime.UnixMilli() + dayMillis + 60*60*1000},
			expectedIndices: []string{"jaeger-span-2020-01-11", "jaeger-span-2020-01-10", "jaeger-span-2020-01-09"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			searcher := &searchAfterFake{}
			reader := newSnapshotReaderWithParams(searcher, func(p *SpanReaderParams) {
				p.SpanRotation = indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour)
			})

			earliestNow := time.Now()
			_, err := collectTraces(reader.GetTraces(context.Background(), []TraceLookup{
				{
					TraceID:   "trace1",
					TimeRange: test.timeRange,
				},
			}))
			latestNow := time.Now()
			require.NoError(t, err)

			require.Len(t, searcher.requests, 1)
			require.Len(t, searcher.requests[0], 1)
			var query struct {
				Bool struct {
					Must []struct {
						Range struct {
							StartTimeMillis struct {
								Gte int64 `json:"gte"`
								Lte int64 `json:"lte"`
							} `json:"startTimeMillis"`
						} `json:"range"`
					} `json:"must"`
				} `json:"bool"`
			}
			require.NoError(t, json.Unmarshal([]byte(searchQueryJSON(t, searcher.requests[0][0])), &query))
			require.Len(t, query.Bool.Must, 2)
			timeFilter := query.Bool.Must[1].Range.StartTimeMillis
			assertBound := func(expected expectedBound, actual int64) {
				if expected.fromNow == 0 {
					assert.Equal(t, expected.millis, actual)
					return
				}
				assert.GreaterOrEqual(t, actual, earliestNow.Add(expected.fromNow).UnixMilli())
				assert.LessOrEqual(t, actual, latestNow.Add(expected.fromNow).UnixMilli())
			}
			assertBound(test.expectedGte, timeFilter.Gte)
			assertBound(test.expectedLte, timeFilter.Lte)
			if test.expectedIndices != nil {
				assert.Equal(t, test.expectedIndices, searcher.requests[0][0].Indices)
			}
		})
	}
}

// yieldedBatch is one batch that the reader yielded: the trace, the start times of
// its first and last span, and the number of _msearch requests that the reader had
// sent when it yielded the batch.
type yieldedBatch struct {
	traceID            dbmodel.TraceID
	firstSpanStartTime uint64
	lastSpanStartTime  uint64
	requestCount       int
}

// multiReadCases are lookups of several traces with the searches and the batches that
// multiRead is expected to produce for them. Every lookup names the traces in the
// order of their IDs.
var multiReadCases = []struct {
	name                    string
	maxDocCount             int
	spanCountByTraceID      map[dbmodel.TraceID]int
	spansAddedBeforeRequest map[int]map[dbmodel.TraceID]int
	expectedSearches        [][]searchOfTrace
	expectedBatches         []yieldedBatch
}{
	{
		// Each of the three searches of the first request may return a third of
		// maxDocCount. t2 and t3 are complete after it and are yielded before t1.
		name:        "complete traces are yielded before an unfinished trace",
		maxDocCount: 10,
		spanCountByTraceID: map[dbmodel.TraceID]int{
			"t1": 5,
			"t2": 2,
			"t3": 3,
		},
		expectedSearches: [][]searchOfTrace{
			{
				{traceID: "t1", size: 3},
				{traceID: "t2", size: 3},
				{traceID: "t3", size: 3},
			},
			{
				{traceID: "t1", size: 2, afterStartTime: 3},
			},
		},
		expectedBatches: []yieldedBatch{
			{traceID: "t2", firstSpanStartTime: 1, lastSpanStartTime: 2, requestCount: 1},
			{traceID: "t3", firstSpanStartTime: 1, lastSpanStartTime: 3, requestCount: 1},
			{traceID: "t1", firstSpanStartTime: 1, lastSpanStartTime: 3, requestCount: 1},
			{traceID: "t1", firstSpanStartTime: 4, lastSpanStartTime: 5, requestCount: 2},
		},
	},
	{
		// After the first request t5 lacks 2 spans, t3 lacks 3, t4 lacks 4 and t1
		// lacks 7. The first three lack 9 together and share a request; t1 would
		// bring that to 16, more than maxDocCount, so it gets the next request.
		name:        "unfinished traces share requests, the smallest first",
		maxDocCount: 10,
		spanCountByTraceID: map[dbmodel.TraceID]int{
			"t1": 9,
			"t2": 2,
			"t3": 5,
			"t4": 6,
			"t5": 4,
		},
		expectedSearches: [][]searchOfTrace{
			{
				{traceID: "t1", size: 2},
				{traceID: "t2", size: 2},
				{traceID: "t3", size: 2},
				{traceID: "t4", size: 2},
				{traceID: "t5", size: 2},
			},
			{
				{traceID: "t5", size: 2, afterStartTime: 2},
				{traceID: "t3", size: 3, afterStartTime: 2},
				{traceID: "t4", size: 4, afterStartTime: 2},
			},
			{
				{traceID: "t1", size: 7, afterStartTime: 2},
			},
		},
		expectedBatches: []yieldedBatch{
			{traceID: "t2", firstSpanStartTime: 1, lastSpanStartTime: 2, requestCount: 1},
			{traceID: "t5", firstSpanStartTime: 1, lastSpanStartTime: 2, requestCount: 1},
			{traceID: "t5", firstSpanStartTime: 3, lastSpanStartTime: 4, requestCount: 2},
			{traceID: "t3", firstSpanStartTime: 1, lastSpanStartTime: 2, requestCount: 2},
			{traceID: "t3", firstSpanStartTime: 3, lastSpanStartTime: 5, requestCount: 2},
			{traceID: "t4", firstSpanStartTime: 1, lastSpanStartTime: 2, requestCount: 2},
			{traceID: "t4", firstSpanStartTime: 3, lastSpanStartTime: 6, requestCount: 2},
			{traceID: "t1", firstSpanStartTime: 1, lastSpanStartTime: 2, requestCount: 2},
			{traceID: "t1", firstSpanStartTime: 3, lastSpanStartTime: 9, requestCount: 3},
		},
	},
	{
		// t2 lacks 10 spans after the first request, more than maxDocCount, so each of
		// its later requests holds one search of maxDocCount spans.
		name:        "a trace that lacks more than maxDocCount spans is finished alone",
		maxDocCount: 4,
		spanCountByTraceID: map[dbmodel.TraceID]int{
			"t1": 3,
			"t2": 12,
		},
		expectedSearches: [][]searchOfTrace{
			{
				{traceID: "t1", size: 2},
				{traceID: "t2", size: 2},
			},
			{
				{traceID: "t1", size: 1, afterStartTime: 2},
			},
			{
				{traceID: "t2", size: 4, afterStartTime: 2},
			},
			{
				{traceID: "t2", size: 4, afterStartTime: 6},
			},
			{
				{traceID: "t2", size: 4, afterStartTime: 10},
			},
		},
		expectedBatches: []yieldedBatch{
			{traceID: "t1", firstSpanStartTime: 1, lastSpanStartTime: 2, requestCount: 1},
			{traceID: "t1", firstSpanStartTime: 3, lastSpanStartTime: 3, requestCount: 2},
			{traceID: "t2", firstSpanStartTime: 1, lastSpanStartTime: 2, requestCount: 2},
			{traceID: "t2", firstSpanStartTime: 3, lastSpanStartTime: 6, requestCount: 3},
			{traceID: "t2", firstSpanStartTime: 7, lastSpanStartTime: 10, requestCount: 4},
			{traceID: "t2", firstSpanStartTime: 11, lastSpanStartTime: 12, requestCount: 5},
		},
	},
	{
		// t1 and t2 share the second request. t1 receives 3 more spans before that
		// request, so the 2 spans that the request returns for it are not the rest of
		// the trace, and a third request loads the rest before t2 is yielded.
		name:        "a trace that grew after the first request is finished alone",
		maxDocCount: 10,
		spanCountByTraceID: map[dbmodel.TraceID]int{
			"t1": 7,
			"t2": 8,
		},
		spansAddedBeforeRequest: map[int]map[dbmodel.TraceID]int{
			1: {"t1": 3},
		},
		expectedSearches: [][]searchOfTrace{
			{
				{traceID: "t1", size: 5},
				{traceID: "t2", size: 5},
			},
			{
				{traceID: "t1", size: 2, afterStartTime: 5},
				{traceID: "t2", size: 3, afterStartTime: 5},
			},
			{
				{traceID: "t1", size: 10, afterStartTime: 7},
			},
		},
		expectedBatches: []yieldedBatch{
			{traceID: "t1", firstSpanStartTime: 1, lastSpanStartTime: 5, requestCount: 1},
			{traceID: "t1", firstSpanStartTime: 6, lastSpanStartTime: 7, requestCount: 2},
			{traceID: "t1", firstSpanStartTime: 8, lastSpanStartTime: 10, requestCount: 3},
			{traceID: "t2", firstSpanStartTime: 1, lastSpanStartTime: 5, requestCount: 3},
			{traceID: "t2", firstSpanStartTime: 6, lastSpanStartTime: 8, requestCount: 3},
		},
	},
	{
		// maxDocCount divided by the number of traces is less than one span.
		name:        "the first search of a trace returns at least one span",
		maxDocCount: 2,
		spanCountByTraceID: map[dbmodel.TraceID]int{
			"t1": 1,
			"t2": 1,
			"t3": 1,
		},
		expectedSearches: [][]searchOfTrace{
			{
				{traceID: "t1", size: 1},
				{traceID: "t2", size: 1},
				{traceID: "t3", size: 1},
			},
		},
		expectedBatches: []yieldedBatch{
			{traceID: "t1", firstSpanStartTime: 1, lastSpanStartTime: 1, requestCount: 1},
			{traceID: "t2", firstSpanStartTime: 1, lastSpanStartTime: 1, requestCount: 1},
			{traceID: "t3", firstSpanStartTime: 1, lastSpanStartTime: 1, requestCount: 1},
		},
	},
}

// newSeveralTracesReader returns a reader over a searchAfterFake that holds the given
// traces, and lookups that name these traces in the order of their IDs.
func newSeveralTracesReader(maxDocCount int, spanCountByTraceID map[dbmodel.TraceID]int) (*SpanReader, *searchAfterFake, []TraceLookup) {
	searcher := &searchAfterFake{}
	traceIDs := slices.Sorted(maps.Keys(spanCountByTraceID))
	for _, traceID := range traceIDs {
		searcher.addSpans(traceID, spanCountByTraceID[traceID])
	}
	reader := newSnapshotReaderWithParams(searcher, func(p *SpanReaderParams) {
		p.MaxDocCount = maxDocCount
	})
	return reader, searcher, lookupsWithoutTimeRange(traceIDs...)
}

// yieldedBatches runs the iterator and describes each batch that it yields. It stops
// after maxBatchCount batches, or at the first error, which it returns.
func yieldedBatches(batches iter.Seq2[[]dbmodel.Span, error], searcher *searchAfterFake, maxBatchCount int) ([]yieldedBatch, error) {
	var batchRecords []yieldedBatch
	for spans, err := range batches {
		if err != nil {
			return batchRecords, err
		}
		batchRecords = append(batchRecords, yieldedBatch{
			traceID:            spans[0].TraceID,
			firstSpanStartTime: spans[0].StartTime,
			lastSpanStartTime:  spans[len(spans)-1].StartTime,
			requestCount:       len(searcher.requests),
		})
		if len(batchRecords) == maxBatchCount {
			break
		}
	}
	return batchRecords, nil
}

func TestSpanReader_GetTraces_SearchesAndBatches(t *testing.T) {
	for _, test := range multiReadCases {
		t.Run(test.name, func(t *testing.T) {
			reader, searcher, lookups := newSeveralTracesReader(test.maxDocCount, test.spanCountByTraceID)
			searcher.spansAddedBeforeRequest = test.spansAddedBeforeRequest

			batches, err := yieldedBatches(reader.GetTraces(context.Background(), lookups), searcher, len(test.expectedBatches)+1)

			require.NoError(t, err)
			assert.Equal(t, test.expectedBatches, batches)
			assert.Equal(t, test.expectedSearches, searcher.allSearches())
		})
	}
}

// FindTraces loads the traces that it found in the same way as GetTraces loads the
// traces of its lookups. TestReaderRequestSnapshots holds the time filter of its
// searches.
func TestSpanReader_FindTraces_SearchesAndBatches(t *testing.T) {
	start := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, test := range multiReadCases {
		t.Run(test.name, func(t *testing.T) {
			reader, searcher, _ := newSeveralTracesReader(test.maxDocCount, test.spanCountByTraceID)
			searcher.spansAddedBeforeRequest = test.spansAddedBeforeRequest

			batches, err := yieldedBatches(reader.FindTraces(context.Background(), dbmodel.TraceQueryParameters{
				StartTimeMin: start,
				StartTimeMax: start.Add(time.Hour),
			}), searcher, len(test.expectedBatches)+1)

			require.NoError(t, err)
			assert.Equal(t, test.expectedBatches, batches)
			assert.Equal(t, test.expectedSearches, searcher.allSearches())
		})
	}
}

// The consumer stops after a number of batches of the case "unfinished traces share
// requests, the smallest first". The reader has then sent only the requests that the
// batches up to that one needed.
func TestSpanReader_GetTraces_SendsNoRequestAfterConsumerStops(t *testing.T) {
	tests := []struct {
		name                 string
		batchCount           int
		expectedRequestCount int
	}{
		{
			name:                 "after a trace that the first request completed",
			batchCount:           1,
			expectedRequestCount: 1,
		},
		{
			name:                 "after the first batch of the first trace of a shared request",
			batchCount:           2,
			expectedRequestCount: 1,
		},
		{
			name:                 "after the second batch of a trace of a shared request",
			batchCount:           3,
			expectedRequestCount: 2,
		},
		{
			name:                 "after the first batch of a later trace of a shared request",
			batchCount:           4,
			expectedRequestCount: 2,
		},
		{
			name:                 "after the first batch of the trace of the last request",
			batchCount:           8,
			expectedRequestCount: 2,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader, searcher, lookups := newSeveralTracesReader(10, map[dbmodel.TraceID]int{
				"t1": 9,
				"t2": 2,
				"t3": 5,
				"t4": 6,
				"t5": 4,
			})

			batches, err := yieldedBatches(reader.GetTraces(context.Background(), lookups), searcher, test.batchCount)

			require.NoError(t, err)
			assert.Len(t, batches, test.batchCount)
			assert.Len(t, searcher.requests, test.expectedRequestCount)
		})
	}
}

// A request that fails ends the iteration with its error, after the batches that the
// reader yielded before it sent the request.
func TestSpanReader_GetTraces_RequestFailureAfterBatches(t *testing.T) {
	tests := []struct {
		name                string
		failingRequestIndex int
		expectedBatches     []yieldedBatch
	}{
		{
			name:                "the request that two unfinished traces share",
			failingRequestIndex: 1,
			expectedBatches: []yieldedBatch{
				{traceID: "t3", firstSpanStartTime: 1, lastSpanStartTime: 3, requestCount: 1},
				{traceID: "t1", firstSpanStartTime: 1, lastSpanStartTime: 4, requestCount: 1},
			},
		},
		{
			name:                "the request for one trace that still lacks spans",
			failingRequestIndex: 2,
			expectedBatches: []yieldedBatch{
				{traceID: "t3", firstSpanStartTime: 1, lastSpanStartTime: 3, requestCount: 1},
				{traceID: "t1", firstSpanStartTime: 1, lastSpanStartTime: 4, requestCount: 1},
				{traceID: "t1", firstSpanStartTime: 5, lastSpanStartTime: 5, requestCount: 2},
				{traceID: "t2", firstSpanStartTime: 1, lastSpanStartTime: 4, requestCount: 2},
				{traceID: "t2", firstSpanStartTime: 5, lastSpanStartTime: 12, requestCount: 2},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// t1 and t2 lack 1 and 8 spans after the first request and share the
			// second request. t2 grows by 9 spans before that request, so it needs
			// a third request, of its own.
			reader, searcher, lookups := newSeveralTracesReader(12, map[dbmodel.TraceID]int{
				"t1": 5,
				"t2": 12,
				"t3": 3,
			})
			searcher.spansAddedBeforeRequest = map[int]map[dbmodel.TraceID]int{
				1: {"t2": 9},
			}
			searcher.errByRequestIndex = map[int]error{
				test.failingRequestIndex: errors.New("connection reset"),
			}

			batches, err := yieldedBatches(reader.GetTraces(context.Background(), lookups), searcher, 100)

			require.ErrorContains(t, err, "connection reset")
			assert.Equal(t, test.expectedBatches, batches)
			assert.Len(t, searcher.requests, test.failingRequestIndex+1)
		})
	}
}

func TestSpanReader_GetTraces_LaterBatchFailure(t *testing.T) {
	tests := []struct {
		name            string
		laterBatches    []esclient.SearchResponse
		laterBatchesErr error
		expectedErr     string
	}{
		{
			name:            "request fails",
			laterBatchesErr: errors.New("connection reset"),
			expectedErr:     "connection reset",
		},
		{
			name: "multi-search item fails",
			laterBatches: []esclient.SearchResponse{
				{
					Error:  json.RawMessage(`{"type":"search_phase_execution_exception","reason":"all shards failed"}`),
					Status: 503,
				},
			},
			expectedErr: "status 503",
		},
		{
			// A response without an item for the search is malformed. Taking it for
			// the end of the trace would truncate the trace without an error.
			name:         "response has no items",
			laterBatches: []esclient.SearchResponse{},
			expectedErr:  "multi-search returned 0 responses for 1 searches",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				mockMultiSearchService(r).Return([]esclient.SearchResponse{
					{
						Hits: esclient.HitsResult{
							Total: esclient.TotalHits{Value: 2},
							Hits:  spanHits(t, dbmodel.Span{TraceID: "trace1", SpanID: "aa", StartTime: 1}),
						},
					},
				}, nil).Once()
				mockMultiSearchService(r).Return(test.laterBatches, test.laterBatchesErr).Once()

				var batches [][]dbmodel.Span
				var errs []error
				for spans, err := range r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange("trace1")) {
					if err != nil {
						assert.Nil(t, spans)
						errs = append(errs, err)
						continue
					}
					require.Empty(t, errs, "no batch may follow an error")
					batches = append(batches, spans)
				}

				assert.Equal(t, [][]string{{"trace1/aa"}}, spanKeys(batches))
				require.Len(t, errs, 1)
				assert.ErrorContains(t, errs[0], test.expectedErr)
			})
		})
	}
}

func TestSpanReader_SearchAfter(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		var hits []esclient.SearchHit

		for range 10000 {
			hits = append(hits, esclient.SearchHit{Source: exampleESSpan})
		}

		resp := []esclient.SearchResponse{
			{Hits: esclient.HitsResult{Total: esclient.TotalHits{Value: 10040}, Hits: hits}},
		}
		mockMultiSearchService(r).Return(resp, nil).Times(2)

		query := []dbmodel.TraceID{dbmodel.TraceID("testing-id")}
		trace, err := collectTraces(r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange(query...)))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.NoError(t, err)
		require.NotNil(t, trace)
		assert.Len(t, trace, 1)
		expectedSpans, err := r.reader.collectSpans(hits)
		require.NoError(t, err)

		assert.Equal(t, trace[0].Spans[0], expectedSpans[0])
	})
}

func TestSpanReader_GetTraceQueryError(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		// An _msearch response without an item for the search is malformed, and
		// multiRead fails on it instead of reporting that the trace was not found.
		mockMultiSearchService(r).Return([]esclient.SearchResponse{}, nil)
		query := []dbmodel.TraceID{dbmodel.TraceID("testing-id")}
		trace, err := collectTraces(r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange(query...)))
		require.ErrorContains(t, err, "multi-search returned 0 responses for 1 searches")
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.Empty(t, trace)
	})
}

func TestSpanReader_GetTraceNilHits(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		mockMultiSearchService(r).Return([]esclient.SearchResponse{
			{Hits: esclient.HitsResult{}},
		}, nil)

		query := []dbmodel.TraceID{dbmodel.TraceID(testingTraceId)}
		trace, err := collectTraces(r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange(query...)))
		require.NoError(t, err)
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.Empty(t, trace)
	})
}

// TestSpanReader_GetTraceMultiSearchItemError verifies that a failed _msearch
// item (an error payload inside an overall HTTP 200) surfaces as an error
// instead of being skipped like an empty result — which would silently report
// an existing trace as not found, or return a truncated trace as complete when
// a search_after continuation page fails.
func TestSpanReader_GetTraceMultiSearchItemError(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		mockMultiSearchService(r).Return([]esclient.SearchResponse{
			{
				Error:  json.RawMessage(`{"type":"search_phase_execution_exception","reason":"all shards failed"}`),
				Status: 503,
			},
		}, nil)

		query := []dbmodel.TraceID{dbmodel.TraceID(testingTraceId)}
		trace, err := collectTraces(r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange(query...)))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.ErrorContains(t, err, "status 503")
		require.Nil(t, trace)
	})
}

func TestSpanReader_GetTraceInvalidSpanError(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		data := []byte(`{"TraceID": "123"asdf fadsg}`)
		mockMultiSearchService(r).Return([]esclient.SearchResponse{
			{Hits: esclient.HitsResult{Hits: []esclient.SearchHit{{Source: data}}}},
		}, nil)

		query := []dbmodel.TraceID{dbmodel.TraceID(testingTraceId)}
		trace, err := collectTraces(r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange(query...)))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.Error(t, err, "invalid span")
		require.Nil(t, trace)
	})
}

func TestSpanReader_esJSONtoJSONSpanModel(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		esSpanRaw := esclient.SearchHit{Source: exampleESSpan}

		span, err := r.reader.unmarshalJSONSpan(esSpanRaw)
		require.NoError(t, err)

		var expectedSpan dbmodel.Span
		require.NoError(t, json.Unmarshal(exampleESSpan, &expectedSpan))
		assert.Equal(t, expectedSpan, span)
	})
}

func TestSpanReader_esJSONtoJSONSpanModelError(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		data := []byte(`{"TraceID": "123"asdf fadsg}`)
		esSpanRaw := esclient.SearchHit{Source: data}

		_, err := r.reader.unmarshalJSONSpan(esSpanRaw)
		require.Error(t, err)
	})
}

func TestSpanReaderFindIndices(t *testing.T) {
	today := time.Date(1995, time.April, 21, 4, 12, 19, 95, time.UTC)
	yesterday := today.AddDate(0, 0, -1)
	twoDaysAgo := today.AddDate(0, 0, -2)
	dateLayout := "2006-01-02"

	testCases := []struct {
		startTime time.Time
		endTime   time.Time
		expected  []string
	}{
		{
			startTime: today.Add(-time.Millisecond),
			endTime:   today,
			expected: []string{
				indices.IndexWithDate(config.SpanIndexName, dateLayout, today),
			},
		},
		{
			startTime: today.Add(-13 * time.Hour),
			endTime:   today,
			expected: []string{
				indices.IndexWithDate(config.SpanIndexName, dateLayout, today),
				indices.IndexWithDate(config.SpanIndexName, dateLayout, yesterday),
			},
		},
		{
			startTime: today.Add(-48 * time.Hour),
			endTime:   today,
			expected: []string{
				indices.IndexWithDate(config.SpanIndexName, dateLayout, today),
				indices.IndexWithDate(config.SpanIndexName, dateLayout, yesterday),
				indices.IndexWithDate(config.SpanIndexName, dateLayout, twoDaysAgo),
			},
		},
	}
	rotation := indices.NewPeriodicRotation(config.SpanIndexName, dateLayout, 24*time.Hour)
	for _, testCase := range testCases {
		actual := rotation.ReadTargets(testCase.startTime, testCase.endTime)
		assert.Equal(t, testCase.expected, actual)
	}
}

func TestSpanReaderIndexWithDate(t *testing.T) {
	withSpanReader(t, func(_ *spanReaderTest) {
		actual := indices.IndexWithDate(config.SpanIndexName, "2006-01-02", time.Date(1995, time.April, 21, 4, 21, 19, 95, time.UTC))
		assert.Equal(t, "jaeger-span-1995-04-21", actual)
	})
}

func testGet(typ string, t *testing.T) {
	goodResp := &esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
		typ: {Buckets: []esclient.AggregationBucket{{Key: "123", DocCount: 16}}},
	})}
	// Aggregations present but missing the requested bucket → "could not find".
	missingResp := &esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
		"other": {},
	})}

	testCases := []struct {
		caption        string
		resp           *esclient.SearchResponse
		searchError    error
		expectedError  func() string
		expectedOutput map[string]any
	}{
		{
			caption: typ + " full behavior",
			resp:    goodResp,
			expectedOutput: map[string]any{
				operationsAggregation: []dbmodel.Operation{{Name: "123"}},
				traceIDAggregation:    []dbmodel.TraceID{"123"},
				"default":             []string{"123"},
			},
			expectedError: func() string {
				return ""
			},
		},
		{
			caption:     typ + " search error",
			searchError: errors.New("Search failure"),
			expectedError: func() string {
				if typ == operationsAggregation {
					return "search operations failed: Search failure"
				}
				return "search services failed: Search failure"
			},
		},
		{
			caption: typ + " missing aggregation",
			resp:    missingResp,
			expectedError: func() string {
				return "could not find aggregation of " + typ
			},
		},
	}

	for _, tc := range testCases {
		testCase := tc
		t.Run(testCase.caption, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				mockSearchService(r).Return(testCase.resp, testCase.searchError)
				actual, err := returnSearchFunc(typ, r)
				if testCase.expectedError() != "" {
					require.EqualError(t, err, testCase.expectedError())
					assert.Nil(t, actual)
				} else if expectedOutput, ok := testCase.expectedOutput[typ]; ok {
					assert.Equal(t, expectedOutput, actual)
				} else {
					assert.Equal(t, testCase.expectedOutput["default"], actual)
				}
			})
		})
	}
}

func returnSearchFunc(typ string, r *spanReaderTest) (any, error) {
	switch typ {
	case servicesAggregation:
		return r.reader.GetServices(context.Background())
	case operationsAggregation:
		return r.reader.GetOperations(
			context.Background(),
			dbmodel.OperationQueryParameters{ServiceName: "someService"},
		)
	case traceIDAggregation:
		return r.reader.findTraceIDsFromQuery(context.Background(), dbmodel.TraceQueryParameters{})
	default:
		return nil, errors.New("Specify services, operations, traceIDs only")
	}
}

// TestSpanReader_findTraceIDsMultipleBuckets asserts every terms-aggregation
// bucket key is returned as a trace ID, in order.
func TestSpanReader_findTraceIDsMultipleBuckets(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		resp := &esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
			traceIDAggregation: {Buckets: []esclient.AggregationBucket{
				{Key: "hello"}, {Key: "world"}, {Key: "2"},
			}},
		})}
		mockSearchService(r).Return(resp, nil)

		actual, err := r.reader.findTraceIDsFromQuery(context.Background(), dbmodel.TraceQueryParameters{})
		require.NoError(t, err)
		assert.Equal(t, []dbmodel.TraceID{"hello", "world", "2"}, actual)
	})
}

func TestSpanReader_FindTraces(t *testing.T) {
	hits := []esclient.SearchHit{{Source: exampleESSpan}}

	withSpanReader(t, func(r *spanReaderTest) {
		// find trace IDs
		mockSearchService(r).Return(&esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
			traceIDAggregation: {Buckets: []esclient.AggregationBucket{{Key: "1"}, {Key: "2"}, {Key: "3"}}},
		})}, nil)
		// bulk read traces
		mockMultiSearchService(r).Return([]esclient.SearchResponse{
			{Hits: esclient.HitsResult{Hits: hits}},
			{Hits: esclient.HitsResult{Hits: hits}},
			// The third trace has no spans.
			{Hits: esclient.HitsResult{}},
		}, nil)

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
			SearchDepth:  1,
		}

		traces, err := collectTraces(r.reader.FindTraces(context.Background(), traceQuery))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.NoError(t, err)
		assert.Len(t, traces, 1)

		trace := traces[0]
		expectedSpans, err := r.reader.collectSpans(hits)
		require.NoError(t, err)

		require.Len(t, trace.Spans, 2)
		assert.Equal(t, trace.Spans[0], expectedSpans[0])
	})
}

// TestSpanReader_FindTracesRejectsQueryBeforeSearching covers the FindTraces side of
// validation: a query that validateQuery rejects — here an unset time range — returns
// the validation error without a round trip to the cluster. TestTraceQueryParameterValidation
// covers which queries are rejected; this covers that rejection short-circuits the search.
func TestSpanReader_FindTracesRejectsQueryBeforeSearching(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
		}

		traces, err := collectTraces(r.reader.FindTraces(context.Background(), traceQuery))
		require.ErrorIs(t, err, ErrStartAndEndTimeNotSet)
		assert.Nil(t, traces)
		r.searcher.AssertNotCalled(t, "Search")
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "the attempt is still traced")
	})
}

func TestSpanReader_FindTracesAggregationFailure(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		// Aggregations present but without the traceIDs bucket → aggregation error.
		mockSearchService(r).Return(&esclient.SearchResponse{
			Aggregations: termsAggregations(map[string]esclient.AggregationResult{}),
		}, nil)

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
		}

		traces, err := collectTraces(r.reader.FindTraces(context.Background(), traceQuery))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.Error(t, err)
		assert.Nil(t, traces)
	})
}

func TestSpanReader_FindTracesNoTraceIDs(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		mockSearchService(r).Return(&esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
			traceIDAggregation: {Buckets: []esclient.AggregationBucket{}},
		})}, nil)

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
		}

		traces, err := collectTraces(r.reader.FindTraces(context.Background(), traceQuery))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.NoError(t, err)
		assert.Empty(t, traces)
	})
}

func TestSpanReader_FindTracesReadTraceFailure(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		mockSearchService(r).Return(&esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
			traceIDAggregation: {Buckets: []esclient.AggregationBucket{{Key: "1"}, {Key: "2"}}},
		})}, nil)
		mockMultiSearchService(r).Return(nil, errors.New("read error"))

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
		}

		traces, err := collectTraces(r.reader.FindTraces(context.Background(), traceQuery))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.EqualError(t, err, "read error")
		assert.Empty(t, traces)
	})
}

func TestSpanReader_FindTracesSpanCollectionFailure(t *testing.T) {
	badSpan := []byte(`{"TraceID": "123"asjlgajdfhilqghi[adfvca} bad json`)
	badHits := []esclient.SearchHit{{Source: badSpan}}

	withSpanReader(t, func(r *spanReaderTest) {
		mockSearchService(r).Return(&esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
			traceIDAggregation: {Buckets: []esclient.AggregationBucket{{Key: "1"}, {Key: "2"}}},
		})}, nil)
		mockMultiSearchService(r).Return([]esclient.SearchResponse{
			{Hits: esclient.HitsResult{Hits: badHits}},
			{Hits: esclient.HitsResult{Hits: badHits}},
		}, nil)

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
		}

		traces, err := collectTraces(r.reader.FindTraces(context.Background(), traceQuery))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.Error(t, err)
		assert.Empty(t, traces)
	})
}

func TestFindTraceIDs(t *testing.T) {
	// Services/operations reads are covered by TestSpanReader_GetServices/
	// GetOperations; findTraceIDs runs over the esclient searcher exercised here.
	testGet(traceIDAggregation, t)
}

func TestReturnSearchFunc_DefaultCase(t *testing.T) {
	r := &spanReaderTest{}

	result, err := returnSearchFunc("unknownAggregationType", r)

	assert.Nil(t, result)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Specify services, operations, traceIDs only")
}

func mockMultiSearchService(r *spanReaderTest) *mock.Call {
	return r.searcher.On("MultiSearch", mock.Anything, mock.Anything)
}

func mockSearchService(r *spanReaderTest) *mock.Call {
	return r.searcher.On("Search", mock.Anything, mock.Anything, mock.Anything)
}

func TestTraceQueryParameterValidation(t *testing.T) {
	// A tag search with no service name is a valid cross-service query (RFC 0013):
	// the tag clauses do not reference the service, so only the time range is required.
	tqp := dbmodel.TraceQueryParameters{
		ServiceName: "",
		Tags: map[string]string{
			"hello": "world",
		},
		StartTimeMin: time.Now().Add(-1 * time.Hour),
		StartTimeMax: time.Now(),
	}
	require.NoError(t, validateQuery(tqp))

	tqp.ServiceName = serviceName

	tqp.StartTimeMin = time.Time{} // time.Unix(0,0) doesn't work because timezones
	tqp.StartTimeMax = time.Time{}
	err := validateQuery(tqp)
	require.EqualError(t, err, ErrStartAndEndTimeNotSet.Error())

	tqp.StartTimeMin = time.Now()
	tqp.StartTimeMax = time.Now().Add(-1 * time.Hour)
	err = validateQuery(tqp)
	require.EqualError(t, err, ErrStartTimeMinGreaterThanMax.Error())

	tqp.StartTimeMin = time.Now().Add(-1 * time.Hour)
	tqp.StartTimeMax = time.Now()
	err = validateQuery(tqp)
	require.NoError(t, err)

	tqp.DurationMin = time.Hour
	tqp.DurationMax = time.Minute
	err = validateQuery(tqp)
	require.EqualError(t, err, ErrDurationMinGreaterThanMax.Error())
}

func TestSpanReader_buildTraceIDAggregation(t *testing.T) {
	expectedStr := `{ "terms":{
            "field":"traceID",
            "size":123,
            "order":{
               "startTime":"desc"
            }
         },
         "aggregations": {
            "startTime" : { "max": {"field": "startTime"}}
         }}`
	withSpanReader(t, func(r *spanReaderTest) {
		traceIDAggregation := r.reader.buildTraceIDAggregation(123)
		actual, err := traceIDAggregation.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal([]byte(expectedStr), &expected)
		expected["terms"].(map[string]any)["size"] = uint64(123)
		expected["terms"].(map[string]any)["order"] = []any{map[string]string{"startTime": "desc"}}
		assert.EqualValues(t, expected, actual)
	})

	withSpanReader(t, func(r *spanReaderTest) {
		traceIDAggregation := r.reader.buildTraceIDAggregation(tracestore.MaxSearchDepth + 1)
		actual, err := traceIDAggregation.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal([]byte(expectedStr), &expected)
		expected["terms"].(map[string]any)["size"] = uint64(tracestore.MaxSearchDepth + 1)
		expected["terms"].(map[string]any)["order"] = []any{map[string]string{"startTime": "desc"}}
		assert.EqualValues(t, expected, actual)
	})
}

func TestSpanReader_buildFindTraceIDsQuery(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		traceQuery := dbmodel.TraceQueryParameters{
			DurationMin:   time.Second,
			DurationMax:   time.Second * 2,
			StartTimeMin:  time.Time{},
			StartTimeMax:  time.Time{}.Add(time.Second),
			ServiceName:   "s",
			OperationName: "o",
			Tags: map[string]string{
				"hello": "world",
			},
		}

		actualQuery, err := r.reader.buildFindTraceIDsQuery(traceQuery)
		require.NoError(t, err)
		actual, err := actualQuery.Source()
		require.NoError(t, err)
		expectedQuery := esquery.NewBoolQuery().
			Must(
				r.reader.buildDurationQuery(time.Second, time.Second*2),
				r.reader.buildStartTimeQuery(time.Time{}, time.Time{}.Add(time.Second)),
				r.reader.buildServiceNameQuery("s"),
				r.reader.buildOperationNameQuery("o"),
				r.reader.buildTagQuery("hello", "world"),
			)
		expected, err := expectedQuery.Source()
		require.NoError(t, err)
		assert.Equal(t, expected, actual)
	})
}

// TestSpanReader_buildFindTraceIDsQueryWithoutServiceName pins the cross-service
// search RFC 0013 relies on: with no service name the query carries every other
// clause and simply omits the process.serviceName term, so it matches spans from all
// services rather than none.
func TestSpanReader_buildFindTraceIDsQueryWithoutServiceName(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		traceQuery := dbmodel.TraceQueryParameters{
			StartTimeMin: time.Time{},
			StartTimeMax: time.Time{}.Add(time.Second),
			Tags: map[string]string{
				"hello": "world",
			},
		}

		actualQuery, err := r.reader.buildFindTraceIDsQuery(traceQuery)
		require.NoError(t, err)
		actual, err := actualQuery.Source()
		require.NoError(t, err)
		expected, err := esquery.NewBoolQuery().
			Must(
				r.reader.buildStartTimeQuery(time.Time{}, time.Time{}.Add(time.Second)),
				r.reader.buildTagQuery("hello", "world"),
			).Source()
		require.NoError(t, err)
		assert.Equal(t, expected, actual)
	})
}

// TestSpanReader_buildFindTraceIDsQuery_errorTag covers the error tag special
// case. Non-error spans carry no error tag (only error spans get error=true), so a
// literal error=false match finds nothing; error=false must instead exclude
// error=true. The value is parsed with strconv.ParseBool so every boolean form is
// accepted, matching the in-memory store's error handling exactly (#9096, which
// also uses strconv.ParseBool). A non-boolean value keeps the previous literal
// tag match.
func TestSpanReader_buildFindTraceIDsQuery_errorTag(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		start := time.Time{}
		end := time.Time{}.Add(time.Second)
		base := func() *esquery.BoolQuery {
			return esquery.NewBoolQuery().Must(r.reader.buildStartTimeQuery(start, end))
		}
		wantSource := func(q *esquery.BoolQuery) any {
			src, err := q.Source()
			require.NoError(t, err)
			return src
		}
		errorTrueMatch := wantSource(base().Must(r.reader.buildTagQuery("error", "true")))
		errorTrueExcluded := wantSource(base().MustNot(r.reader.buildTagQuery("error", "true")))

		for _, tt := range []struct {
			value string
			want  any
		}{
			// Truthy forms match error=true.
			{"true", errorTrueMatch},
			{"True", errorTrueMatch},
			{"TRUE", errorTrueMatch},
			{"1", errorTrueMatch},
			{"t", errorTrueMatch},
			// Falsy forms exclude error=true (the complement).
			{"false", errorTrueExcluded},
			{"False", errorTrueExcluded},
			{"FALSE", errorTrueExcluded},
			{"0", errorTrueExcluded},
			{"f", errorTrueExcluded},
			// Non-boolean values keep the literal tag match.
			{"oops", wantSource(base().Must(r.reader.buildTagQuery("error", "oops")))},
			{"2", wantSource(base().Must(r.reader.buildTagQuery("error", "2")))},
		} {
			t.Run("error="+tt.value, func(t *testing.T) {
				query, err := r.reader.buildFindTraceIDsQuery(dbmodel.TraceQueryParameters{
					StartTimeMin: start,
					StartTimeMax: end,
					Tags:         map[string]string{"error": tt.value},
				})
				require.NoError(t, err)
				got, err := query.Source()
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			})
		}
	})
}

func TestSpanReader_buildDurationQuery(t *testing.T) {
	tests := []struct {
		name        string
		durationMin time.Duration
		durationMax time.Duration
		expected    map[string]any
	}{
		{
			name:        "both bounds set",
			durationMin: time.Second,
			durationMax: 2 * time.Second,
			expected: map[string]any{
				"gte": model.DurationAsMicroseconds(time.Second),
				"lte": model.DurationAsMicroseconds(2 * time.Second),
			},
		},
		{
			name:        "max unset with min below 24h",
			durationMin: time.Second,
			durationMax: 0,
			expected: map[string]any{
				"gte": model.DurationAsMicroseconds(time.Second),
			},
		},
		{
			name:        "max unset with min above 24h",
			durationMin: 25 * time.Hour,
			durationMax: 0,
			expected: map[string]any{
				"gte": model.DurationAsMicroseconds(25 * time.Hour),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				durationQuery := r.reader.buildDurationQuery(tc.durationMin, tc.durationMax)
				actual, err := durationQuery.Source()
				require.NoError(t, err)

				expected := map[string]any{
					"range": map[string]any{
						"duration": tc.expected,
					},
				}
				assert.Equal(t, expected, actual)
			})
		})
	}
}

func TestSpanReader_buildStartTimeQuery(t *testing.T) {
	expectedStr := `{ "range":
			{ "startTimeMillis": {
				         "gte": 1000000,
				         "lte": 2000000 }
			}
		}`
	withSpanReader(t, func(r *spanReaderTest) {
		startTimeMin := time.Time{}.Add(time.Second)
		startTimeMax := time.Time{}.Add(2 * time.Second)
		durationQuery := r.reader.buildStartTimeQuery(startTimeMin, startTimeMax)
		actual, err := durationQuery.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal([]byte(expectedStr), &expected)
		// We need to do this because we cannot process a json into uint64.
		expected["range"].(map[string]any)["startTimeMillis"].(map[string]any)["gte"] = model.TimeAsEpochMicroseconds(startTimeMin) / 1000
		expected["range"].(map[string]any)["startTimeMillis"].(map[string]any)["lte"] = model.TimeAsEpochMicroseconds(startTimeMax) / 1000

		assert.EqualValues(t, expected, actual)
	})
}

func TestSpanReader_buildServiceNameQuery(t *testing.T) {
	expectedStr := `{ "match": { "process.serviceName": { "query": "bat" }}}`
	withSpanReader(t, func(r *spanReaderTest) {
		serviceNameQuery := r.reader.buildServiceNameQuery("bat")
		actual, err := serviceNameQuery.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal([]byte(expectedStr), &expected)

		assert.EqualValues(t, expected, actual)
	})
}

func TestSpanReader_buildOperationNameQuery(t *testing.T) {
	expectedStr := `{ "match": { "operationName": { "query": "spook" }}}`
	withSpanReader(t, func(r *spanReaderTest) {
		operationNameQuery := r.reader.buildOperationNameQuery("spook")
		actual, err := operationNameQuery.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal([]byte(expectedStr), &expected)

		assert.EqualValues(t, expected, actual)
	})
}

func TestSpanReader_buildTagQuery(t *testing.T) {
	inStr, err := os.ReadFile("fixtures/query_01.json")
	require.NoError(t, err)
	withSpanReader(t, func(r *spanReaderTest) {
		tagQuery := r.reader.buildTagQuery("bat.foo", "spook")
		actual, err := tagQuery.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal(inStr, &expected)

		assert.EqualValues(t, expected, actual)
	})
}

func TestSpanReader_buildTagRegexQuery(t *testing.T) {
	inStr, err := os.ReadFile("fixtures/query_02.json")
	require.NoError(t, err)
	withSpanReader(t, func(r *spanReaderTest) {
		tagQuery := r.reader.buildTagQuery("bat.foo", "spo.*")
		actual, err := tagQuery.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal(inStr, &expected)

		assert.EqualValues(t, expected, actual)
	})
}

func TestSpanReader_buildTagRegexEscapedQuery(t *testing.T) {
	inStr, err := os.ReadFile("fixtures/query_03.json")
	require.NoError(t, err)
	withSpanReader(t, func(r *spanReaderTest) {
		tagQuery := r.reader.buildTagQuery("bat.foo", "spo\\*")
		actual, err := tagQuery.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal(inStr, &expected)

		assert.EqualValues(t, expected, actual)
	})
}

func TestSpanReader_buildTagQuery_SpanKindAlias(t *testing.T) {
	reader := NewSpanReader(SpanReaderParams{
		Logger:            zap.NewNop(),
		TagDotReplacement: "@",
	})

	aliasSource, err := reader.buildTagQuery("span@kind", "server").Source()
	require.NoError(t, err)
	aliasJSON, err := json.Marshal(aliasSource)
	require.NoError(t, err)
	assert.NotContains(t, string(aliasJSON), `"tag.span@kind"`)
	assert.Contains(t, string(aliasJSON), `"process.tag.span@kind"`)
	assert.Contains(t, string(aliasJSON), `"path":"tags"`)
	assert.Contains(t, string(aliasJSON), `"path":"process.tags"`)

	canonicalSource, err := reader.buildTagQuery("span.kind", "server").Source()
	require.NoError(t, err)
	canonicalJSON, err := json.Marshal(canonicalSource)
	require.NoError(t, err)
	assert.Contains(t, string(canonicalJSON), `"tag.span@kind"`)
}

func TestSpanReader_GetEmptyIndex(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		mockSearchService(r).Return(&esclient.SearchResponse{}, nil)

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
			SearchDepth:  2,
		}

		services, err := collectTraces(r.reader.FindTraces(context.Background(), traceQuery))
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.NoError(t, err)
		assert.Empty(t, services)
	})
}

func TestSpanReader_ArchiveTraces(t *testing.T) {
	testCases := []struct {
		useAliases bool
		suffix     string
	}{
		{false, ""},
		{true, ""},
		{false, "foobar"},
		{true, "foobar"},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("useAliases=%v suffix=%s", tc.useAliases, tc.suffix), func(t *testing.T) {
			withArchiveSpanReader(t, tc.useAliases, tc.suffix, func(r *spanReaderTest) {
				// An empty trace-ID list short-circuits multiRead before any search,
				// so no searcher call is expected regardless of the rotation config.
				query := []dbmodel.TraceID{}
				trace, err := collectTraces(r.reader.GetTraces(context.Background(), lookupsWithoutTimeRange(query...)))
				require.NoError(t, err)
				require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
				require.Empty(t, trace)
			})
		})
	}
}

func TestBuildTraceByIDQuery(t *testing.T) {
	tests := []struct {
		name     string
		traceID  string
		expected any
	}{
		{
			name:     "leading zero",
			traceID:  "0000000000000001",
			expected: map[string]any{"term": map[string]any{"traceID": "0000000000000001"}},
		},
		{
			name:     "long id",
			traceID:  "00000000000000010000000000000001",
			expected: map[string]any{"term": map[string]any{"traceID": "00000000000000010000000000000001"}},
		},
		{
			name:     "no leading zero",
			traceID:  "ffffffffffffffffffffffffffffffff",
			expected: map[string]any{"term": map[string]any{"traceID": "ffffffffffffffffffffffffffffffff"}},
		},
		{
			name:     "empty id",
			traceID:  "",
			expected: map[string]any{"term": map[string]any{"traceID": ""}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			q := buildTraceByIDQuery(dbmodel.TraceID(test.traceID))
			actual, err := q.Source()
			require.NoError(t, err)
			assert.Equal(t, test.expected, actual)
		})
	}
}

func TestTagsMap(t *testing.T) {
	tests := []struct {
		fieldTags map[string]any
		expected  dbmodel.KeyValue
	}{
		{fieldTags: map[string]any{"bool:bool": true}, expected: dbmodel.KeyValue{Key: "bool.bool", Value: true, Type: dbmodel.BoolType}},
		{fieldTags: map[string]any{"int.int": int64(1)}, expected: dbmodel.KeyValue{Key: "int.int", Value: int64(1), Type: dbmodel.Int64Type}},
		{fieldTags: map[string]any{"int:int": int64(2)}, expected: dbmodel.KeyValue{Key: "int.int", Value: int64(2), Type: dbmodel.Int64Type}},
		{fieldTags: map[string]any{"float": float64(1.1)}, expected: dbmodel.KeyValue{Key: "float", Value: float64(1.1), Type: dbmodel.Float64Type}},
		{fieldTags: map[string]any{"float": float64(123)}, expected: dbmodel.KeyValue{Key: "float", Value: float64(123), Type: dbmodel.Float64Type}},
		{fieldTags: map[string]any{"float": float64(123.0)}, expected: dbmodel.KeyValue{Key: "float", Value: float64(123.0), Type: dbmodel.Float64Type}},
		{fieldTags: map[string]any{"float:float": float64(123)}, expected: dbmodel.KeyValue{Key: "float.float", Value: float64(123), Type: dbmodel.Float64Type}},
		{fieldTags: map[string]any{"json_number:int": json.Number("123")}, expected: dbmodel.KeyValue{Key: "json_number.int", Value: int64(123), Type: dbmodel.Int64Type}},
		{fieldTags: map[string]any{"json_number:float": json.Number("123.0")}, expected: dbmodel.KeyValue{Key: "json_number.float", Value: float64(123.0), Type: dbmodel.Float64Type}},
		{fieldTags: map[string]any{"json_number:err": json.Number("foo")}, expected: dbmodel.KeyValue{Key: "json_number.err", Value: "invalid tag type in foo: strconv.ParseFloat: parsing \"foo\": invalid syntax", Type: dbmodel.StringType}},
		{fieldTags: map[string]any{"str": "foo"}, expected: dbmodel.KeyValue{Key: "str", Value: "foo", Type: dbmodel.StringType}},
		{fieldTags: map[string]any{"str:str": "foo"}, expected: dbmodel.KeyValue{Key: "str.str", Value: "foo", Type: dbmodel.StringType}},
		{fieldTags: map[string]any{"binary": []byte("foo")}, expected: dbmodel.KeyValue{Key: "binary", Value: []byte("foo"), Type: dbmodel.BinaryType}},
		{fieldTags: map[string]any{"binary:binary": []byte("foo")}, expected: dbmodel.KeyValue{Key: "binary.binary", Value: []byte("foo"), Type: dbmodel.BinaryType}},
		{fieldTags: map[string]any{"unsupported": struct{}{}}, expected: dbmodel.KeyValue{Key: "unsupported", Value: fmt.Sprintf("invalid tag type in %+v", struct{}{}), Type: dbmodel.StringType}},
	}
	reader := NewSpanReader(SpanReaderParams{
		TagDotReplacement: ":",
		Logger:            zap.NewNop(),
	})
	for i, test := range tests {
		t.Run(fmt.Sprintf("%d, %s", i, test.fieldTags), func(t *testing.T) {
			tags := []dbmodel.KeyValue{
				{
					Key:   "testing-key",
					Type:  dbmodel.StringType,
					Value: "testing-value",
				},
			}
			spanTags := make(map[string]any)
			maps.Copy(spanTags, test.fieldTags)
			span := &dbmodel.Span{
				Process: dbmodel.Process{
					Tag:  test.fieldTags,
					Tags: tags,
				},
				Tag:  spanTags,
				Tags: tags,
			}
			reader.mergeAllNestedAndElevatedTagsOfSpan(span)
			tags = append(tags, test.expected)
			assert.Empty(t, span.Tag)
			assert.Empty(t, span.Process.Tag)
			assert.Equal(t, tags, span.Tags)
			assert.Equal(t, tags, span.Process.Tags)
		})
	}
}

// newSnapshotReader builds a SpanReader wired to searcher, with aliased (fixed)
// index names so the recorded request paths are deterministic across runs.
func newSnapshotReader(searcher esclient.Searcher) *SpanReader {
	return newSnapshotReaderWithParams(searcher, func(*SpanReaderParams) {})
}

// newSnapshotReaderWithParams is newSnapshotReader with its parameters adjusted by override.
func newSnapshotReaderWithParams(searcher esclient.Searcher, override func(*SpanReaderParams)) *SpanReader {
	params := SpanReaderParams{
		Searcher:               searcher,
		MaxSpanAge:             72 * time.Hour,
		MaxTraceDuration:       24 * time.Hour,
		MaxDocCount:            100,
		SpanSearchTieBreakByID: true,
		Logger:                 zap.NewNop(),
		Tracer:                 noop.NewTracerProvider().Tracer("test"),
		SpanRotation:           indices.NewAliasedRotation("jaeger-span-write-000001", "jaeger-span-read"),
		ServiceRotation:        indices.NewAliasedRotation("jaeger-service-write-000001", "jaeger-service-read"),
	}
	override(&params)
	return NewSpanReader(params)
}

// TestSpanReader_ForwardsCapturedHeaders runs the reader's queries for services,
// operations, trace IDs and traces over a real esclient.Client, because the
// header is set in the client's transport and a reader over a mocked Searcher
// would not show whether it reaches the server.
func TestSpanReader_ForwardsCapturedHeaders(t *testing.T) {
	const headerName = "X-Forwarded-User"
	start := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	traceQuery := dbmodel.TraceQueryParameters{
		ServiceName:  "test-service",
		StartTimeMin: start,
		StartTimeMax: start.Add(time.Hour),
		SearchDepth:  20,
	}
	queries := map[string]func(ctx context.Context, reader *SpanReader) error{
		"GetServices": func(ctx context.Context, reader *SpanReader) error {
			_, err := reader.GetServices(ctx)
			return err
		},
		"GetOperations": func(ctx context.Context, reader *SpanReader) error {
			_, err := reader.GetOperations(ctx, dbmodel.OperationQueryParameters{ServiceName: "test-service"})
			return err
		},
		"FindTraceIDs": func(ctx context.Context, reader *SpanReader) error {
			_, err := reader.FindTraceIDs(ctx, traceQuery)
			return err
		},
		"GetTraces": func(ctx context.Context, reader *SpanReader) error {
			_, err := collectTraces(reader.GetTraces(ctx, lookupsWithoutTimeRange("1234567890abcdef")))
			return err
		},
	}
	contexts := map[string]struct {
		ctx                 context.Context
		expectedHeaderValue string
	}{
		"captured header": {
			ctx: headerforwarding.ContextWithCaptured(context.Background(), []headerforwarding.CapturedHeader{
				{
					Header: &headerforwarding.ForwardedHeader{
						HTTPName: headerName,
						Role:     headerforwarding.RoleUsername,
					},
					Values: []string{"alice"},
				},
			}),
			expectedHeaderValue: "alice",
		},
		"no captured header": {
			ctx:                 context.Background(),
			expectedHeaderValue: "",
		},
	}

	for queryName, runQuery := range queries {
		for contextName, tc := range contexts {
			t.Run(queryName+"/"+contextName, func(t *testing.T) {
				var (
					mu           sync.Mutex
					headerValues []string
				)
				rec := dataRecorder()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					headerValues = append(headerValues, r.Header.Get(headerName))
					mu.Unlock()
					rec.ServeHTTP(w, r)
				}))
				t.Cleanup(server.Close)
				esClient, err := esclient.NewClient(
					context.Background(),
					&config.Configuration{
						Servers: []string{server.URL},
						Version: 8,
					},
					zap.NewNop(),
					nil,
				)
				require.NoError(t, err)
				reader := newSnapshotReader(esclient.SearchClient{Client: esClient})

				require.NoError(t, runQuery(tc.ctx, reader))

				mu.Lock()
				defer mu.Unlock()
				require.NotEmpty(t, headerValues, "the query should reach the server")
				for _, value := range headerValues {
					assert.Equal(t, tc.expectedHeaderValue, value)
				}
			})
		}
	}
}

// TestReaderRequestSnapshots freezes the wire format of the trace-read path:
// find_trace_ids (_search with a terms aggregation) and get_traces (_msearch
// with search_after). Fixed query times keep the range filters deterministic.
// get_traces holds one labeled case for each way in which a trace gets its time
// ranges; every time range is widened by the MaxTraceDuration of the reader, 24 hours.
func TestReaderRequestSnapshots(t *testing.T) {
	type labeledRequests struct {
		Case     string          `json:"case"`
		Requests json.RawMessage `json:"requests"`
	}
	start := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(time.Hour)
	traceQuery := dbmodel.TraceQueryParameters{
		ServiceName:   "test-service",
		OperationName: "test-operation",
		Tags:          map[string]string{"http.status_code": "200"},
		StartTimeMin:  start,
		StartTimeMax:  end,
		DurationMin:   time.Second,
		DurationMax:   time.Minute,
		SearchDepth:   20,
	}
	findTraceIDs := map[es.BackendVersion]string{}
	getTraces := map[es.BackendVersion]string{}

	for _, version := range es.AllVersions {
		// The recorder answers the search for trace IDs with one trace ID, so that
		// FindTraces has a trace to load.
		rec := summaryRecorder()
		server := httptest.NewServer(rec)
		t.Cleanup(server.Close)
		esClient, err := esclient.NewClient(context.Background(), &config.Configuration{Servers: []string{server.URL}, Version: uint(version)}, zap.NewNop(), nil)
		require.NoError(t, err)
		searcher := esclient.SearchClient{Client: esClient}
		reader := newSnapshotReader(searcher)
		ctx := context.Background()

		rec.Reset()
		_, err = reader.FindTraceIDs(ctx, traceQuery)
		require.NoError(t, err)
		findTraceIDs[version] = rec.Marshal(t)

		var getTracesCases []labeledRequests
		// recordCase runs the iterator and adds the requests that it sent, except
		// the first skippedRequestCount of them, as a case of get_traces.
		recordCase := func(label string, skippedRequestCount int, batches iter.Seq2[[]dbmodel.Span, error]) {
			rec.Reset()
			_, err := collectTraces(batches)
			require.NoError(t, err)
			getTracesCases = append(getTracesCases, labeledRequests{
				Case:     label,
				Requests: json.RawMessage(snapshottest.Marshal(t, rec.Requests()[skippedRequestCount:])),
			})
		}
		recordCase("multiRead: a trace with one time range", 0, reader.multiRead(ctx, []traceTimeRanges{
			{
				traceID:    "1234567890abcdef",
				timeRanges: []TimeRange{{Start: start, End: end}},
			},
		}))
		readerOfOldTraces := newSnapshotReaderWithParams(searcher, func(p *SpanReaderParams) {
			p.MaxSpanAge = DawnOfTimeSpanAge
		})
		recordCase(
			"GetTraces: trace2 is named three times and matches a span that starts in any of its three time ranges",
			0,
			readerOfOldTraces.GetTraces(ctx, lookupsWithRepeatedTraceID()),
		)
		// The first request of FindTraces is the search for trace IDs, which
		// find_trace_ids holds.
		recordCase(
			"FindTraces: the trace that it found is searched in the time range of the query",
			1,
			reader.FindTraces(ctx, traceQuery),
		)
		getTracesJSON, err := json.MarshalIndent(getTracesCases, "", "  ")
		require.NoError(t, err)
		getTraces[version] = string(getTracesJSON)
	}

	snapshottest.AssertByVersion(t, "testdata/find_trace_ids", findTraceIDs)
	snapshottest.AssertByVersion(t, "testdata/get_traces", getTraces)
}
