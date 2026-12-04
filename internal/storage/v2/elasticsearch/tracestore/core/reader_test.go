// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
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
		trace, err := r.reader.GetTraces(context.Background(), query)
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

		traces, err := r.reader.multiRead(context.Background(), []dbmodel.TraceID{traceID1, traceID2}, date, date)
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.NoError(t, err)
		require.NotNil(t, traces)
		require.Len(t, traces, 2)

		for i, s := range []dbmodel.Span{spanID1, spanID2} {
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
// timestamp — the bug this reproduces.
type searchAfterFake struct {
	esclient.Searcher // only MultiSearch is exercised
	corpus            []dbmodel.Span
}

func (f *searchAfterFake) MultiSearch(_ context.Context, reqs []esclient.MultiSearchRequest) ([]esclient.SearchResponse, error) {
	resps := make([]esclient.SearchResponse, len(reqs))
	for i := range reqs {
		req := &reqs[i]
		resps[i] = f.page(req.Search)
	}
	return resps, nil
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
	var hits []esclient.SearchHit
	for i := range f.corpus {
		sp := &f.corpus[i]
		after := sp.StartTime > afterTime
		if !after && tieBreak {
			after = sp.StartTime == afterTime && string(sp.SpanID) > afterSpanID
		}
		if !after {
			continue
		}
		src, err := json.Marshal(sp)
		if err != nil {
			panic(err)
		}
		hits = append(hits, esclient.SearchHit{Source: src})
		if len(hits) == req.Size {
			break
		}
	}
	return esclient.SearchResponse{
		Hits: esclient.HitsResult{Total: esclient.TotalHits{Value: len(f.corpus)}, Hits: hits},
	}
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

	traces, err := reader.multiRead(context.Background(), []dbmodel.TraceID{traceID}, base, base.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, traces, 1)

	gotSpanIDs := make([]string, 0, len(traces[0].Spans))
	for _, sp := range traces[0].Spans {
		gotSpanIDs = append(gotSpanIDs, string(sp.SpanID))
	}
	assert.ElementsMatch(t, []string{"aa", "bb", "cc"}, gotSpanIDs,
		"all spans sharing the boundary startTime must be returned; a missing span means search_after paged without a tie-breaker")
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
		trace, err := r.reader.GetTraces(context.Background(), query)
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
		// An empty _msearch response set ends multiRead without producing traces.
		mockMultiSearchService(r).Return([]esclient.SearchResponse{}, nil)
		query := []dbmodel.TraceID{dbmodel.TraceID("testing-id")}
		trace, err := r.reader.GetTraces(context.Background(), query)
		require.NoError(t, err)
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
		trace, err := r.reader.GetTraces(context.Background(), query)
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
		trace, err := r.reader.GetTraces(context.Background(), query)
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
		trace, err := r.reader.GetTraces(context.Background(), query)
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

func collapsedTraceIDsResponse(ids ...string) *esclient.SearchResponse {
	hits := make([]esclient.SearchHit, len(ids))
	for i, id := range ids {
		hits[i].Sort = []json.RawMessage{json.RawMessage("1577934245000000"), json.RawMessage(strconv.Quote(id))}
	}
	return &esclient.SearchResponse{Hits: esclient.HitsResult{Hits: hits}}
}

func TestFindTraceIDs(t *testing.T) {
	end := time.Date(2020, 1, 2, 0, 2, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		lookback  time.Duration
		depth     uint32
		windows   []time.Duration
		responses [][]string
	}{
		{
			name:      "recent window fills depth",
			lookback:  time.Hour,
			depth:     2,
			windows:   []time.Duration{time.Minute},
			responses: [][]string{{"1", "2"}},
		},
		{
			name:      "wider result replaces overlapping recent hits",
			lookback:  time.Hour,
			depth:     3,
			windows:   []time.Duration{time.Minute, 4 * time.Minute, 16 * time.Minute},
			responses: [][]string{{"1"}, {"1", "2"}, {"1", "2", "3"}},
		},
		{
			name:      "minimum reached with fewer hits than default depth",
			lookback:  6 * time.Minute,
			windows:   []time.Duration{time.Minute, 4 * time.Minute, 6 * time.Minute},
			responses: [][]string{nil, {"1"}, {"1", "2"}},
		},
		{
			name:      "short range is searched once",
			lookback:  30 * time.Second,
			depth:     1,
			windows:   []time.Duration{30 * time.Second},
			responses: [][]string{{"1"}},
		},
		{
			name:      "same minimum and maximum",
			depth:     1,
			windows:   []time.Duration{0},
			responses: [][]string{nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				depth := tc.depth
				if depth == 0 {
					depth = defaultSearchDepth
				}
				rotation := indices.NewPeriodicRotation("test-jaeger-span", "2006-01-02", 24*time.Hour)
				r.reader.spanRotation = rotation
				calls := make([]*mock.Call, 0, len(tc.windows))
				for i, window := range tc.windows {
					start := end.Add(-window)
					calls = append(calls, r.searcher.On("Search", mock.Anything, rotation.ReadTargets(start, end),
						mock.MatchedBy(func(req esclient.SearchRequest) bool {
							if req.Size != int(depth) {
								return false
							}
							got, err := req.Query.Source()
							require.NoError(t, err)
							want, err := esquery.NewBoolQuery().Must(r.reader.buildStartTimeQuery(start, end)).Source()
							require.NoError(t, err)
							return reflect.DeepEqual(want, got)
						})).Return(collapsedTraceIDsResponse(tc.responses[i]...), nil).Once())
				}
				mock.InOrder(calls...)

				got, err := r.reader.FindTraceIDs(context.Background(), dbmodel.TraceQueryParameters{
					StartTimeMin: end.Add(-tc.lookback),
					StartTimeMax: end,
					SearchDepth:  tc.depth,
				})
				require.NoError(t, err)
				last := tc.responses[len(tc.responses)-1]
				want := make([]dbmodel.TraceID, len(last))
				for i, id := range last {
					want[i] = dbmodel.TraceID(id)
				}
				assert.Equal(t, want, got)
			})
		})
	}
}

func TestFindTraceIDsRangeCrossesEpoch(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		start := time.Unix(-1, 0).UTC()
		end := time.Unix(120, 0).UTC()
		r.reader.spanRotation = indices.NewPeriodicRotation("test-jaeger-span", "2006-01-02", 24*time.Hour)
		mockSearchService(r).Run(func(args mock.Arguments) {
			request := args.Get(2).(esclient.SearchRequest)
			got, err := request.Query.Source()
			require.NoError(t, err)
			want, err := esquery.NewBoolQuery().Must(r.reader.buildStartTimeQuery(start, end)).Source()
			require.NoError(t, err)
			assert.Equal(t, want, got)
		}).Return(collapsedTraceIDsResponse(), nil).Once()

		ids, err := r.reader.FindTraceIDs(context.Background(), dbmodel.TraceQueryParameters{
			StartTimeMin: start,
			StartTimeMax: end,
			SearchDepth:  1,
		})
		require.NoError(t, err)
		assert.Empty(t, ids)
	})
}

func TestFindTraceIDsPartialResultsFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		timedOut     bool
		failedShards int
	}{
		{name: "timeout", timedOut: true},
		{name: "shard failure", failedShards: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				result := collapsedTraceIDsResponse("1")
				result.TimedOut = tc.timedOut
				result.Shards.Failed = tc.failedShards
				first := mockSearchService(r).Return(result, nil).Once()
				fallback := r.searcher.On("Search", mock.Anything, mock.Anything,
					mock.MatchedBy(func(req esclient.SearchRequest) bool {
						return req.Collapse == nil && req.Aggregations[traceIDAggregation] != nil
					})).Return(&esclient.SearchResponse{
					Aggregations: termsAggregations(map[string]esclient.AggregationResult{
						traceIDAggregation: {Buckets: []esclient.AggregationBucket{{Key: "2"}}},
					}),
				}, nil).Once()
				mock.InOrder(first, fallback)
				query := validSummaryQuery()
				query.SearchDepth = 1 // A partial response may already have this many hits.
				ids, err := r.reader.FindTraceIDs(context.Background(), query)
				require.NoError(t, err)
				assert.Equal(t, []dbmodel.TraceID{"2"}, ids)
			})
		})
	}
}

func TestFindTraceIDsInvalidHit(t *testing.T) {
	for _, tc := range []struct {
		name string
		sort []json.RawMessage
		err  string
	}{
		{name: "missing sort", err: "expected two sort values"},
		{name: "wrong type", sort: []json.RawMessage{[]byte("1"), []byte("2")}, err: "decode collapsed trace ID"},
		{name: "null trace ID", sort: []json.RawMessage{[]byte("1"), []byte("null")}, err: "collapsed trace hit is missing a trace ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				mockSearchService(r).Return(&esclient.SearchResponse{
					Hits: esclient.HitsResult{Hits: []esclient.SearchHit{{Sort: tc.sort}}},
				}, nil).Once()
				ids, err := r.reader.FindTraceIDs(context.Background(), validSummaryQuery())
				require.ErrorContains(t, err, tc.err)
				assert.Nil(t, ids)
			})
		})
	}
}

func TestFindTraceIDsResultWindowFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp *esclient.SearchResponse
		err  error
		want []dbmodel.TraceID
	}{
		{
			name: "returns the aggregation buckets in order",
			resp: &esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{
				traceIDAggregation: {Buckets: []esclient.AggregationBucket{{Key: "3"}, {Key: "1"}}},
			})},
			want: []dbmodel.TraceID{"3", "1"},
		},
		{name: "search error", err: errors.New("aggregation failed")},
		{name: "missing bucket", resp: &esclient.SearchResponse{
			Aggregations: termsAggregations(map[string]esclient.AggregationResult{"other": {}}),
		}, err: ErrUnableToFindTraceIDAggregation},
		{name: "empty response", resp: &esclient.SearchResponse{}, want: []dbmodel.TraceID{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				query := validSummaryQuery()
				query.StartTimeMin = query.StartTimeMax.Add(-time.Hour)
				query.SearchDepth = tracestore.MaxSearchDepth + 1
				windowErr := esclient.ResponseError{
					Err:        errors.New("all shards failed"),
					StatusCode: http.StatusBadRequest,
					Body:       []byte(`{"error":{"reason":"Result window is too large"}}`),
				}
				first := mockSearchService(r).Return(nil, windowErr).Once()
				fallback := r.searcher.On("Search", mock.Anything, mock.Anything,
					mock.MatchedBy(func(req esclient.SearchRequest) bool {
						agg := req.Aggregations[traceIDAggregation]
						if req.Size != 0 || req.Collapse != nil || agg == nil {
							return false
						}
						q, err := req.Query.Source()
						require.NoError(t, err)
						fullQuery, err := r.reader.buildFindTraceIDsQuery(query)
						require.NoError(t, err)
						full, err := fullQuery.Source()
						require.NoError(t, err)
						body, err := agg.Source()
						require.NoError(t, err)
						want := map[string]any{
							"terms": map[string]any{
								"field": "traceID",
								"size":  uint64(query.SearchDepth),
								"order": []any{map[string]string{"startTime": "desc"}},
							},
							"aggregations": map[string]any{
								"startTime": map[string]any{"max": map[string]any{"field": "startTime"}},
							},
						}
						return reflect.DeepEqual(full, q) && reflect.DeepEqual(want, body)
					})).Return(tc.resp, tc.err).Once()
				mock.InOrder(first, fallback)
				ids, err := r.reader.FindTraceIDs(context.Background(), query)
				require.ErrorIs(t, err, tc.err)
				assert.Equal(t, tc.want, ids)
			})
		})
	}
}

func TestSpanReader_FindTraces(t *testing.T) {
	hits := []esclient.SearchHit{{Source: exampleESSpan}}

	withSpanReader(t, func(r *spanReaderTest) {
		// find trace IDs
		mockSearchService(r).Return(collapsedTraceIDsResponse("1"), nil)
		// bulk read traces
		mockMultiSearchService(r).Return([]esclient.SearchResponse{
			{Hits: esclient.HitsResult{Hits: hits}},
			{Hits: esclient.HitsResult{Hits: hits}},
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

		traces, err := r.reader.FindTraces(context.Background(), traceQuery)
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

		traces, err := r.reader.FindTraces(context.Background(), traceQuery)
		require.ErrorIs(t, err, ErrStartAndEndTimeNotSet)
		assert.Nil(t, traces)
		r.searcher.AssertNotCalled(t, "Search")
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "the attempt is still traced")
	})
}

func TestSpanReader_FindTracesSearchFailure(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		searchErr := errors.New("search failure")
		mockSearchService(r).Return(nil, searchErr).Once()

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
		}

		traces, err := r.reader.FindTraces(context.Background(), traceQuery)
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.ErrorIs(t, err, searchErr)
		assert.Nil(t, traces)
	})
}

func TestSpanReader_FindTracesNoTraceIDs(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		mockSearchService(r).Return(collapsedTraceIDsResponse(), nil)

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
		}

		traces, err := r.reader.FindTraces(context.Background(), traceQuery)
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.NoError(t, err)
		assert.Empty(t, traces)
	})
}

func TestSpanReader_FindTracesReadTraceFailure(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		mockSearchService(r).Return(collapsedTraceIDsResponse("1"), nil)
		mockMultiSearchService(r).Return(nil, errors.New("read error"))

		traceQuery := dbmodel.TraceQueryParameters{
			ServiceName: serviceName,
			Tags: map[string]string{
				"hello": "world",
			},
			StartTimeMin: time.Now().Add(-1 * time.Hour),
			StartTimeMax: time.Now(),
		}

		traces, err := r.reader.FindTraces(context.Background(), traceQuery)
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.EqualError(t, err, "read error")
		assert.Empty(t, traces)
	})
}

func TestSpanReader_FindTracesSpanCollectionFailure(t *testing.T) {
	badSpan := []byte(`{"TraceID": "123"asjlgajdfhilqghi[adfvca} bad json`)
	badHits := []esclient.SearchHit{{Source: badSpan}}

	withSpanReader(t, func(r *spanReaderTest) {
		mockSearchService(r).Return(collapsedTraceIDsResponse("1"), nil)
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

		traces, err := r.reader.FindTraces(context.Background(), traceQuery)
		require.NotEmpty(t, r.traceBuffer.GetSpans(), "Spans recorded")
		require.Error(t, err)
		assert.Empty(t, traces)
	})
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
	expectedStr := `{ "range":
			{ "duration": {
				        "gte": 1000000,
				        "lte": 2000000 }
			}
		}`
	withSpanReader(t, func(r *spanReaderTest) {
		durationMin := time.Second
		durationMax := time.Second * 2
		durationQuery := r.reader.buildDurationQuery(durationMin, durationMax)
		actual, err := durationQuery.Source()
		require.NoError(t, err)

		expected := make(map[string]any)
		json.Unmarshal([]byte(expectedStr), &expected)
		// We need to do this because we cannot process a json into uint64.
		expected["range"].(map[string]any)["duration"].(map[string]any)["gte"] = model.DurationAsMicroseconds(durationMin)
		expected["range"].(map[string]any)["duration"].(map[string]any)["lte"] = model.DurationAsMicroseconds(durationMax)

		assert.EqualValues(t, expected, actual)
	})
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

		services, err := r.reader.FindTraces(context.Background(), traceQuery)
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
				trace, err := r.reader.GetTraces(context.Background(), query)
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
			_, err := reader.GetTraces(ctx, []dbmodel.TraceID{"1234567890abcdef"})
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
					Value: "alice",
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
// find_trace_ids (_search collapsed by traceID) and get_traces (_msearch
// with search_after). Fixed query times keep the range filters deterministic.
func TestReaderRequestSnapshots(t *testing.T) {
	start := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(time.Hour)
	traceQuery := dbmodel.TraceQueryParameters{
		ServiceName:   "test-service",
		OperationName: "test-operation",
		Tags:          map[string]string{"http.status_code": "200"},
		StartTimeMin:  end.Add(-30 * time.Second),
		StartTimeMax:  end,
		DurationMin:   time.Second,
		DurationMax:   time.Minute,
		SearchDepth:   20,
	}
	traceIDs := []dbmodel.TraceID{"1234567890abcdef"}

	findTraceIDs := map[es.BackendVersion]string{}
	getTraces := map[es.BackendVersion]string{}

	for _, version := range es.AllVersions {
		rec := dataRecorder()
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

		rec.Reset()
		_, err = reader.multiRead(ctx, traceIDs, start, end)
		require.NoError(t, err)
		getTraces[version] = rec.Marshal(t)
	}

	snapshottest.AssertByVersion(t, "testdata/find_trace_ids", findTraceIDs)
	snapshottest.AssertByVersion(t, "testdata/get_traces", getTraces)
}
