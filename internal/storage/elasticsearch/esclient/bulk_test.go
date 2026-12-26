// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package esclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elastic/go-elasticsearch/v9/esutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/snapshottest"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore/spanstoremetrics"
)

// bulkServer records requests and answers each with the response chosen by
// respond. It returns the Recorder (for captured requests) and the URL.
func bulkServer(t *testing.T, respond func(w http.ResponseWriter)) (*snapshottest.Recorder, string) {
	rec := snapshottest.NewRecorder(func(w http.ResponseWriter, _ *http.Request) { respond(w) })
	server := httptest.NewServer(rec)
	t.Cleanup(server.Close)
	return rec, server.URL
}

func okBulk(w http.ResponseWriter) {
	w.Write([]byte(`{"took":1,"errors":false,"items":[{"index":{"status":201}}]}`))
}

func TestBulkIndexerWritesNDJSON(t *testing.T) {
	rec, url := bulkServer(t, okBulk)
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	b.Add(BulkItem{Index: "jaeger-span-000001", ID: "abc", Body: map[string]any{"traceID": "1"}})
	require.NoError(t, b.Close())

	reqs := rec.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, http.MethodPost, reqs[0].Method)
	assert.Contains(t, reqs[0].Path, "_bulk")
	body := string(reqs[0].Body)
	assert.Contains(t, body, `"_index":"jaeger-span-000001"`)
	assert.Contains(t, body, `"_id":"abc"`)
	assert.Contains(t, body, `"traceID":"1"`)
}

func TestBulkIndexerWriteBatch(t *testing.T) {
	rec, url := bulkServer(t, okBulk)
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	// WriteBatch enqueues every item (fire-and-forget) and returns nil.
	require.NoError(t, b.WriteBatch(context.Background(), []BulkItem{
		{Index: "idx", ID: "a", Body: map[string]any{"n": 1}},
		{Index: "idx", ID: "b", Body: map[string]any{"n": 2}},
	}))
	require.NoError(t, b.Close())
	require.Len(t, rec.Requests(), 1)
	body := string(rec.Requests()[0].Body)
	assert.Contains(t, body, `"_id":"a"`)
	assert.Contains(t, body, `"_id":"b"`)
}

func TestBulkIndexerRawMessageBodyPassthrough(t *testing.T) {
	rec, url := bulkServer(t, okBulk)
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	// A pre-encoded body is written to the bulk request verbatim — not re-marshaled
	// (which would base64-encode the []byte or reorder), so the span hot path can
	// marshal once and reuse the bytes.
	b.Add(BulkItem{Index: "idx", ID: "x", Body: json.RawMessage(`{"traceID":"1","n":2}`)})
	require.NoError(t, b.Close())
	reqs := rec.Requests()
	require.Len(t, reqs, 1)
	assert.Contains(t, string(reqs[0].Body), `{"traceID":"1","n":2}`)
}

func TestBulkIndexerCreateOpType(t *testing.T) {
	rec, url := bulkServer(t, okBulk)
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	b.Add(BulkItem{Index: "jaeger.spans", OpType: es.WriteOpCreate, Body: map[string]any{"a": 1}})
	require.NoError(t, b.Close())
	require.Len(t, rec.Requests(), 1)
	assert.Contains(t, string(rec.Requests()[0].Body), `"create":`)
}

func TestBulkIndexerEncodeErrorDropped(t *testing.T) {
	rec, url := bulkServer(t, okBulk)
	core, logs := observer.New(zap.ErrorLevel)
	mf := metricstest.NewFactory(time.Second)
	defer mf.Stop()
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, mf, zap.New(core))
	require.NoError(t, err)
	b.Add(BulkItem{Index: "idx", Body: make(chan int)}) // unmarshalable
	require.NoError(t, b.Close())
	assert.Empty(t, rec.Requests(), "an unencodable document is never sent")
	assert.Positive(t, logs.FilterMessageSnippet("failed to encode").Len())
	mf.AssertCounterMetrics(t, metricstest.ExpectedMetric{Name: "bulk_index.errors", Value: 1})
}

func TestBulkIndexerSuccessMetrics(t *testing.T) {
	rec, url := bulkServer(t, okBulk)
	mf := metricstest.NewFactory(time.Second)
	defer mf.Stop()
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, mf, zap.NewNop())
	require.NoError(t, err)
	b.Add(BulkItem{Index: "idx", Body: map[string]any{"a": 1}})
	require.NoError(t, b.Close())
	mf.AssertCounterMetrics(
		t,
		metricstest.ExpectedMetric{Name: "bulk_index.inserts", Value: 1},
		metricstest.ExpectedMetric{Name: "bulk_index.errors", Value: 0},
	)
	_, gauges := mf.Snapshot()
	assert.True(t, hasTimer(gauges, "bulk_index.latency-ok"), "successful flush records latency-ok: %v", gauges)
	assert.False(t, hasTimer(gauges, "bulk_index.latency-err"), "successful flush must not record latency-err: %v", gauges)
	// The flush records the size of the _bulk body the server received.
	require.Len(t, rec.Requests(), 1)
	assertRequestBytes(t, mf, len(rec.Requests()[0].Body))
}

// TestBulkIndexerRecordsRequestBytes drives the real esutil → esapi → Perform
// chain and proves that http.NewRequest sets ContentLength on it: the recorded
// value equals the length of the _bulk body the server received for a multi-item
// flush, not merely a positive number.
func TestBulkIndexerRecordsRequestBytes(t *testing.T) {
	rec, url := bulkServer(t, func(w http.ResponseWriter) {
		w.Write([]byte(`{"took":1,"errors":false,"items":[{"index":{"status":201}},{"index":{"status":201}},{"index":{"status":201}}]}`))
	})
	mf := metricstest.NewFactory(time.Second)
	defer mf.Stop()
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, mf, zap.NewNop())
	require.NoError(t, err)
	for i := range 3 {
		b.Add(BulkItem{Index: "idx", ID: strconv.Itoa(i), Body: map[string]any{"payload": strings.Repeat("x", 100*(i+1))}})
	}
	require.NoError(t, b.Close())

	reqs := rec.Requests()
	require.Len(t, reqs, 1, "all items flush in one _bulk request")
	assert.Equal(t, 3, strings.Count(string(reqs[0].Body), `"_index":"idx"`))
	assertRequestBytes(t, mf, len(reqs[0].Body))
}

func TestBulkIndexerFlushError(t *testing.T) {
	// A whole-request failure (non-2xx on _bulk) surfaces via esutil's OnError and,
	// because esutil also fans the flush error out to every item's OnFailure, still
	// increments attempts+errors (not silently swallowed) and records the flush
	// latency under latency-err rather than latency-ok.
	_, url := bulkServer(t, func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) })
	mf := metricstest.NewFactory(time.Second)
	defer mf.Stop()
	core, logs := observer.New(zap.ErrorLevel)
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, mf, zap.New(core))
	require.NoError(t, err)
	b.Add(BulkItem{Index: "idx", Body: map[string]any{"a": 1}})
	require.NoError(t, b.Close())
	assert.Positive(t, logs.FilterMessageSnippet("bulk indexer error").Len())
	mf.AssertCounterMetrics(
		t,
		metricstest.ExpectedMetric{Name: "bulk_index.inserts", Value: 0},
		metricstest.ExpectedMetric{Name: "bulk_index.errors", Value: 1},
	)
	_, gauges := mf.Snapshot()
	assert.True(t, hasTimer(gauges, "bulk_index.latency-err"), "failed flush records latency-err: %v", gauges)
	assert.False(t, hasTimer(gauges, "bulk_index.latency-ok"), "failed flush must not record latency-ok: %v", gauges)
}

// hasTimer reports whether the snapshot holds any percentile gauge for the named
// timer (metricstest emits timers as <name>.P50/P90/... gauges).
func hasTimer(gauges map[string]int64, name string) bool {
	for k := range gauges {
		if strings.HasPrefix(k, name+".") {
			return true
		}
	}
	return false
}

func TestBulkIndexerHonorsWorkerCount(t *testing.T) {
	_, url := bulkServer(t, okBulk)
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{Workers: 3}, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	b.Add(BulkItem{Index: "idx", Body: map[string]any{"a": 1}})
	require.NoError(t, b.Close())
}

// TestBulkIndexerFlushCallbacksWithoutState drives the flush callbacks with a
// bare context (no flush state stamped by onFlushStart) to exercise the
// defensive branches esutil never triggers itself: onFlushError just logs and
// onFlushEnd records no latency.
func TestBulkIndexerFlushCallbacksWithoutState(t *testing.T) {
	mf := metricstest.NewFactory(time.Second)
	defer mf.Stop()
	core, logs := observer.New(zap.ErrorLevel)
	b := &BulkIndexer{
		metrics: spanstoremetrics.NewWriter(mf, "bulk_index"),
		logger:  zap.New(core),
	}

	b.onFlushError(context.Background(), errors.New("boom"))
	b.onFlushEnd(context.Background())

	assert.Positive(t, logs.FilterMessageSnippet("bulk indexer error").Len())
	_, gauges := mf.Snapshot()
	assert.False(t, hasTimer(gauges, "bulk_index.latency-ok"))
	assert.False(t, hasTimer(gauges, "bulk_index.latency-err"))
}

// stubBulkIndexer is an esutil.BulkIndexer whose Add returns a fixed error, used
// to drive BulkIndexer.Add's enqueue-error branch (which real esutil never hits
// with our background context and *bytes.Reader body).
type stubBulkIndexer struct{ addErr error }

func (s stubBulkIndexer) Add(context.Context, esutil.BulkIndexerItem) error { return s.addErr }
func (stubBulkIndexer) Close(context.Context) error                         { return nil }
func (stubBulkIndexer) Flush(context.Context) error                         { return nil }
func (stubBulkIndexer) Stats() esutil.BulkIndexerStats                      { return esutil.BulkIndexerStats{} }

// TestBulkIndexerEnqueueError covers Add's enqueue-error branch: a document that
// esutil refuses (here via a stub) is counted as a failed attempt and logged.
func TestBulkIndexerEnqueueError(t *testing.T) {
	mf := metricstest.NewFactory(time.Second)
	defer mf.Stop()
	core, logs := observer.New(zap.ErrorLevel)
	b := &BulkIndexer{
		bi:      stubBulkIndexer{addErr: errors.New("queue full")},
		metrics: spanstoremetrics.NewWriter(mf, "bulk_index"),
		logger:  zap.New(core),
	}

	b.Add(BulkItem{Index: "idx", Body: map[string]any{"a": 1}})

	mf.AssertCounterMetrics(
		t,
		metricstest.ExpectedMetric{Name: "bulk_index.attempts", Value: 1},
		metricstest.ExpectedMetric{Name: "bulk_index.errors", Value: 1},
	)
	assert.Positive(t, logs.FilterMessageSnippet("failed to enqueue").Len())
}

// TestBulkIndexerConstructorError covers NewBulkIndexer's error return by making
// the overridden esutil constructor fail (real esutil only errors on a nil Client).
func TestBulkIndexerConstructorError(t *testing.T) {
	orig := newESUtilBulkIndexer
	defer func() { newESUtilBulkIndexer = orig }()
	newESUtilBulkIndexer = func(esutil.BulkIndexerConfig) (esutil.BulkIndexer, error) {
		return nil, errors.New("bad config")
	}
	_, err := NewBulkIndexer(makeClient(t, "http://localhost:9200", "", "", es.ElasticV7), BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
	require.ErrorContains(t, err, "bad config")
}

func TestBulkIndexerFailureMetrics(t *testing.T) {
	_, url := bulkServer(t, func(w http.ResponseWriter) {
		w.Write([]byte(`{"took":1,"errors":true,"items":[{"index":{"status":400,"error":{"type":"mapper_parsing_exception"}}}]}`))
	})
	mf := metricstest.NewFactory(time.Second)
	defer mf.Stop()
	core, logs := observer.New(zap.ErrorLevel)
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, mf, zap.New(core))
	require.NoError(t, err)
	b.Add(BulkItem{Index: "idx", Body: map[string]any{"a": 1}})
	require.NoError(t, b.Close())
	mf.AssertCounterMetrics(
		t,
		metricstest.ExpectedMetric{Name: "bulk_index.inserts", Value: 0},
		metricstest.ExpectedMetric{Name: "bulk_index.errors", Value: 1},
	)
	assert.Positive(t, logs.FilterMessageSnippet("part of bulk request failed").Len())
}

// TestBulkIndexerLogsItemRejectionReason asserts that a per-item rejection logs
// the type, reason and caused_by the backend returned for that item. esutil
// passes a nil error for such an item, so without these fields the log would
// carry only the status, which does not say why the document was rejected.
func TestBulkIndexerLogsItemRejectionReason(t *testing.T) {
	longReason := strings.Repeat("r", maxErrorPayloadBytes+10)
	tests := []struct {
		name     string
		item     string
		expected map[string]any
	}{
		{
			name: "type, reason and caused_by",
			item: `{"status":429,"error":{"type":"cluster_block_exception",` +
				`"reason":"index [idx] blocked by: [TOO_MANY_REQUESTS/12/disk usage exceeded flood-stage watermark]",` +
				`"caused_by":{"type":"disk_watermark_exception","reason":"disk full"}}}`,
			expected: map[string]any{
				"index":            "idx",
				"status":           int64(http.StatusTooManyRequests),
				"error_type":       "cluster_block_exception",
				"error_reason":     "index [idx] blocked by: [TOO_MANY_REQUESTS/12/disk usage exceeded flood-stage watermark]",
				"caused_by_type":   "disk_watermark_exception",
				"caused_by_reason": "disk full",
			},
		},
		{
			name: "empty parts are omitted",
			item: `{"status":400,"error":{"type":"mapper_parsing_exception","reason":"failed to parse field [duration]"}}`,
			expected: map[string]any{
				"index":        "idx",
				"status":       int64(http.StatusBadRequest),
				"error_type":   "mapper_parsing_exception",
				"error_reason": "failed to parse field [duration]",
			},
		},
		{
			name: "long reason is truncated",
			item: `{"status":400,"error":{"type":"illegal_argument_exception","reason":"` + longReason + `"}}`,
			expected: map[string]any{
				"index":        "idx",
				"status":       int64(http.StatusBadRequest),
				"error_type":   "illegal_argument_exception",
				"error_reason": longReason[:maxErrorPayloadBytes] + "…",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, url := bulkServer(t, func(w http.ResponseWriter) {
				w.Write([]byte(`{"took":1,"errors":true,"items":[{"index":` + test.item + `}]}`))
			})
			core, logs := observer.New(zap.ErrorLevel)
			b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, metrics.NullFactory, zap.New(core))
			require.NoError(t, err)
			b.Add(BulkItem{Index: "idx", Body: map[string]any{"a": 1}})
			require.NoError(t, b.Close())

			entries := logs.FilterMessageSnippet("part of bulk request failed").All()
			require.Len(t, entries, 1)
			assert.Equal(t, test.expected, entries[0].ContextMap())
		})
	}
}

// TestBulkIndexerConflictIsIdempotent asserts a 409 version_conflict (op_type:
// create against a deterministic _id already present) is counted as a successful
// idempotent write, not an error — RFC 0007 §4.7.
func TestBulkIndexerConflictIsIdempotent(t *testing.T) {
	_, url := bulkServer(t, func(w http.ResponseWriter) {
		w.Write([]byte(`{"took":1,"errors":true,"items":[{"create":{"status":409,"error":{"type":"version_conflict_engine_exception"}}}]}`))
	})
	mf := metricstest.NewFactory(time.Second)
	defer mf.Stop()
	core, logs := observer.New(zap.ErrorLevel)
	b, err := NewBulkIndexer(makeClient(t, url, "", "", es.ElasticV7), BulkIndexerConfig{}, mf, zap.New(core))
	require.NoError(t, err)
	b.Add(BulkItem{Index: "jaeger.spans", ID: "dup", OpType: es.WriteOpCreate, Body: map[string]any{"a": 1}})
	require.NoError(t, b.Close())
	mf.AssertCounterMetrics(
		t,
		metricstest.ExpectedMetric{Name: "bulk_index.inserts", Value: 1},
		metricstest.ExpectedMetric{Name: "bulk_index.errors", Value: 0},
	)
	assert.Zero(t, logs.FilterMessageSnippet("part of bulk request failed").Len(), "a benign 409 must not log an error")
}
