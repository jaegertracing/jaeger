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

type SamplingStore struct {
	searcher    esclient.Searcher
	batchWriter esclient.BatchWriter
	logger      *zap.Logger
	maxDocCount int
	lookback    time.Duration
	rotation    indices.Rotation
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
}

func NewSamplingStore(p Params) *SamplingStore {
	return &SamplingStore{
		searcher:    p.Searcher,
		batchWriter: p.BatchWriter,
		logger:      p.Logger,
		maxDocCount: p.MaxDocCount,
		lookback:    p.Lookback,
		rotation:    p.Rotation,
		now:         time.Now,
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
	readIndices := s.rotation.ReadTargets(now.Add(-s.lookback), now)
	searchResult, err := s.searcher.Search(ctx, readIndices, esclient.SearchRequest{
		Size:  1,
		Query: query.NewExistsQuery("probabilitiesandqps.Hostname"),
		// Newest document wins across all clusters. unmapped_type keeps the search
		// valid on an index whose dynamic mapping has no timestamp field yet, which
		// is the state of a freshly rolled-over index before its first write.
		Sort: []esclient.SortOrder{{
			Field:        "timestamp",
			Order:        query.Descending,
			UnmappedType: esclient.UnmappedTypeDate,
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to search for Latest Probabilities: %w", err)
	}
	if len(searchResult.Hits.Hits) == 0 {
		return nil, nil
	}

	var latest dbmodel.TimeProbabilitiesAndQPS
	if err := json.Unmarshal(searchResult.Hits.Hits[0].Source, &latest); err != nil {
		return nil, fmt.Errorf("unmarshalling documents failed: %w", err)
	}
	return latest.ProbabilitiesAndQPS.Probabilities, nil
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
