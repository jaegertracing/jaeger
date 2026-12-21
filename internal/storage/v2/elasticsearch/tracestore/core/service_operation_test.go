// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/snapshottest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
)

func TestToUpsertItem(t *testing.T) {
	indexName := "jaeger-1995-04-21"
	const (
		legacyID      = "d82cd4c84f128f01"
		unspecifiedID = "472caea01aa9b921"
	)

	jsonSpan := &dbmodel.Span{
		OperationName: "operation",
		Process:       dbmodel.Process{ServiceName: "service"},
	}
	s := NewServiceOperationStorage(nil, zap.NewNop(), time.Hour)

	item, key, ok := s.toUpsertItem(indexName, jsonSpan)
	require.True(t, ok)
	assert.Equal(t, indexName, item.Index)
	assert.Equal(t, unspecifiedID, item.ID)
	assert.NotEqual(t, legacyID, item.ID)
	assert.Equal(t, indexName+":"+unspecifiedID, key)
	assert.IsType(t, dbmodel.Service{}, item.Body)
	body, err := json.Marshal(item.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"serviceName":"service","operationName":"operation","spanKind":""}`, string(body))

	// Still pending on a repeat: the pair is not cached until the write is confirmed
	// durable (RFC 0007 §4.3), so a failed batch would re-send it.
	_, _, ok = s.toUpsertItem(indexName, jsonSpan)
	require.True(t, ok, "must stay pending until confirmed")

	// After confirming, the pair is deduplicated.
	s.commitToCache(key)
	_, _, ok = s.toUpsertItem(indexName, jsonSpan)
	assert.False(t, ok, "must be cached after confirm")

	otherIndex := "jaeger-1995-04-22"
	otherItem, otherKey, ok := s.toUpsertItem(otherIndex, jsonSpan)
	require.True(t, ok, "the same pair must be written to a different index")
	assert.Equal(t, otherIndex, otherItem.Index)
	assert.Equal(t, unspecifiedID, otherItem.ID)
	assert.Equal(t, otherIndex+":"+unspecifiedID, otherKey)
	assert.NotEqual(t, key, otherKey)

	s.commitToCache(otherKey)
	for _, index := range []string{indexName, otherIndex} {
		_, _, ok = s.toUpsertItem(index, jsonSpan)
		assert.False(t, ok, "the pair must remain cached in %s", index)
	}
}

func TestHashCodeSeparatesServiceAndOperation(t *testing.T) {
	first := dbmodel.Service{ServiceName: "ab", OperationName: "c"}
	second := dbmodel.Service{ServiceName: "a", OperationName: "bc"}
	assert.NotEqual(t, hashCode(first), hashCode(second))
}

func TestHashCodeSeparatesSpanKind(t *testing.T) {
	base := dbmodel.Service{ServiceName: "service", OperationName: "operation"}
	server := dbmodel.Service{ServiceName: "service", OperationName: "operation", SpanKind: "server"}
	client := dbmodel.Service{ServiceName: "service", OperationName: "operation", SpanKind: "client"}
	assert.Equal(t, "88ad449e48c258dc", hashCode(server))
	assert.NotEqual(t, hashCode(base), hashCode(server))
	assert.NotEqual(t, hashCode(server), hashCode(client))
}

func TestToUpsertItemWithSpanKind(t *testing.T) {
	indexName := "jaeger-1995-04-21"
	s := NewServiceOperationStorage(nil, zap.NewNop(), time.Hour)

	spanServer := &dbmodel.Span{
		OperationName: "operation",
		Process:       dbmodel.Process{ServiceName: "service"},
		SpanKind:      "server",
	}
	spanClient := &dbmodel.Span{
		OperationName: "operation",
		Process:       dbmodel.Process{ServiceName: "service"},
		SpanKind:      "client",
	}

	serverItem, serverKey, ok := s.toUpsertItem(indexName, spanServer)
	require.True(t, ok)
	assert.Equal(t, dbmodel.Service{ServiceName: "service", OperationName: "operation", SpanKind: "server"}, serverItem.Body)
	s.commitToCache(serverKey)

	clientItem, clientKey, ok := s.toUpsertItem(indexName, spanClient)
	require.True(t, ok, "different spanKind for same service and operation must not be suppressed by cache")
	assert.Equal(t, dbmodel.Service{ServiceName: "service", OperationName: "operation", SpanKind: "client"}, clientItem.Body)
	assert.NotEqual(t, serverItem.ID, clientItem.ID)
	assert.NotEqual(t, serverKey, clientKey)
}

func TestToUpsertItemIgnoresSpanKindAttributes(t *testing.T) {
	s := NewServiceOperationStorage(nil, zap.NewNop(), time.Hour)
	span := &dbmodel.Span{
		OperationName: "operation",
		Process:       dbmodel.Process{ServiceName: "service"},
		Tags:          []dbmodel.KeyValue{{Key: model.SpanKindKey, Type: dbmodel.StringType, Value: "server"}},
	}

	const index = "jaeger-1995-04-21"
	item, key, ok := s.toUpsertItem(index, span)
	require.True(t, ok)
	assert.Equal(t, dbmodel.Service{ServiceName: "service", OperationName: "operation"}, item.Body)
	s.commitToCache(key)

	span.Tags = nil
	span.Tag = map[string]any{model.SpanKindKey: "encoded-attribute"}
	_, _, ok = s.toUpsertItem(index, span)
	assert.False(t, ok, "the same unspecified kind uses the same cache entry")
}

func TestServiceOperationBatchKeepsDistinctPairsWithSameConcatenation(t *testing.T) {
	indexName := "jaeger-1995-04-21"
	store := NewServiceOperationStorage(nil, zap.NewNop(), time.Hour)
	batch := newServiceOperationBatch(store)

	firstSpan := &dbmodel.Span{
		OperationName: "c",
		Process:       dbmodel.Process{ServiceName: "ab"},
	}
	secondSpan := &dbmodel.Span{
		OperationName: "bc",
		Process:       dbmodel.Process{ServiceName: "a"},
	}

	firstItem, ok := batch.toUpsertItem(indexName, firstSpan)
	require.True(t, ok)

	secondItem, ok := batch.toUpsertItem(indexName, secondSpan)
	require.True(t, ok)

	assert.NotEqual(t, firstItem.ID, secondItem.ID)
}

func TestServiceOperationCacheKeepsDistinctPairsWithSameConcatenation(t *testing.T) {
	indexName := "jaeger-1995-04-21"
	store := NewServiceOperationStorage(nil, zap.NewNop(), time.Hour)

	firstSpan := &dbmodel.Span{
		OperationName: "c",
		Process:       dbmodel.Process{ServiceName: "ab"},
	}
	secondSpan := &dbmodel.Span{
		OperationName: "bc",
		Process:       dbmodel.Process{ServiceName: "a"},
	}

	_, firstKey, ok := store.toUpsertItem(indexName, firstSpan)
	require.True(t, ok)
	store.commitToCache(firstKey)

	secondItem, secondKey, ok := store.toUpsertItem(indexName, secondSpan)
	require.True(t, ok)

	assert.NotEqual(t, firstKey, secondKey)
	assert.Equal(t, indexName+":"+secondItem.ID, secondKey)
}

func TestServiceOperationStorage_ClearCache(t *testing.T) {
	jsonSpan := &dbmodel.Span{
		OperationName: "operation",
		Process:       dbmodel.Process{ServiceName: "service"},
	}
	s := NewServiceOperationStorage(nil, zap.NewNop(), time.Hour)

	_, key, ok := s.toUpsertItem("jaeger-1995-04-21", jsonSpan)
	require.True(t, ok)
	s.commitToCache(key)
	_, _, ok = s.toUpsertItem("jaeger-1995-04-21", jsonSpan)
	require.False(t, ok)

	s.ClearCache()

	_, _, ok = s.toUpsertItem("jaeger-1995-04-21", jsonSpan)
	assert.True(t, ok, "the pair must be re-sent once the cache is cleared")
}

// oneBucketResponse is a search response with a single terms-aggregation bucket
// keyed "123", used to assert getServices/getOperations extract the bucket keys.
func oneBucketResponse(aggName string) *esclient.SearchResponse {
	return &esclient.SearchResponse{
		Aggregations: termsAggregations(map[string]esclient.AggregationResult{
			aggName: {Buckets: []esclient.AggregationBucket{{Key: "123", DocCount: 16}}},
		}),
	}
}

// termsAggregations builds the raw-message Aggregations a response carries from
// typed terms results, so tests can assert bucket parsing without hand-writing the
// wire JSON. Marshalling static test data cannot fail.
func termsAggregations(byName map[string]esclient.AggregationResult) esclient.Aggregations {
	aggs := esclient.Aggregations{}
	for name, result := range byName {
		raw, err := json.Marshal(result)
		if err != nil {
			panic(err)
		}
		aggs[name] = raw
	}
	return aggs
}

func TestSpanReader_GetServices(t *testing.T) {
	tests := []struct {
		name     string
		resp     *esclient.SearchResponse
		respErr  error
		expected []string
		errMsg   string
	}{
		{
			name:     "full behavior",
			resp:     oneBucketResponse(servicesAggregation),
			expected: []string{"123"},
		},
		{
			name:   "missing aggregation",
			resp:   &esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{"other": {}})},
			errMsg: "could not find aggregation of " + servicesAggregation,
		},
		{
			name:    "search error",
			respErr: errors.New("Search failure"),
			errMsg:  "search services failed: Search failure",
		},
		{
			name:   "nil response",
			errMsg: "nil search response",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				r.searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).Return(tc.resp, tc.respErr)
				services, err := r.reader.GetServices(context.Background())
				if tc.errMsg != "" {
					require.EqualError(t, err, tc.errMsg)
					assert.Nil(t, services)
				} else {
					require.NoError(t, err)
					assert.Equal(t, tc.expected, services)
				}
			})
		})
	}
}

func TestSpanReader_GetOperations(t *testing.T) {
	tests := []struct {
		name     string
		spanKind string
		resp     *esclient.SearchResponse
		respErr  error
		expected []dbmodel.Operation
		errMsg   string
	}{
		{
			name:     "full behavior",
			resp:     oneBucketResponse(operationsAggregation),
			expected: []dbmodel.Operation{{Name: "123"}},
		},
		{
			name:   "missing aggregation",
			resp:   &esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{"other": {}})},
			errMsg: "could not find aggregation of " + operationsAggregation,
		},
		{
			name:     "missing aggregation with a span kind filter",
			spanKind: "server",
			resp:     &esclient.SearchResponse{Aggregations: termsAggregations(map[string]esclient.AggregationResult{"other": {}})},
			errMsg:   "could not find aggregation of " + operationsAggregation,
		},
		{
			name:    "search error",
			respErr: errors.New("Search failure"),
			errMsg:  "search operations failed: Search failure",
		},
		{
			name:   "nil response",
			errMsg: "nil search response",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withSpanReader(t, func(r *spanReaderTest) {
				r.searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).Return(tc.resp, tc.respErr)
				operations, err := r.reader.GetOperations(
					context.Background(),
					dbmodel.OperationQueryParameters{ServiceName: "someService", SpanKind: tc.spanKind},
				)
				if tc.errMsg != "" {
					require.EqualError(t, err, tc.errMsg)
					assert.Nil(t, operations)
				} else {
					require.NoError(t, err)
					assert.Equal(t, tc.expected, operations)
				}
			})
		})
	}
}

// TestServiceOperationStorage_ReadWithoutSearcher verifies the read methods
// fail clearly (not with a nil-pointer panic) when the storage was built for
// write-only use, i.e. with a nil searcher.
func TestServiceOperationStorage_ReadWithoutSearcher(t *testing.T) {
	s := NewServiceOperationStorage(nil, zap.NewNop(), 0)

	_, err := s.getServices(context.Background(), []string{"idx"}, 10)
	require.ErrorIs(t, err, errNoSearcher)

	_, err = s.getOperations(context.Background(), []string{"idx"}, dbmodel.OperationQueryParameters{ServiceName: "svc"}, 10)
	require.ErrorIs(t, err, errNoSearcher)
}

func TestGetOperationsMixedServiceDocuments(t *testing.T) {
	// Missing kinds contribute to the operation count but do not create a kind bucket.
	var resp esclient.SearchResponse
	require.NoError(t, json.Unmarshal([]byte(`{
		"aggregations": {"distinct_operations": {"buckets": [
			{"key":"checkout","doc_count":3,"distinct_span_kinds":{"buckets":[
				{"key":"","doc_count":1},{"key":"server","doc_count":1}
			]}},
			{"key":"purchase","doc_count":2,"distinct_span_kinds":{"buckets":[
				{"key":"client","doc_count":1}
			]}},
			{"key":"legacy","doc_count":1,"distinct_span_kinds":{"buckets":[]}}
		]}}
	}`), &resp))
	ops, err := operationBuckets(&resp)
	require.NoError(t, err)
	assert.Equal(t, []dbmodel.Operation{
		{Name: "checkout"},
		{Name: "checkout", SpanKind: "server"},
		{Name: "purchase", SpanKind: "client"},
		{Name: "legacy"},
	}, ops)
}

func TestGetOperationsIncompleteSearch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		spanKind string
		status   int
		body     string
		want     string
	}{
		{
			name:   "bucket limit",
			status: http.StatusBadRequest,
			body:   `{"error":{"root_cause":[{"type":"too_many_buckets_exception"}]}}`,
			want:   "too_many_buckets_exception",
		},
		{
			name:   "partial results",
			status: http.StatusOK,
			body: `{
				"_shards":{"total":2,"successful":1,"failed":1,"failures":[{"reason":{"type":"too_many_buckets_exception"}}]},
				"aggregations":{"distinct_operations":{"buckets":[{"key":"checkout","doc_count":1}]}}
			}`,
			want: "search operations failed on 1 shard(s)",
		},
		{
			name:     "partial results with span kind filter",
			spanKind: "server",
			status:   http.StatusOK,
			body: `{
				"_shards":{"total":2,"successful":1,"failed":1,"failures":[{"reason":{"type":"too_many_buckets_exception"}}]},
				"aggregations":{"distinct_operations":{"buckets":[{"key":"checkout","doc_count":1}]}}
			}`,
			want: "search operations failed on 1 shard(s)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			rec := snapshottest.NewRecorder(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if calls > 1 {
					w.Write([]byte(`{"aggregations":{"distinct_operations":{"buckets":[{"key":"checkout","doc_count":1}]}}}`))
					return
				}
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			})
			server := httptest.NewServer(rec)
			defer server.Close()
			cfg := &config.Configuration{Servers: []string{server.URL}, Version: 8}
			client, err := esclient.NewClient(t.Context(), cfg, zap.NewNop(), nil)
			require.NoError(t, err)
			defer client.Close()

			store := NewServiceOperationStorage(esclient.SearchClient{Client: client}, zap.NewNop(), 0)
			ops, err := store.getOperations(t.Context(), []string{"idx"}, dbmodel.OperationQueryParameters{
				ServiceName: "svc",
				SpanKind:    tc.spanKind,
			}, 10000)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "too_many_buckets_exception")
			assert.Nil(t, ops)
			fixture := "testdata/get_operations_bucket_limit"
			if tc.spanKind != "" {
				fixture = "testdata/get_operations_incomplete_filtered"
			}
			rec.Assert(t, fixture)
		})
	}
}

func TestSpanReader_GetOperationsWithSpanKind(t *testing.T) {
	t.Run("unfiltered returns operations with each span kind", func(t *testing.T) {
		withSpanReader(t, func(r *spanReaderTest) {
			resp := &esclient.SearchResponse{
				Aggregations: termsAggregations(map[string]esclient.AggregationResult{
					operationsAggregation: {
						Buckets: []esclient.AggregationBucket{
							{
								Key:      "op-multi",
								DocCount: 5,
								Aggregations: termsAggregations(map[string]esclient.AggregationResult{
									spanKindsAggregation: {
										Buckets: []esclient.AggregationBucket{
											{Key: "server", DocCount: 3},
											{Key: "client", DocCount: 2},
										},
									},
								}),
							},
							{
								Key:      "op-empty",
								DocCount: 1,
								Aggregations: termsAggregations(map[string]esclient.AggregationResult{
									spanKindsAggregation: {
										Buckets: []esclient.AggregationBucket{
											{Key: "", DocCount: 1},
										},
									},
								}),
							},
						},
					},
				}),
			}
			r.searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).Return(resp, nil)

			ops, err := r.reader.GetOperations(
				context.Background(),
				dbmodel.OperationQueryParameters{ServiceName: "svc"},
			)
			require.NoError(t, err)
			assert.Equal(t, []dbmodel.Operation{
				{Name: "op-multi", SpanKind: "server"},
				{Name: "op-multi", SpanKind: "client"},
				{Name: "op-empty", SpanKind: ""},
			}, ops)
		})
	})

	t.Run("filtered by span kind queries the span kind keyword subfield", func(t *testing.T) {
		withSpanReader(t, func(r *spanReaderTest) {
			resp := oneBucketResponse(operationsAggregation)
			r.searcher.On("Search", mock.Anything, mock.Anything, mock.MatchedBy(func(req esclient.SearchRequest) bool {
				src, err := req.Query.Source()
				if err != nil {
					return false
				}
				raw, err := json.Marshal(src)
				if err != nil {
					return false
				}
				return strings.Contains(string(raw), `"serviceName":"svc"`) &&
					strings.Contains(string(raw), `"spanKind.keyword":"server"`)
			})).Return(resp, nil)

			ops, err := r.reader.GetOperations(
				context.Background(),
				dbmodel.OperationQueryParameters{ServiceName: "svc", SpanKind: "server"},
			)
			require.NoError(t, err)
			assert.Equal(t, []dbmodel.Operation{{Name: "123", SpanKind: "server"}}, ops)
		})
	})
}

func TestSpanReader_GetServicesEmptyIndex(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		r.searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).
			Return(&esclient.SearchResponse{}, nil)
		services, err := r.reader.GetServices(context.Background())
		require.NoError(t, err)
		assert.Empty(t, services)
	})
}

func TestSpanReader_GetOperationsEmptyIndex(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		r.searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).
			Return(&esclient.SearchResponse{}, nil)
		services, err := r.reader.GetOperations(
			context.Background(),
			dbmodel.OperationQueryParameters{ServiceName: "foo"},
		)
		require.NoError(t, err)
		assert.Empty(t, services)
	})
}

// TestServiceOperationRequestSnapshots freezes the exact wire format of the
// service/operation read + write path over esclient (SearchClient for reads,
// the bulk indexer for writes). Every supported version emits the same request,
// so the snapshots collapse to a single file per operation.

// dataRecorder answers each request with an empty-but-valid response for its
// endpoint (search, msearch, or bulk), so operations complete without error
// while the request is captured.
func dataRecorder() *snapshottest.Recorder {
	return snapshottest.NewRecorder(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		switch {
		case strings.HasSuffix(r.URL.Path, "_bulk"):
			w.Write([]byte(`{"took":0,"errors":false,"items":[]}`))
		case strings.HasSuffix(r.URL.Path, "_msearch"):
			w.Write([]byte(`{"responses":[{"took":0,"hits":{"total":0,"hits":[]}}]}`))
		default:
			w.Write([]byte(`{"took":0,"hits":{"total":0,"hits":[]}}`))
		}
	})
}

func TestServiceOperationRequestSnapshots(t *testing.T) {
	const (
		readIndex  = "test-jaeger-service-read"
		writeIndex = "test-jaeger-service-write-000001"
	)
	span := &dbmodel.Span{
		OperationName: "test-operation",
		Process:       dbmodel.Process{ServiceName: "test-service"},
	}

	getServices := map[es.BackendVersion]string{}
	getOperations := map[es.BackendVersion]string{}
	writeService := map[es.BackendVersion]string{}

	for _, version := range es.AllVersions {
		rec := dataRecorder()
		server := httptest.NewServer(rec)
		t.Cleanup(server.Close)

		// One real esclient over the recording server backs both the search path
		// and the bulk writer. Version is pinned so the client skips its probe. The
		// documents buffer until Close, which flushes the one bulk request we record.
		esCfg := &config.Configuration{Servers: []string{server.URL}, Version: uint(version)}
		esClient, err := esclient.NewClient(context.Background(), esCfg, zap.NewNop(), nil)
		require.NoError(t, err)
		searcher := esclient.SearchClient{Client: esClient}
		bulkWriter, err := esclient.NewBulkIndexer(esClient, esclient.BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		sos := NewServiceOperationStorage(searcher, zap.NewNop(), 0)
		ctx := context.Background()

		rec.Reset()
		_, err = sos.getServices(ctx, []string{readIndex}, 10)
		require.NoError(t, err)
		getServices[version] = rec.Marshal(t)

		rec.Reset()
		_, err = sos.getOperations(ctx, []string{readIndex}, dbmodel.OperationQueryParameters{ServiceName: "test-service"}, 10)
		require.NoError(t, err)
		getOperations[version] = rec.Marshal(t)

		rec.Reset()
		item, _, ok := sos.toUpsertItem(writeIndex, span)
		require.True(t, ok)
		bulkWriter.Add(item)
		require.NoError(t, bulkWriter.Close()) // flushes the bulk request
		writeService[version] = rec.Marshal(t)
	}

	snapshottest.AssertByVersion(t, "testdata/get_services", getServices)
	snapshottest.AssertByVersion(t, "testdata/get_operations", getOperations)
	snapshottest.AssertByVersion(t, "testdata/write_service", writeService)
}
