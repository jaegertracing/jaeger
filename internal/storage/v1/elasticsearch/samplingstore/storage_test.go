// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package samplingstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	esclientmocks "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/snapshottest"
	samplemodel "github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
	"github.com/jaegertracing/jaeger/internal/storage/v1/elasticsearch/samplingstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

const defaultMaxDocCount = 10_000

// hitsResponse builds an owned SearchResponse whose hits carry the given raw
// _source JSON documents, so the read-path parsing can be exercised without a
// live backend.
func hitsResponse(sources ...string) *esclient.SearchResponse {
	hits := make([]esclient.SearchHit, len(sources))
	for i, src := range sources {
		hits[i] = esclient.SearchHit{Source: json.RawMessage(src)}
	}
	return &esclient.SearchResponse{Hits: esclient.HitsResult{Hits: hits}}
}

func dailyRotation() indices.Rotation {
	return indices.NewPeriodicRotation(
		config.SamplingIndexName,
		"2006-01-02",
		config.RolloverFrequencyDuration("day"),
	)
}

func TestInsertThroughput(t *testing.T) {
	batchWriter := esclientmocks.NewBatchWriter(t)
	var added []esclient.BulkItem
	batchWriter.On("WriteBatch", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		added = append(added, args.Get(1).([]esclient.BulkItem)...)
	}).Return(nil)

	fixedTime := time.Date(2024, 2, 8, 12, 0, 0, 0, time.UTC)
	store := NewSamplingStore(Params{
		BatchWriter: batchWriter,
		Logger:      zap.NewNop(),
		MaxDocCount: defaultMaxDocCount,
		Rotation:    dailyRotation(),
	})
	store.now = func() time.Time { return fixedTime }

	throughputs := []*samplemodel.Throughput{
		{Service: "my-svc", Operation: "op"},
		{Service: "our-svc", Operation: "op2"},
	}
	require.NoError(t, store.InsertThroughput(throughputs))

	indexName := "jaeger-sampling-2024-02-08"
	require.Len(t, added, 2)
	assert.Equal(t, indexName, added[0].Index)
	body := added[0].Body.(*dbmodel.TimeThroughput)
	assert.Equal(t, fixedTime, body.Timestamp)
	assert.Equal(t, "my-svc", body.Throughput.Service)
}

func TestInsertProbabilitiesAndQPS(t *testing.T) {
	batchWriter := esclientmocks.NewBatchWriter(t)
	var added []esclient.BulkItem
	batchWriter.On("WriteBatch", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		added = append(added, args.Get(1).([]esclient.BulkItem)...)
	}).Return(nil)

	fixedTime := time.Date(2024, 2, 8, 12, 0, 0, 0, time.UTC)
	store := NewSamplingStore(Params{
		BatchWriter: batchWriter,
		Logger:      zap.NewNop(),
		MaxDocCount: defaultMaxDocCount,
		Rotation:    dailyRotation(),
	})
	store.now = func() time.Time { return fixedTime }

	require.NoError(t, store.InsertProbabilitiesAndQPS(
		"dell11eg843d",
		samplemodel.ServiceOperationProbabilities{"new-srv": {"op": 0.1}},
		samplemodel.ServiceOperationQPS{"new-srv": {"op": 4}},
	))

	indexName := "jaeger-sampling-2024-02-08"
	require.Len(t, added, 1)
	assert.Equal(t, indexName, added[0].Index)
	body := added[0].Body.(*dbmodel.TimeProbabilitiesAndQPS)
	assert.Equal(t, fixedTime, body.Timestamp)
	assert.Equal(t, "dell11eg843d", body.ProbabilitiesAndQPS.Hostname)
}

func TestGetThroughput(t *testing.T) {
	goodThroughputs := `{
			"timestamp": "2024-02-08T12:00:00Z",
			"throughputs": {
					"Service": "my-svc",
					"Operation": "op",
					"Count": 10
			}
	}`
	tests := []struct {
		name           string
		searchResult   *esclient.SearchResponse
		searchError    error
		expectedError  string
		expectedOutput []*samplemodel.Throughput
	}{
		{
			name:         "good throughputs",
			searchResult: hitsResponse(goodThroughputs),
			expectedOutput: []*samplemodel.Throughput{
				{Service: "my-svc", Operation: "op", Count: 10},
			},
		},
		{
			name:          "bad throughputs",
			searchResult:  hitsResponse(`badJson{hello}world`),
			expectedError: "unmarshalling documents failed: invalid character 'b' looking for beginning of value",
		},
		{
			name:          "search fails",
			searchError:   errors.New("search failure"),
			expectedError: "failed to search for throughputs: search failure",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			searcher := esclientmocks.NewSearcher(t)
			searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).
				Return(test.searchResult, test.searchError)
			store := NewSamplingStore(Params{
				Searcher:    searcher,
				Logger:      zap.NewNop(),
				MaxDocCount: 1000,
				Rotation:    dailyRotation(),
			})

			actual, err := store.GetThroughput(time.Now().Add(-time.Minute), time.Now())
			if test.expectedError != "" {
				require.EqualError(t, err, test.expectedError)
				assert.Nil(t, actual)
			} else {
				require.NoError(t, err)
				assert.Equal(t, test.expectedOutput, actual)
			}
		})
	}
}

func TestGetLatestProbabilities(t *testing.T) {
	goodProbabilities := `{
		"timestamp": "2024-02-08T12:00:00Z",
		"probabilitiesandqps": {
			"Hostname": "dell11eg843d",
			"Probabilities": {
				"new-srv": {"op": 0.1}
			},
			"QPS": {
				"new-srv": {"op": 4}
			}
		}
	}`
	tests := []struct {
		name           string
		searchResult   *esclient.SearchResponse
		searchError    error
		expectedOutput samplemodel.ServiceOperationProbabilities
		expectedError  string
	}{
		{
			name:         "good probabilities",
			searchResult: hitsResponse(goodProbabilities),
			expectedOutput: samplemodel.ServiceOperationProbabilities{
				"new-srv": {"op": 0.1},
			},
		},
		{
			name:         "empty result",
			searchResult: hitsResponse(),
		},
		{
			name:          "bad probabilities",
			searchResult:  hitsResponse(`badJson{hello}world`),
			expectedError: "unmarshalling documents failed: invalid character 'b' looking for beginning of value",
		},
		{
			name:          "search fail",
			searchError:   errors.New("search failure"),
			expectedError: "failed to search for Latest Probabilities: search failure",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			searcher := esclientmocks.NewSearcher(t)
			searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).
				Return(test.searchResult, test.searchError)
			store := NewSamplingStore(Params{
				Searcher:    searcher,
				Logger:      zap.NewNop(),
				MaxDocCount: 1000,
				Lookback:    72 * time.Hour,
				Rotation:    indices.NewAliasedRotation("jaeger-sampling-write", "jaeger-sampling-read"),
			})

			actual, err := store.GetLatestProbabilities()
			if test.expectedError != "" {
				require.EqualError(t, err, test.expectedError)
				assert.Nil(t, actual)
			} else {
				require.NoError(t, err)
				assert.Equal(t, test.expectedOutput, actual)
			}
		})
	}
}

// TestGetLatestProbabilitiesSearchesEveryReadTarget pins the review points.
// The read is one search across every rotation target rather than a HEAD probe
// followed by a single-index search, so a newer document held by a remote
// cluster is visible even though the local index exists.
func TestGetLatestProbabilitiesSearchesEveryReadTarget(t *testing.T) {
	now := time.Date(2024, 2, 8, 12, 0, 0, 0, time.UTC)
	rotation := dailyRotation()

	var gotIndices []string
	var gotRequest esclient.SearchRequest
	searcher := esclientmocks.NewSearcher(t)
	searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			gotIndices = args.Get(1).([]string)
			gotRequest = args.Get(2).(esclient.SearchRequest)
		}).
		Return(hitsResponse(`{"timestamp":"2024-02-07T00:00:00Z","probabilitiesandqps":{"Hostname":"h","Probabilities":{"svc":{"op":0.5}}}}`), nil)

	store := NewSamplingStore(Params{
		Searcher:           searcher,
		Logger:             zap.NewNop(),
		Lookback:           24 * time.Hour,
		Rotation:           rotation,
		RemoteReadClusters: []string{"cluster_one", "cluster_two"},
	})
	store.now = func() time.Time { return now }

	actual, err := store.GetLatestProbabilities()
	require.NoError(t, err)
	assert.Equal(t, samplemodel.ServiceOperationProbabilities{"svc": {"op": 0.5}}, actual)

	// The 24h lookback spans two daily indices, each read locally and from both
	// remote clusters; the local target is listed first, which is exactly the
	// case that used to hide a newer remote document.
	require.Len(t, gotIndices, 6)
	assert.Equal(t, "jaeger-sampling-2024-02-08", gotIndices[0])
	assert.Contains(t, gotIndices, "cluster_one:jaeger-sampling-2024-02-08")
	assert.Contains(t, gotIndices, "cluster_two:jaeger-sampling-2024-02-07")

	// A sampling index holds throughput documents too, so the newest hit has to be
	// drawn only from probability documents.
	require.NotNil(t, gotRequest.Query)
	src, err := gotRequest.Query.Source()
	require.NoError(t, err)
	assert.Contains(t, fmt.Sprint(src), "probabilitiesandqps.Hostname")

	assert.Equal(t, latestProbabilitiesSearchSize, gotRequest.Size)
	require.Len(t, gotRequest.Sort, 1)
	assert.Equal(t, "timestamp", gotRequest.Sort[0].Field)
	assert.Equal(t, query.Descending, gotRequest.Sort[0].Order)
	assert.Equal(t, "date", gotRequest.Sort[0].UnmappedType)
}

// TestGetLatestProbabilitiesRequestsNewestDocument keeps the millisecond tie-break
// covered: the sort can return same-millisecond documents in either order, so the
// store picks the newest at full precision rather than trusting hit order.
func TestGetLatestProbabilitiesRequestsNewestDocument(t *testing.T) {
	searcher := esclientmocks.NewSearcher(t)
	searcher.On("Search", mock.Anything, []string{"jaeger-sampling-read"}, esclient.SearchRequest{
		Query: query.NewExistsQuery(probabilitiesHostnameField),
		Size:  latestProbabilitiesSearchSize,
		Sort:  []esclient.SortOrder{{Field: "timestamp", Order: query.Descending, UnmappedType: "date"}},
	}).Return(hitsResponse(
		`{
		"timestamp": "2024-02-08T12:00:00.000100Z",
		"probabilitiesandqps": {"Probabilities": {"old-srv": {"op": 0.5}}}
	}`,
		`{
		"timestamp": "2024-02-08T12:00:00.000200Z",
		"probabilitiesandqps": {"Probabilities": {"new-srv": {"op": 0.1}}}
	}`), nil)
	store := NewSamplingStore(Params{
		Searcher:    searcher,
		Logger:      zap.NewNop(),
		MaxDocCount: 1000,
		Lookback:    72 * time.Hour,
		Rotation:    indices.NewAliasedRotation("jaeger-sampling-write", "jaeger-sampling-read"),
	})

	actual, err := store.GetLatestProbabilities()
	require.NoError(t, err)
	assert.Equal(t, samplemodel.ServiceOperationProbabilities{"new-srv": {"op": 0.1}}, actual)
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}

// samplingRecorder answers a HEAD index-exists check with 200 (so the index
// resolves), searches with an empty result, and _bulk writes with an empty item
// list, capturing each request.
func samplingRecorder() *snapshottest.Recorder {
	return snapshottest.NewRecorder(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if strings.HasSuffix(r.URL.Path, "_bulk") {
			w.Write([]byte(`{"took":0,"errors":false,"items":[]}`))
			return
		}
		w.Write([]byte(`{"took":0,"hits":{"total":0,"hits":[]}}`))
	})
}

// TestSamplingStoreRequestSnapshots freezes the wire format of the sampling
// read and write paths over esclient: get_throughput (a _search with a timestamp
// range), get_latest_probabilities (an index-exists HEAD followed by a _search),
// and the two bulk writes. A fixed clock (injected through the now field) stamps
// the write bodies so they are deterministic.
func TestSamplingStoreRequestSnapshots(t *testing.T) {
	start := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(time.Hour)
	writeTime := time.Date(2024, 2, 8, 12, 0, 0, 0, time.UTC)

	getThroughput := map[es.BackendVersion]string{}
	getLatestProbabilities := map[es.BackendVersion]string{}
	writeThroughput := map[es.BackendVersion]string{}
	writeProbabilities := map[es.BackendVersion]string{}

	for _, version := range es.AllVersions {
		rec := samplingRecorder()
		server := httptest.NewServer(rec)
		t.Cleanup(server.Close)

		// One real esclient over the recording server backs the search, the bulk
		// writer, and the index-exists check. Version is pinned so the client skips
		// its probe; written documents buffer until Close flushes the bulk request.
		esCfg := &config.Configuration{Servers: []string{server.URL}, Version: uint(version)}
		esClient, err := esclient.NewClient(context.Background(), esCfg, zap.NewNop(), nil)
		require.NoError(t, err)
		store := NewSamplingStore(Params{
			Searcher:    esclient.SearchClient{Client: esClient},
			Logger:      zap.NewNop(),
			MaxDocCount: 1000,
			Lookback:    72 * time.Hour,
			Rotation:    indices.NewAliasedRotation("jaeger-sampling-write", "jaeger-sampling-read"),
		})
		store.now = func() time.Time { return writeTime }

		rec.Reset()
		_, err = store.GetThroughput(start, end)
		require.NoError(t, err)
		getThroughput[version] = rec.Marshal(t)

		rec.Reset()
		_, err = store.GetLatestProbabilities()
		require.NoError(t, err)
		getLatestProbabilities[version] = rec.Marshal(t)

		writeThroughput[version] = captureBulkWrite(t, esClient, rec, store, func() {
			require.NoError(t, store.InsertThroughput([]*samplemodel.Throughput{
				{Service: "my-svc", Operation: "op", Count: 10},
			}))
		})
		writeProbabilities[version] = captureBulkWrite(t, esClient, rec, store, func() {
			require.NoError(t, store.InsertProbabilitiesAndQPS(
				"dell11eg843d",
				samplemodel.ServiceOperationProbabilities{"new-srv": {"op": 0.1}},
				samplemodel.ServiceOperationQPS{"new-srv": {"op": 4}},
			))
		})
	}

	snapshottest.AssertByVersion(t, "testdata/get_throughput", getThroughput)
	snapshottest.AssertByVersion(t, "testdata/get_latest_probabilities", getLatestProbabilities)
	snapshottest.AssertByVersion(t, "testdata/write_throughput", writeThroughput)
	snapshottest.AssertByVersion(t, "testdata/write_probabilities", writeProbabilities)
}

// captureBulkWrite gives the store a fresh bulk indexer, runs write, then closes
// the indexer to flush the single bulk request the recorder captures. A new
// indexer per write keeps each write's request in its own snapshot.
func captureBulkWrite(t *testing.T, client *esclient.Client, rec *snapshottest.Recorder, store *SamplingStore, write func()) string {
	bulkWriter, err := esclient.NewBulkIndexer(client, esclient.BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	store.batchWriter = bulkWriter
	rec.Reset()
	write()
	require.NoError(t, bulkWriter.Close())
	return rec.Marshal(t)
}

// TestGetThroughputStaysLocal pins the split between the two reads. With the
// opt-in clusters configured, the throughput read still touches only local
// indices, so its single MaxDocCount budget is not shared across clusters and
// foreign rates cannot enter the snapshot the leader saves.
func TestGetThroughputStaysLocal(t *testing.T) {
	now := time.Date(2024, 2, 8, 12, 0, 0, 0, time.UTC)
	var gotIndices []string
	searcher := esclientmocks.NewSearcher(t)
	searcher.On("Search", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { gotIndices = args.Get(1).([]string) }).
		Return(hitsResponse(), nil)

	store := NewSamplingStore(Params{
		Searcher:           searcher,
		Logger:             zap.NewNop(),
		MaxDocCount:        1000,
		Rotation:           dailyRotation(),
		RemoteReadClusters: []string{"cluster_one", "cluster_two"},
	})
	store.now = func() time.Time { return now }

	_, err := store.GetThroughput(now.Add(-time.Hour), now)
	require.NoError(t, err)
	require.NotEmpty(t, gotIndices)
	for _, index := range gotIndices {
		assert.NotContains(t, index, ":", "throughput read must stay local, got %q", index)
	}
}
