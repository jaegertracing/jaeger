// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package samplingstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
	"github.com/jaegertracing/jaeger/internal/storage/v1/elasticsearch/samplingstore/dbmodel"
)

// latestProbabilitiesSearchSize is how many of the newest probabilities documents
// GetLatestProbabilities reads. The index sorts timestamps at millisecond precision,
// so it reads a few and picks the newest at full precision.
const latestProbabilitiesSearchSize = 10

// probabilitiesHostnameField is set only on probabilities documents. Throughput
// documents share the sampling index and its timestamp field, so the latest
// probabilities search filters on it before limiting hits.
const probabilitiesHostnameField = "probabilitiesandqps.Hostname"

type SamplingStore struct {
	searcher    esclient.Searcher
	batchWriter esclient.BatchWriter
	logger      *zap.Logger
	maxDocCount int
	lookback    time.Duration
	rotation    indices.Rotation
	// remoteReadClusters are read only by GetLatestProbabilities. GetThroughput
	// stays on the local rotation so its hit budget and its rates stay local.
	remoteReadClusters []string
	// now holds the function returning the current time — time.Now by default, but
	// tests replace it with one returning a fixed time to freeze the timestamps
	// written by InsertThroughput and InsertProbabilitiesAndQPS.
	now func() time.Time
}

type Params struct {
	Searcher    esclient.Searcher
	BatchWriter esclient.BatchWriter
	Logger      *zap.Logger
	Lookback    time.Duration
	MaxDocCount int
	Rotation    indices.Rotation
	// RemoteReadClusters, when set, are added to the probabilities read only.
	RemoteReadClusters []string
}

func NewSamplingStore(p Params) *SamplingStore {
	return &SamplingStore{
		searcher:           p.Searcher,
		batchWriter:        p.BatchWriter,
		logger:             p.Logger,
		maxDocCount:        p.MaxDocCount,
		lookback:           p.Lookback,
		rotation:           p.Rotation,
		remoteReadClusters: p.RemoteReadClusters,
		now:                time.Now,
	}
}

func (s *SamplingStore) InsertThroughput(throughput []*model.Throughput) error {
	ts := s.now()
	indexName := s.rotation.WriteTarget(ts)
	converted := dbmodel.FromThroughputs(throughput)
	items := make([]esclient.BulkItem, 0, len(converted))
	for _, eachThroughput := range converted {
		items = append(items, esclient.BulkItem{
			Index: indexName,
			Body: &dbmodel.TimeThroughput{
				Timestamp:  ts,
				Throughput: eachThroughput,
			},
		})
	}
	// context.Background: sampling writes are not request-scoped, and the async
	// indexer this uses ignores the context anyway (see BulkIndexer.WriteBatch).
	return s.batchWriter.WriteBatch(context.Background(), items)
}

func (s *SamplingStore) GetThroughput(start, end time.Time) ([]*model.Throughput, error) {
	ctx := context.Background()
	readIndices := s.rotation.ReadTargets(start, end)
	searchResult, err := s.searcher.Search(ctx, readIndices, esclient.SearchRequest{
		Size:  s.maxDocCount,
		Query: buildTSQuery(start, end),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to search for throughputs: %w", err)
	}
	output := make([]dbmodel.TimeThroughput, len(searchResult.Hits.Hits))
	for i, hit := range searchResult.Hits.Hits {
		if err := json.Unmarshal(hit.Source, &output[i]); err != nil {
			return nil, fmt.Errorf("unmarshalling documents failed: %w", err)
		}
	}
	outThroughputs := make([]dbmodel.Throughput, len(output))
	for i, out := range output {
		outThroughputs[i] = out.Throughput
	}
	return dbmodel.ToThroughputs(outThroughputs), nil
}

func (s *SamplingStore) InsertProbabilitiesAndQPS(hostname string,
	probabilities model.ServiceOperationProbabilities,
	qps model.ServiceOperationQPS,
) error {
	ts := s.now()
	writeIndexName := s.rotation.WriteTarget(ts)
	val := dbmodel.ProbabilitiesAndQPS{
		Hostname:      hostname,
		Probabilities: probabilities,
		QPS:           qps,
	}
	return s.writeProbabilitiesAndQPS(writeIndexName, ts, val)
}

// GetLatestProbabilities returns the most recent probabilities written to any of
// the read targets in the lookback window. The targets are searched together
// rather than probed one by one: an index name cannot be checked for existence
// with a HEAD request once it carries a remote cluster prefix ("cluster:index"),
// and the local index may not have been created yet right after a rollover.
// The search is restricted to probability documents because a sampling index also
// holds throughput documents, and Size: 1 returns whichever document is newest.
func (s *SamplingStore) GetLatestProbabilities() (model.ServiceOperationProbabilities, error) {
	ctx := context.Background()
	now := s.now().UTC()
	// One search across every read target. A HEAD probe cannot resolve a
	// "cluster:index" name, so probing and then reading a single index hides a
	// newer document that lives on a remote cluster.
	rotation := s.rotation
	if len(s.remoteReadClusters) > 0 {
		rotation = indices.NewRemoteClusterRotation(rotation, s.remoteReadClusters)
	}
	readIndices := rotation.ReadTargets(now.Add(-s.lookback), now)
	searchResult, err := s.searcher.Search(ctx, readIndices, esclient.SearchRequest{
		Query: query.NewExistsQuery(probabilitiesHostnameField),
		Size:  latestProbabilitiesSearchSize,
		// unmapped_type keeps a new, still empty index (no timestamp mapping yet)
		// from failing the search.
		Sort: []esclient.SortOrder{{
			Field:        "timestamp",
			Order:        query.Descending,
			UnmappedType: "date",
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to search for Latest Probabilities: %w", err)
	}
	if len(searchResult.Hits.Hits) == 0 {
		return nil, nil
	}

	// The index only sorts at millisecond precision, so several documents can
	// share the top slot. Pick the newest at full precision rather than trusting
	// hit order, which is also why the search reads more than one document.
	var latestProbabilities dbmodel.TimeProbabilitiesAndQPS
	latestTime := time.Time{}
	for _, hit := range searchResult.Hits.Hits {
		var data dbmodel.TimeProbabilitiesAndQPS
		if err := json.Unmarshal(hit.Source, &data); err != nil {
			return nil, fmt.Errorf("unmarshalling documents failed: %w", err)
		}
		if data.Timestamp.After(latestTime) {
			latestTime = data.Timestamp
			latestProbabilities = data
		}
	}
	return latestProbabilities.ProbabilitiesAndQPS.Probabilities, nil
}

func (s *SamplingStore) writeProbabilitiesAndQPS(indexName string, ts time.Time, pandqps dbmodel.ProbabilitiesAndQPS) error {
	// context.Background: see InsertThroughput.
	return s.batchWriter.WriteBatch(context.Background(), []esclient.BulkItem{{
		Index: indexName,
		Body: &dbmodel.TimeProbabilitiesAndQPS{
			Timestamp:           ts,
			ProbabilitiesAndQPS: pandqps,
		},
	}})
}

func buildTSQuery(start, end time.Time) query.Query {
	return query.NewRangeQuery("timestamp").Gte(start).Lte(end)
}
