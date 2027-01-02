// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"

	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/metrics"
	esstorage "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	esv2 "github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

const (
	host               = "0.0.0.0"
	queryPort          = "9200"
	queryHostPort      = host + ":" + queryPort
	queryURL           = "http://" + queryHostPort
	indexPrefix        = "integration-test"
	indexDateLayout    = "2006-01-02"
	tagKeyDeDotChar    = "@"
	maxSpanAge         = time.Hour * 72
	defaultMaxDocCount = 10_000
	archiveAliasSuffix = "archive"
)

type ESStorageIntegration struct {
	StorageIntegration

	client *esTestClient

	ArchiveTraceReader tracestore.Reader
	ArchiveTraceWriter tracestore.Writer

	factory        *esv2.Factory
	archiveFactory *esv2.Factory

	// writeMode selects the elasticsearch.write_mode for the factories under test
	// (empty = async default; "sync" exercises the RFC 0007 synchronous path).
	writeMode escfg.WriteMode
	// numericAttributes sets indices.spans.numeric_attributes on the factories under test, which
	// maps the numeric sub-field the filter battery's ordering case ranges over (RFC 0015).
	numericAttributes bool
}

func (s *ESStorageIntegration) initializeES(t *testing.T, allTagsAsFields bool) {
	s.client = newESTestClient(t)

	s.initSpanstore(t, allTagsAsFields)

	s.CleanUp = func(t *testing.T) {
		s.esCleanUp(t)
	}
	s.esCleanUp(t)
}

func (s *ESStorageIntegration) esCleanUp(t *testing.T) {
	require.NoError(t, s.factory.Purge(context.Background()))
	require.NoError(t, s.archiveFactory.Purge(context.Background()))
}

func (s *ESStorageIntegration) initSpanstore(t *testing.T, allTagsAsFields bool) {
	cfg := esv2.DefaultConfig()
	cfg.CreateIndexTemplates = true
	cfg.BulkProcessing = escfg.BulkProcessing{
		MaxBytes: 1, // flush on essentially every document, for test determinism
	}
	cfg.WriteMode = s.writeMode
	cfg.Indices.Spans.Tags.AllAsFields = allTagsAsFields
	cfg.Indices.Spans.NumericAttributes = s.numericAttributes
	cfg.Indices.IndexPrefix = indexPrefix
	var err error
	f, err := esv2.NewFactory(context.Background(), cfg, telemetry.NoopSettings(), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, f.Close())
	})
	acfg := esv2.DefaultConfig()
	acfg.WriteMode = s.writeMode
	acfg.Indices.Spans.Tags.AllAsFields = allTagsAsFields
	acfg.Indices.Spans.NumericAttributes = s.numericAttributes
	acfg.Indices.IndexPrefix = indexPrefix
	archiveSpanAlias := acfg.Indices.IndexPrefix.Apply(escfg.SpanIndexName) + escfg.IndexSeparator + archiveAliasSuffix
	acfg.Indices.Spans.Rotation.ManualRollover = configoptional.Some(escfg.ManualRolloverRotation{
		ReadAlias:  archiveSpanAlias,
		WriteAlias: archiveSpanAlias,
	})
	archiveServiceAlias := acfg.Indices.IndexPrefix.Apply(escfg.ServiceIndexName) + escfg.IndexSeparator + archiveAliasSuffix
	acfg.Indices.Services.Rotation.ManualRollover = configoptional.Some(escfg.ManualRolloverRotation{
		ReadAlias:  archiveServiceAlias,
		WriteAlias: archiveServiceAlias,
	})
	af, err := esv2.NewFactory(context.Background(), acfg, telemetry.NoopSettings(), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, af.Close())
	})
	s.factory = f
	s.archiveFactory = af
	s.TraceWriter, err = f.CreateTraceWriter()
	require.NoError(t, err)
	s.TraceReader, err = f.CreateTraceReader()
	require.NoError(t, err)
	s.ArchiveTraceReader, err = af.CreateTraceReader()
	require.NoError(t, err)
	s.ArchiveTraceWriter, err = af.CreateTraceWriter()
	require.NoError(t, err)
	s.DependencyReader, err = f.CreateDependencyReader()
	require.NoError(t, err)
	s.DependencyWriter = s.DependencyReader.(depstore.Writer)
	s.SamplingStore, err = f.CreateSamplingStore(1)
	require.NoError(t, err)
}

func healthCheck(c *http.Client) error {
	for range 200 {
		if resp, err := c.Get(queryURL); err == nil {
			return resp.Body.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("elastic search is not ready")
}

func runElasticsearchTest(t *testing.T, allTagsAsFields bool, writeMode escfg.WriteMode) {
	SkipUnlessEnv(t, StorageElasticsearch, StorageOpenSearch)
	c := getESHttpClient(t)
	require.NoError(t, healthCheck(c))
	// The filter battery orders an attribute, which needs the numeric sub-field the typed-attribute
	// mapping adds (RFC 0015), and capabilities.Elasticsearch declares the battery's other two
	// ordering outcomes skipped to match.
	s := &ESStorageIntegration{
		StorageIntegration: StorageIntegration{
			Fixtures:     LoadAndParseQueryTestCases(t, "fixtures/queries_es.json"),
			Capabilities: capabilities.Elasticsearch(),
		},
		writeMode:         writeMode,
		numericAttributes: true,
	}
	s.initializeES(t, allTagsAsFields)
	s.RunAll(t)
	t.Run("ArchiveTrace", s.testArchiveTrace)
}

func TestElasticsearchStorage(t *testing.T) {
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	runElasticsearchTest(t, false, escfg.WriteModeAsync)
}

func TestElasticsearchStorage_AllTagsAsObjectFields(t *testing.T) {
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	runElasticsearchTest(t, true, escfg.WriteModeAsync)
}

// TestElasticsearchStorage_Sync runs the full trace-storage suite with
// elasticsearch.write_mode: sync, validating the wired synchronous write path
// (RFC 0007 M4) end-to-end against a live backend alongside the async run.
func TestElasticsearchStorage_Sync(t *testing.T) {
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	runElasticsearchTest(t, false, escfg.WriteModeSync)
}

func TestElasticsearchStorage_IndexTemplates(t *testing.T) {
	SkipUnlessEnv(t, StorageElasticsearch, StorageOpenSearch)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	c := getESHttpClient(t)
	require.NoError(t, healthCheck(c))
	s := &ESStorageIntegration{}
	s.initializeES(t, true)
	// templateExists picks the composable (_index_template) or legacy (_template)
	// API by backend version, so this assertion is uniform across ES 7–9 / OS.
	assert.True(t, s.client.templateExists(t, indexPrefix+"-jaeger-service"))
	assert.True(t, s.client.templateExists(t, indexPrefix+"-jaeger-span"))
	s.cleanESIndexTemplates(t, indexPrefix)
}

func (s *ESStorageIntegration) cleanESIndexTemplates(t *testing.T, prefix string) {
	s.client.cleanTemplates(t, prefix)
}

// TestElasticsearchStorage_DataStreamTemplates checks that every supported backend
// accepts the RFC 0004 §3.2 data-stream templates: the two Jaeger component
// templates, the user-owned "@custom" component, and the composable index template
// composing all three.
//
// Running in the ES/OS matrix job is what makes this meaningful. The esclient
// snapshot pins the bytes Jaeger sends but cannot tell whether a backend accepts
// them, and the versions in that matrix disagree on exactly the "@custom" question:
// ignore_missing_component_templates is ES 8.7+ and exists on no OpenSearch version,
// and every one of them rejects a composed_of naming a template that does not exist.
// The cluster resolves composed_of when the index template is written, so these three
// PUTs succeeding is the compatibility result.
//
// Writing a span through a data stream belongs with the factory wiring that makes one
// reachable (RFC 0004 milestone 9), together with the end-to-end test that reads it
// back.
func TestElasticsearchStorage_DataStreamTemplates(t *testing.T) {
	SkipUnlessEnv(t, StorageElasticsearch, StorageOpenSearch)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	require.NoError(t, healthCheck(getESHttpClient(t)))

	ctx := context.Background()
	replicas := int64(0)
	client := newESTestClient(t)
	indices := esclient.IndicesClient{
		Client:                 client.client,
		IgnoreUnavailableIndex: true,
		Indices: escfg.Indices{
			IndexPrefix: escfg.IndexPrefix(indexPrefix),
			Spans:       escfg.SpanIndexOptions{IndexOptions: escfg.IndexOptions{Shards: 1, Replicas: &replicas}},
		},
	}

	// Composable templates are not indices, so the suite's DeleteAllIndices teardown
	// leaves them behind.
	require.NoError(t, indices.TestsOnlyDeleteSpanDataStreamObjects(ctx))
	t.Cleanup(func() {
		require.NoError(t, indices.TestsOnlyDeleteSpanDataStreamObjects(context.Background()))
	})

	require.NoError(t, indices.CreateSpanDataStreamTemplates(ctx))
}

// TestElasticsearchStorage_SyncBulkWriter exercises the RFC 0007 synchronous bulk
// primitive against a live backend: it durably writes documents in one blocking
// _bulk round-trip, reads them back to prove durability, and forces a real
// item-level rejection to prove the error propagates (unlike the async indexer,
// whose failures never reach the caller). This runs in the existing ES/OS matrix
// job, so the primitive is validated against real ES 7–9 / OS 1–3 the milestone
// it lands, not only via httptest mocks.
func TestElasticsearchStorage_SyncBulkWriter(t *testing.T) {
	SkipUnlessEnv(t, StorageElasticsearch, StorageOpenSearch)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	c := getESHttpClient(t)
	require.NoError(t, healthCheck(c))
	s := &ESStorageIntegration{}
	s.initializeES(t, true)
	s.testSyncBulkWriter(t)
}

// TestElasticsearchStorage_WriteIdempotency proves the deterministic content-hash
// _id (RFC 0007 §4.7) makes span writes idempotent end-to-end: writing the same
// trace twice through the real trace writer yields exactly one document (an
// op_type: index upsert), not a duplicate. The op_type: create side of §4.7 (a 409
// treated as a benign idempotent write) is covered by the esclient bulk unit test
// and the live 409 in TestElasticsearchStorage_SyncBulkWriter; a full data-stream
// end-to-end test follows once data-stream rotation is wired.
func TestElasticsearchStorage_WriteIdempotency(t *testing.T) {
	SkipUnlessEnv(t, StorageElasticsearch, StorageOpenSearch)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	c := getESHttpClient(t)
	require.NoError(t, healthCheck(c))
	s := &ESStorageIntegration{}
	s.initializeES(t, false)
	s.testWriteIdempotency(t)
}

func (s *ESStorageIntegration) testWriteIdempotency(t *testing.T) {
	ctx := context.Background()
	tID := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 33, 0, 0, 0, 0, 0, 0, 0, 44})
	trace := ptrace.NewTraces()
	rs := trace.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "idempotent_service")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName("idempotent_span")
	span.SetTraceID(tID)
	span.SetSpanID([8]byte{0, 0, 0, 0, 0, 0, 0, 66})
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now().Truncate(time.Microsecond)))
	span.SetEndTimestamp(span.StartTimestamp())

	// Write the identical trace twice. With a server-generated _id this would store
	// two span documents; the deterministic _id makes the second write upsert onto
	// the first, so exactly one document remains.
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, trace))
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, trace))

	var actual ptrace.Traces
	found := s.waitForCondition(t, func(_ *testing.T) bool {
		iterTraces := s.TraceReader.GetTraces(ctx, tracestore.GetTraceParams{TraceID: tID})
		traces, err := jiter.CollectWithErrors(jptrace.AggregateTraces(iterTraces))
		if err != nil || len(traces) == 0 {
			return false
		}
		actual = traces[0]
		return true
	})
	require.True(t, found, "the span should be durably readable")
	assert.Equal(t, 1, actual.SpanCount(), "writing the same span twice must yield exactly one document")
}

func (s *ESStorageIntegration) testSyncBulkWriter(t *testing.T) {
	ctx := context.Background()
	index := indexPrefix + "-syncbulk"
	// TODO(RFC 0007 M4): this drives the low-level SyncBulkWriter directly, unlike
	// the other integration tests that go through tracestore.Writer (which in the
	// e2e configuration may be a remote writer). Once synchronous mode is wired
	// into the ES trace writer, prefer exercising it through WriteTraces so the
	// whole write path — remote included — is covered.
	writer := esclient.NewSyncBulkWriter(s.client.client, 0, false, metrics.NullFactory, zap.NewNop())
	searcher := esclient.SearchClient{Client: s.client.client}
	// Scoped teardown: remove only the one-off index this test created. The suite's
	// esCleanUp / factory.Purge are both DeleteAllIndices ("*"), not a prefix-scoped
	// cleanup, so they are no narrower; this test writes a bespoke index with the raw
	// client (outside the factory's managed span/service indices), so it owns and
	// deletes exactly that index rather than wiping the whole cluster. Isolation from
	// other tests comes from their own setup wipe, not this teardown.
	t.Cleanup(func() {
		require.NoError(t, s.client.indices.DeleteIndices(context.Background(), []esclient.Index{{Index: index}}))
	})

	// One blocking _bulk indexes both documents; a nil return means durable.
	require.NoError(t, writer.WriteBatch(ctx, []esclient.BulkItem{
		{Index: index, ID: "sb-1", OpType: esstorage.WriteOpCreate, Body: map[string]any{"name": "one"}},
		{Index: index, ID: "sb-2", OpType: esstorage.WriteOpCreate, Body: map[string]any{"name": "two"}},
	}))

	// Durability round-trip: both documents are retrievable (poll for the ~1s
	// refresh to make them searchable — durability, not search visibility, is what
	// the write guaranteed).
	require.Eventually(t, func() bool {
		resp, err := searcher.Search(ctx, []string{index}, esclient.SearchRequest{Size: 10})
		return err == nil && len(resp.Hits.Hits) == 2
	}, 10*time.Second, 100*time.Millisecond, "both documents should be durably readable")

	// A retried document is an idempotent success, not a rejection: re-creating an
	// existing _id (sb-1) under op_type: create returns a live 409, which counts as
	// durable because the stored document is the one being written (RFC 0007 §4.7).
	// The new sibling (sb-3) is written normally in the same batch.
	require.NoError(t, writer.WriteBatch(ctx, []esclient.BulkItem{
		{Index: index, ID: "sb-3", OpType: esstorage.WriteOpCreate, Body: map[string]any{"name": "three"}},
		{Index: index, ID: "sb-1", OpType: esstorage.WriteOpCreate, Body: map[string]any{"name": "one"}},
	}))

	// The new document is durable and the conflict added no duplicate.
	require.Eventually(t, func() bool {
		resp, err := searcher.Search(ctx, []string{index}, esclient.SearchRequest{Size: 10})
		return err == nil && len(resp.Hits.Hits) == 3
	}, 10*time.Second, 100*time.Millisecond, "the new document should be durably written")

	// Item-level error propagation still surfaces a genuine terminal rejection: the
	// documents above map "name" as a string, so an object value for it is a mapping
	// conflict the backend rejects with a 400 on every attempt.
	err := writer.WriteBatch(ctx, []esclient.BulkItem{
		{Index: index, ID: "sb-4", OpType: esstorage.WriteOpCreate, Body: map[string]any{"name": map[string]any{"nested": "x"}}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 of 1 bulk items rejected")
	assert.Contains(t, err.Error(), "id=sb-4", "the rejected item's _id aids debugging")
}

// TestElasticsearchStorage_AllTagsAsFieldsWithoutNestedMappings is a regression
// test for issue #3900: when tags-as-fields is active, the span index has no
// nested mapping at "tags", "process.tags", or "logs.fields". The reader must
// still return spans when searching by attribute value; without ignore_unmapped:true
// on the nested query clauses, Elasticsearch returns HTTP 400 and FindTraceIDs
// fails entirely.
//
// The test creates an index with a minimal explicit mapping that maps traceID and
// spanID as keyword (required by the terms aggregation in FindTraceIDs) but
// intentionally omits the nested mappings at "tags", "process.tags", and
// "logs.fields". It then writes two traces with different "environment" attribute
// values and asserts that FindTraces with an attribute filter returns only the
// matching trace, proving both that ignore_unmapped allows the query to succeed
// and that the filter is actually applied.
//
// This test requires a live Elasticsearch or OpenSearch backend. It is guarded
// by SkipUnlessEnv and is intended to run in the CI integration-test job via
// STORAGE=elasticsearch make storage-integration-test.
func TestElasticsearchStorage_AllTagsAsFieldsWithoutNestedMappings(t *testing.T) {
	SkipUnlessEnv(t, StorageElasticsearch, StorageOpenSearch)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	c := getESHttpClient(t)
	require.NoError(t, healthCheck(c))

	const noNestedPrefix = indexPrefix + "-no-nested"

	cfg := esv2.DefaultConfig()
	// Disable template creation so the span index has no nested mapping at
	// "tags", "process.tags", or "logs.fields" — this is the condition that triggers #3900.
	cfg.CreateIndexTemplates = false
	cfg.WriteMode = escfg.WriteModeSync
	cfg.Indices.Spans.Tags.AllAsFields = true
	// Use a unique prefix to avoid colliding with the standard test indices.
	cfg.Indices.IndexPrefix = noNestedPrefix

	f, err := esv2.NewFactory(context.Background(), cfg, telemetry.NoopSettings(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })

	// Capture a single UTC timestamp so both the index name and the span timestamps
	// use the same wall-clock instant. If two separate time.Now() calls straddled
	// midnight they could produce different dates, causing the writer to target a
	// different index than the one the test created.
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Determine today's index name: the factory writes to a date-rotated index whose
	// name is <prefix>-jaeger-span-<date>. Create that index explicitly with a minimal
	// mapping before writing any spans so that traceID and spanID are keyword (required
	// by the terms aggregation in FindTraceIDs), while tags/process.tags/logs.fields are
	// deliberately absent (the condition that triggers #3900).
	spanIndexName := fmt.Sprintf("%s-%s-%s",
		noNestedPrefix,
		escfg.SpanIndexName,
		now.Format(indexDateLayout),
	)
	serviceIndexName := fmt.Sprintf("%s-%s-%s",
		noNestedPrefix,
		escfg.ServiceIndexName,
		now.Format(indexDateLayout),
	)
	testClient := newESTestClient(t)
	// Pre-test cleanup: delete any leftover indices from a prior run. Missing indices return 200
	// with IgnoreUnavailableIndex:true, so this never fails for genuinely absent indices.
	require.NoError(t, testClient.indices.DeleteIndices(context.Background(), []esclient.Index{
		{Index: spanIndexName},
		{Index: serviceIndexName},
	}))
	t.Cleanup(func() {
		require.NoError(t, testClient.indices.DeleteIndices(
			context.Background(),
			[]esclient.Index{
				{Index: spanIndexName},
				{Index: serviceIndexName},
			},
		))
	})
	// The minimal mapping ensures traceID/spanID are keyword (required by terms
	// aggregation in FindTraceIDs), while tags/process.tags/logs.fields are absent —
	// Elasticsearch will never auto-create a nested mapping for them.
	minimalMapping := `{
		"mappings": {
			"dynamic_templates": [],
			"properties": {
				"traceID":         {"type": "keyword"},
				"spanID":          {"type": "keyword"},
				"operationName":   {"type": "keyword"},
				"startTime":       {"type": "long"},
				"startTimeMillis": {"type": "date", "format": "epoch_millis"},
				"duration":        {"type": "long"},
				"process": {
					"properties": {
						"serviceName": {"type": "keyword"},
						"tag":         {"type": "object"}
					}
				},
				"tag": {"type": "object"}
			}
		}
	}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut,
		queryURL+"/"+spanIndexName, strings.NewReader(minimalMapping))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode,
		"failed to create index %s with minimal mapping", spanIndexName)

	traceWriter, err := f.CreateTraceWriter()
	require.NoError(t, err)
	traceReader, err := f.CreateTraceReader()
	require.NoError(t, err)

	ctx := context.Background()

	// Trace A — environment=production — must be returned by the filtered query.
	tIDA := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0x39, 0, 0, 0, 0, 0, 0, 0, 0x01})
	tracesA := ptrace.NewTraces()
	rsA := tracesA.ResourceSpans().AppendEmpty()
	rsA.Resource().Attributes().PutStr("service.name", "issue3900_svc")
	spanA := rsA.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	spanA.SetName("issue3900_op_prod")
	spanA.SetTraceID(tIDA)
	spanA.SetSpanID([8]byte{0, 0, 0, 0, 0, 0, 0, 0x01})
	spanA.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
	spanA.SetEndTimestamp(pcommon.NewTimestampFromTime(now))
	spanA.Attributes().PutStr("environment", "production")
	require.NoError(t, traceWriter.WriteTraces(ctx, tracesA))

	// Trace B — environment=development — must NOT be returned by the filtered query.
	tIDB := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0x39, 0, 0, 0, 0, 0, 0, 0, 0x02})
	tracesB := ptrace.NewTraces()
	rsB := tracesB.ResourceSpans().AppendEmpty()
	rsB.Resource().Attributes().PutStr("service.name", "issue3900_svc")
	spanB := rsB.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	spanB.SetName("issue3900_op_dev")
	spanB.SetTraceID(tIDB)
	spanB.SetSpanID([8]byte{0, 0, 0, 0, 0, 0, 0, 0x02})
	spanB.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
	spanB.SetEndTimestamp(pcommon.NewTimestampFromTime(now))
	spanB.Attributes().PutStr("environment", "development")
	require.NoError(t, traceWriter.WriteTraces(ctx, tracesB))

	// Data-presence check: before the negative/positive controls, verify via
	// FindTraces that both Trace A and Trace B are searchable. Using FindTraces
	// (instead of a raw match_all) means the same code path that the fix exercises
	// also verifies data presence, and we can check trace IDs directly without
	// parsing raw JSON. An unfiltered query (no Attributes, no Filter) retrieves
	// all traces in the time window.
	//
	// This prevents a false pass where the controls would trivially "succeed"
	// because no data was indexed.
	s := &ESStorageIntegration{}
	unfiltered := tracestore.TraceQueryParams{
		ServiceName:  "issue3900_svc",
		Attributes:   pcommon.NewMap(), // required: pcommon.Map zero-value panics in accessors
		StartTimeMin: now.Add(-time.Minute),
		StartTimeMax: now.Add(time.Minute),
		SearchDepth:  10,
	}
	var allTraces []ptrace.Traces
	var dataErr error
	dataPresent := s.waitForCondition(t, func(t *testing.T) bool {
		iterTraces := traceReader.FindTraces(ctx, unfiltered)
		var iterErr error
		allTraces, iterErr = jiter.CollectWithErrors(jptrace.AggregateTraces(iterTraces))
		dataErr = iterErr // always capture the latest iteration's error
		if iterErr != nil {
			t.Logf("data-presence FindTraces error (will retry): %v", iterErr)
			return false
		}
		if len(allTraces) < 2 {
			return false
		}
		// Verify both expected trace IDs are present, not just any two traces.
		foundA, foundB := false, false
		for _, tr := range allTraces {
			id := jptrace.GetTraceID(tr)
			if id == tIDA {
				foundA = true
			}
			if id == tIDB {
				foundB = true
			}
		}
		return foundA && foundB
	})
	require.True(t, dataPresent,
		"data-presence check: both Trace A (%s) and Trace B (%s) must be searchable "+
			"in index %s before control queries run; got %d traces, last error: %v",
		tIDA, tIDB, spanIndexName, len(allTraces), dataErr)

	// Step B — Jaeger query with the fix: FindTraces with an attribute filter that
	// causes the production code to generate nested queries with ignore_unmapped:true.
	attrs := pcommon.NewMap()
	attrs.PutStr("environment", "production")
	query := tracestore.TraceQueryParams{
		ServiceName:  "issue3900_svc",
		Attributes:   attrs,
		StartTimeMin: now.Add(-time.Minute),
		StartTimeMax: now.Add(time.Minute),
		SearchDepth:  10,
	}

	var gotTraces []ptrace.Traces
	// Both traces are written synchronously before the first FindTraces call.
	// The poll retries to handle the ES refresh interval (~1s) that controls
	// search visibility after durable writes.
	var lastErr error
	found := s.waitForCondition(t, func(t *testing.T) bool {
		iterTraces := traceReader.FindTraces(ctx, query)
		var iterErr error
		gotTraces, iterErr = jiter.CollectWithErrors(jptrace.AggregateTraces(iterTraces))
		lastErr = iterErr // always capture the latest iteration's error
		if iterErr != nil {
			t.Logf("FindTraces error (will retry): %v", iterErr)
			return false
		}
		return len(gotTraces) > 0
	})
	require.True(t, found,
		"issue #3900 regression: FindTraces with an attribute filter must succeed "+
			"even when the index has no nested mapping at 'tags' (last error: %v)", lastErr)

	// Assert that the filter is applied: Trace A (environment=production) is returned,
	// Trace B (environment=development) is not.
	require.Len(t, gotTraces, 1,
		"FindTraces must return exactly one trace when filtering by environment=production")
	gotID := jptrace.GetTraceID(gotTraces[0])
	assert.Equal(t, tIDA, gotID,
		"FindTraces must return Trace A (environment=production), not Trace B")
	assert.NotEqual(t, tIDB, gotID,
		"FindTraces must not return Trace B (environment=development)")

	// Phase 2 — filter.go call site coverage: the query above used the legacy
	// TraceQueryParams.Attributes path, which exercises reader.go:buildNestedQuery.
	// The RFC 0005 Filter path exercises filter.go:attributeQuery (OpEq) and
	// filter.go:buildAttributeExists (OpExists) — two separate IgnoreUnmapped(true)
	// call sites that the legacy path does not reach. These assertions MUST fail if
	// IgnoreUnmapped(true) is removed from either filter.go call site.

	// filter.go:attributeQuery path — attribute equality via RFC 0005 Filter.
	// This builds a nested query via filter.go's attributeQuery function, which
	// calls .IgnoreUnmapped(true) on the NestedQuery it builds for the "tags" and
	// "process.tags" nested paths. Without the flag this returns HTTP 400.
	filterEq := &expression.Call{
		Op: expression.OpEq,
		Args: []expression.Expression{
			&expression.AttributeRef{Key: "environment", Level: expression.LevelSpan},
			&expression.AnyValue{Value: "production"},
		},
	}
	filterQueryEq := tracestore.TraceQueryParams{
		Attributes:   pcommon.NewMap(), // required: pcommon.Map zero-value panics in accessors
		Filter:       filterEq,
		StartTimeMin: now.Add(-time.Minute),
		StartTimeMax: now.Add(time.Minute),
		SearchDepth:  10,
	}
	var filterEqTraces []ptrace.Traces
	var lastErrFilter error
	foundFilter := s.waitForCondition(t, func(t *testing.T) bool {
		iterTraces := traceReader.FindTraces(ctx, filterQueryEq)
		var iterErr error
		filterEqTraces, iterErr = jiter.CollectWithErrors(jptrace.AggregateTraces(iterTraces))
		lastErrFilter = iterErr // always capture the latest iteration's error
		if iterErr != nil {
			t.Logf("filter.go/attributeQuery FindTraces error (will retry): %v", iterErr)
			return false
		}
		return len(filterEqTraces) > 0
	})
	require.True(t, foundFilter,
		"filter.go:attributeQuery path: FindTraces with RFC 0005 equality filter must succeed "+
			"on an index without nested mapping (last error: %v)", lastErrFilter)
	require.Len(t, filterEqTraces, 1,
		"filter.go:attributeQuery path: must return exactly Trace A (environment=production)")
	assert.Equal(t, tIDA, jptrace.GetTraceID(filterEqTraces[0]),
		"filter.go:attributeQuery path: must return Trace A")

	// filter.go:buildAttributeExists path — attribute exists check via RFC 0005 Filter.
	// This builds a nested query via filter.go's buildAttributeExists function, which
	// also calls .IgnoreUnmapped(true). It returns both traces (both have "environment"
	// set), so we assert count >= 2 rather than discriminating between them.
	filterExists := &expression.Call{
		Op: expression.OpExists,
		Args: []expression.Expression{
			&expression.AttributeRef{Key: "environment", Level: expression.LevelSpan},
		},
	}
	filterQueryExists := tracestore.TraceQueryParams{
		Attributes:   pcommon.NewMap(), // required: pcommon.Map zero-value panics in accessors
		Filter:       filterExists,
		StartTimeMin: now.Add(-time.Minute),
		StartTimeMax: now.Add(time.Minute),
		SearchDepth:  10,
	}
	var filterExistsTraces []ptrace.Traces
	var lastErrExists error
	foundExists := s.waitForCondition(t, func(t *testing.T) bool {
		iterTraces := traceReader.FindTraces(ctx, filterQueryExists)
		var iterErr error
		filterExistsTraces, iterErr = jiter.CollectWithErrors(jptrace.AggregateTraces(iterTraces))
		lastErrExists = iterErr // always capture the latest iteration's error
		if iterErr != nil {
			t.Logf("filter.go/buildAttributeExists FindTraces error (will retry): %v", iterErr)
			return false
		}
		return len(filterExistsTraces) >= 2
	})
	require.True(t, foundExists,
		"filter.go:buildAttributeExists path: FindTraces with RFC 0005 exists filter must succeed "+
			"on an index without nested mapping (last error: %v)", lastErrExists)
	assert.GreaterOrEqual(t, len(filterExistsTraces), 2,
		"filter.go:buildAttributeExists path: both traces have 'environment' set, so both must be returned")

	// filter.go:attributeQuery path — LevelEvent attribute filter exercises the
	// logs.fields nested path with IgnoreUnmapped(true).
	//
	// In the main test body spanA has NO events, so logs.fields is never dynamically
	// mapped in spanIndexName. This exercises the genuinely-unmapped case: ignore_unmapped:true
	// must return 0 hits (not HTTP 400) across all backends — the primary #3900 regression.
	filterEventAttr := &expression.Call{
		Op: expression.OpEq,
		Args: []expression.Expression{
			&expression.AttributeRef{Key: "event-attr", Level: expression.LevelEvent},
			&expression.AnyValue{Value: "event-value"},
		},
	}
	filterQueryEventAttr := tracestore.TraceQueryParams{
		Attributes:   pcommon.NewMap(),
		Filter:       filterEventAttr,
		StartTimeMin: now.Add(-time.Minute),
		StartTimeMax: now.Add(time.Minute),
		SearchDepth:  10,
	}
	iterEventAttr := traceReader.FindTraces(ctx, filterQueryEventAttr)
	eventAttrTraces, eventAttrErr := jiter.CollectWithErrors(jptrace.AggregateTraces(iterEventAttr))
	require.NoError(t, eventAttrErr,
		"filter.go logs.fields path: FindTraces with LevelEvent filter must not return an error "+
			"when logs.fields is absent from the index (ignore_unmapped:true prevents HTTP 400)")
	assert.Len(t, eventAttrTraces, 0,
		"filter.go logs.fields path: event-attr query returns 0 hits because spanIndexName "+
			"has no events — logs.fields is genuinely absent (not object-mapped)")

	// Subtest: object-mapped logs.fields limitation.
	//
	// When a span WITH an event is indexed into an un-templated index, Elasticsearch/OpenSearch
	// dynamically maps logs.fields as type:object (not nested). The behaviour then diverges:
	//   - ES 8.x/9.x: ignore_unmapped:true causes the nested query to return 0 hits (HTTP 200).
	//   - ES 7.x/OpenSearch 1–3: NestedQueryBuilder inspects the existing object mapper and
	//     throws HTTP 400 ("[nested] nested object under path [logs.fields] is not of nested type")
	//     even when ignore_unmapped:true is set — documented limitation.
	// The primary #3900 regression (above) is verified against a genuinely unmapped logs.fields
	// path and works across ALL backends.
	t.Run("ObjectMappedLogsFields", func(t *testing.T) {
		eventObjPrefix := noNestedPrefix + "-event-obj"
		eventIndexName := fmt.Sprintf("%s-%s-%s",
			eventObjPrefix,
			escfg.SpanIndexName,
			now.Format(indexDateLayout),
		)
		eventServiceIndexName := fmt.Sprintf("%s-%s-%s",
			eventObjPrefix,
			escfg.ServiceIndexName,
			now.Format(indexDateLayout),
		)
		// Pre-subtest cleanup.
		require.NoError(t, testClient.indices.DeleteIndices(ctx, []esclient.Index{
			{Index: eventIndexName},
			{Index: eventServiceIndexName},
		}))
		t.Cleanup(func() {
			require.NoError(t, testClient.indices.DeleteIndices(context.Background(), []esclient.Index{
				{Index: eventIndexName},
				{Index: eventServiceIndexName},
			}))
		})

		// Create the span index with the same minimal mapping (no logs/logs.fields).
		// Writing a span with an event will dynamically map logs.fields as object.
		reqEvent, err := http.NewRequestWithContext(ctx, http.MethodPut,
			queryURL+"/"+eventIndexName, strings.NewReader(minimalMapping))
		require.NoError(t, err)
		reqEvent.Header.Set("Content-Type", "application/json")
		respEvent, err := c.Do(reqEvent)
		require.NoError(t, err)
		respEvent.Body.Close()
		require.Equal(t, http.StatusOK, respEvent.StatusCode,
			"failed to create event-obj index %s", eventIndexName)

		cfg2 := esv2.DefaultConfig()
		cfg2.CreateIndexTemplates = false
		cfg2.WriteMode = escfg.WriteModeSync
		cfg2.Indices.Spans.Tags.AllAsFields = true
		cfg2.Indices.IndexPrefix = escfg.IndexPrefix(eventObjPrefix)

		f2, err := esv2.NewFactory(context.Background(), cfg2, telemetry.NoopSettings(), nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, f2.Close()) })

		tw2, err := f2.CreateTraceWriter()
		require.NoError(t, err)
		tr2, err := f2.CreateTraceReader()
		require.NoError(t, err)

		// Write a span with an event — this triggers dynamic logs.fields object mapping.
		tIDEvent := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0x39, 0, 0, 0, 0, 0, 0, 0, 0x03})
		tracesEvent := ptrace.NewTraces()
		rsEvent := tracesEvent.ResourceSpans().AppendEmpty()
		rsEvent.Resource().Attributes().PutStr("service.name", "event_obj_svc")
		spanEvent := rsEvent.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		spanEvent.SetName("event_obj_op")
		spanEvent.SetTraceID(tIDEvent)
		spanEvent.SetSpanID([8]byte{0, 0, 0, 0, 0, 0, 0, 0x03})
		spanEvent.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
		spanEvent.SetEndTimestamp(pcommon.NewTimestampFromTime(now))
		ev := spanEvent.Events().AppendEmpty()
		ev.SetName("test-event")
		ev.Attributes().PutStr("event-attr", "event-value")
		require.NoError(t, tw2.WriteTraces(ctx, tracesEvent))

		// Data-presence check: use a ServiceName-only query (no Attributes, no Filter)
		// to confirm the span is indexed. A ServiceName-only FindTraces query does NOT
		// emit nested queries (buildFindTraceIDsQuery only adds nested clauses for
		// Tags or Filter), so this check is safe regardless of the logs.fields mapping.
		s2 := &ESStorageIntegration{}
		unfilteredEvent := tracestore.TraceQueryParams{
			ServiceName:  "event_obj_svc",
			Attributes:   pcommon.NewMap(),
			StartTimeMin: now.Add(-time.Minute),
			StartTimeMax: now.Add(time.Minute),
			SearchDepth:  10,
		}
		eventDataPresent := s2.waitForCondition(t, func(t *testing.T) bool {
			iterTraces := tr2.FindTraces(ctx, unfilteredEvent)
			traces, iterErr := jiter.CollectWithErrors(jptrace.AggregateTraces(iterTraces))
			if iterErr != nil {
				t.Logf("event data-presence FindTraces error (will retry): %v", iterErr)
				return false
			}
			return len(traces) >= 1
		})
		require.True(t, eventDataPresent,
			"event-obj subtest: span with event must be indexed in %s", eventIndexName)

		// Now query with a LevelEvent attribute filter, which produces a nested query
		// against logs.fields — which is now object-mapped.
		filterEventAttr2 := &expression.Call{
			Op: expression.OpEq,
			Args: []expression.Expression{
				&expression.AttributeRef{Key: "event-attr", Level: expression.LevelEvent},
				&expression.AnyValue{Value: "event-value"},
			},
		}
		filterQueryEvent2 := tracestore.TraceQueryParams{
			Attributes:   pcommon.NewMap(),
			Filter:       filterEventAttr2,
			StartTimeMin: now.Add(-time.Minute),
			StartTimeMax: now.Add(time.Minute),
			SearchDepth:  10,
		}
		iterEvent2 := tr2.FindTraces(ctx, filterQueryEvent2)
		eventAttrTraces2, eventAttrErr2 := jiter.CollectWithErrors(jptrace.AggregateTraces(iterEvent2))

		// On ES 8.x/9.x: NestedLookup returns nil for object-mapped fields, so ignore_unmapped:true
		// degrades to MatchNoDocsQuery — the query succeeds with 0 hits.
		// On ES 7.x and OpenSearch 1-3: NestedQueryBuilder inspects the existing object mapper,
		// finds it is not a nested type, and throws HTTP 400 regardless of ignore_unmapped:true.
		// This is the documented limitation of this fix for those backend versions.
		if testClient.backendVersion().UsesV8API() {
			// ES 8.x / 9.x: nested query against object-mapped logs.fields succeeds with 0 hits.
			require.NoError(t, eventAttrErr2,
				"event-obj subtest (ES 8.x/9.x): nested query against object-mapped logs.fields "+
					"must not error (ignore_unmapped:true degrades to 0 hits)")
			assert.Len(t, eventAttrTraces2, 0,
				"event-obj subtest (ES 8.x/9.x): nested query against object-mapped logs.fields "+
					"returns 0 hits — documented limitation")
		} else {
			// ES 7.x and OpenSearch 1-3: NestedQueryBuilder inspects the existing object mapper
			// at logs.fields and throws HTTP 400 regardless of ignore_unmapped:true.
			// This is the documented limitation. Assert the exact HTTP status and error text.
			var respErr esclient.ResponseError
			require.ErrorAs(t, eventAttrErr2, &respErr,
				"event-obj subtest (ES 7.x/OS 1-3): error must be an esclient.ResponseError (HTTP 400)")
			assert.Equal(t, http.StatusBadRequest, respErr.StatusCode,
				"event-obj subtest (ES 7.x/OS 1-3): nested query against object-mapped logs.fields must return HTTP 400")
			assert.Contains(t, string(respErr.Body), "not of nested type",
				"event-obj subtest (ES 7.x/OS 1-3): response body must contain nested-type error")
		}
	})
}

// testArchiveTrace validates that a trace with a start time older than maxSpanAge
// can still be retrieved via the archive storage. This ensures archived traces are
// accessible even when their age exceeds the retention period for primary storage.
// This test applies only to Elasticsearch (ES) storage.
func (s *ESStorageIntegration) testArchiveTrace(t *testing.T) {
	s.skipIfNeeded(t)
	defer s.cleanUp(t)
	tID := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 11, 0, 0, 0, 0, 0, 0, 0, 22})
	expected := ptrace.NewTraces()
	rs := expected.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "archived_service")
	ss := rs.ScopeSpans().AppendEmpty()
	span := ss.Spans().AppendEmpty()
	span.SetName("archive_span")
	span.SetTraceID(tID)
	span.SetSpanID([8]byte{0, 0, 0, 0, 0, 0, 0, 55})
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now().Add(-maxSpanAge * 5).Truncate(time.Microsecond)))
	span.SetEndTimestamp(span.StartTimestamp())
	require.NoError(t, s.ArchiveTraceWriter.WriteTraces(context.Background(), expected))

	var actual ptrace.Traces
	found := s.waitForCondition(t, func(_ *testing.T) bool {
		iterTraces := s.ArchiveTraceReader.GetTraces(context.Background(), tracestore.GetTraceParams{TraceID: tID})
		traces, err := jiter.CollectWithErrors(jptrace.AggregateTraces(iterTraces))
		if err != nil {
			t.Logf("Error loading trace: %v", err)
			return false
		}
		if len(traces) == 0 {
			return false
		}
		actual = traces[0]
		return actual.SpanCount() >= expected.SpanCount()
	})
	require.True(t, found)
	CompareTraces(t, expected, actual)
}
