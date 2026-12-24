// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/basicauthextension"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/confmap/confmaptest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	ch "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

const (
	// textIndexSpanCount is the number of spans that TestClickHouseStorage_TextIndex writes in
	// one insert. ClickHouse puts 8192 rows into a granule by default, so the spans fill more
	// than three granules of one part, and a query plan can show that the index leaves most of
	// them unread.
	textIndexSpanCount   = 25000
	textIndexServiceName = "text-index-service"

	// clickHouseHoistedAttributesOverlay is the configuration overlay that holds the hoisted
	// attributes of the trace backend.
	clickHouseHoistedAttributesOverlay = "../../../cmd/jaeger/internal/integration/config-overlays/clickhouse-hoisted-attributes.yaml"
)

type ClickHouseStorageIntegration struct {
	StorageIntegration
	factory *ch.Factory
	config  ch.Configuration
}

func (s *ClickHouseStorageIntegration) initialize(t *testing.T, database string, attributeLayout string, hoistedAttributes []ch.HoistedAttribute) {
	cfg := ch.DefaultConfiguration()
	cfg.Addresses = []string{"127.0.0.1:9000"}
	cfg.Database = database
	cfg.AttributeLayout = attributeLayout
	cfg.HoistedAttributes = hoistedAttributes
	cfg.CreateSchema = true
	// A single-node compose file runs one replica with an embedded Keeper, so this suite creates
	// the schema with the replicated engines, and requireTableEngines checks that it did. Against
	// a single node the e2e suite creates the local engines through
	// cmd/jaeger/config-clickhouse.yaml; in CI the two suites run in separate containers, and
	// against one shared server whichever suite creates the tables first fixes their engine,
	// which the check then reports.
	cfg.TableEngine = ch.TableEngine{
		Replicated: configoptional.Some(ch.ReplicatedEngine{
			KeeperPath:  "/clickhouse/tables/{shard}/{database}/{table}",
			ReplicaName: "{replica}",
		}),
	}
	if clusterName := ClickHouseClusterName(); clusterName != "" {
		cfg.TableEngine = ClickHouseClusterTableEngine(clusterName)
	}
	cfg.Auth = ch.Authentication{
		Basic: configoptional.Some(basicauthextension.ClientAuthSettings{
			Username: "default",
			Password: "password",
		}),
	}
	f, err := ch.NewFactory(context.Background(), cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	s.factory = f
	s.config = cfg
	requireTableEngines(t, cfg)

	s.TraceReader, err = f.CreateTraceReader()
	require.NoError(t, err)
	s.TraceWriter, err = f.CreateTraceWriter()
	require.NoError(t, err)
	s.DependencyReader, err = f.CreateDependencyReader()
	require.NoError(t, err)
	s.DependencyWriter, err = f.CreateDependencyWriter()
	require.NoError(t, err)
}

// requireTableEngines asserts the engine of every table the factory created: a Replicated*
// engine for each table that holds rows and, on a cluster, the Distributed engine for the
// table over each of them. Every CREATE TABLE is IF NOT EXISTS, so without this check a schema
// rendered with other engines would pass the suite unnoticed.
func requireTableEngines(t *testing.T, cfg ch.Configuration) {
	basic := cfg.Auth.Basic.Get()
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: cfg.Addresses,
		Auth: clickhouse.Auth{
			Database: cfg.Database,
			Username: basic.Username,
			Password: string(basic.Password),
		},
	})
	require.NoError(t, err)
	defer conn.Close()
	rows, err := conn.Query(context.Background(),
		"SELECT name, engine FROM system.tables WHERE database = ? AND engine != 'MaterializedView' ORDER BY name",
		cfg.Database)
	require.NoError(t, err)
	defer rows.Close()
	engines := map[string]string{}
	for rows.Next() {
		var name, engine string
		require.NoError(t, rows.Scan(&name, &engine))
		engines[name] = engine
	}
	require.NoError(t, rows.Err())
	expectedEngines := map[string]string{
		"attribute_metadata":  "ReplicatedAggregatingMergeTree",
		"dependencies":        "ReplicatedMergeTree",
		"operations":          "ReplicatedAggregatingMergeTree",
		"services":            "ReplicatedAggregatingMergeTree",
		"spans":               "ReplicatedReplacingMergeTree",
		"trace_id_timestamps": "ReplicatedAggregatingMergeTree",
	}
	if cfg.TableEngine.Cluster.HasValue() {
		expectedEngines = map[string]string{
			"attribute_metadata":        "Distributed",
			"attribute_metadata_local":  "ReplicatedAggregatingMergeTree",
			"dependencies":              "Distributed",
			"dependencies_local":        "ReplicatedMergeTree",
			"operations":                "Distributed",
			"operations_local":          "ReplicatedAggregatingMergeTree",
			"services":                  "Distributed",
			"services_local":            "ReplicatedAggregatingMergeTree",
			"spans":                     "Distributed",
			"spans_local":               "ReplicatedReplacingMergeTree",
			"trace_id_timestamps":       "Distributed",
			"trace_id_timestamps_local": "ReplicatedAggregatingMergeTree",
		}
	}
	require.Equal(t, expectedEngines, engines)
}

func (s *ClickHouseStorageIntegration) cleanUp(t *testing.T) {
	require.NoError(t, s.factory.Purge(context.Background()))
}

// runClickHouseStorageSuite runs the storage suite against the tables of database, which the
// backend creates in attributeLayout and with hoistedAttributes.
func runClickHouseStorageSuite(t *testing.T, database string, attributeLayout string, hoistedAttributes []ch.HoistedAttribute) {
	SkipUnlessEnv(t, StorageClickHouse)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	s := &ClickHouseStorageIntegration{
		StorageIntegration: StorageIntegration{
			Capabilities: capabilities.ClickHouse(),
		},
	}
	s.CleanUp = s.cleanUp
	s.initialize(t, database, attributeLayout, hoistedAttributes)
	s.RunAll(t)
}

func TestClickHouseStorage(t *testing.T) {
	SkipUnlessEnv(t, StorageClickHouse)
	if ClickHouseClusterName() != "" {
		RecreateClickHouseDatabase(t, "jaeger")
	}
	runClickHouseStorageSuite(t, "jaeger", "nested", nil)
}

// runClickHouseStorageSuiteWithLayout runs the storage suite against a database that it
// creates anew, whose tables are in attributeLayout and have the hoisted columns. Each such
// run needs a database of its own, because the backend neither adds a column to an existing
// table nor converts its layout.
func runClickHouseStorageSuiteWithLayout(t *testing.T, database string, attributeLayout string) {
	SkipUnlessEnv(t, StorageClickHouse)
	RecreateClickHouseDatabase(t, database)
	runClickHouseStorageSuite(t, database, attributeLayout, loadClickHouseHoistedAttributes(t))
}

// loadClickHouseHoistedAttributes returns the hoisted attributes that the trace backend has in
// the clickHouseHoistedAttributesOverlay file.
func loadClickHouseHoistedAttributes(t *testing.T) []ch.HoistedAttribute {
	overlay, err := confmaptest.LoadConf(clickHouseHoistedAttributesOverlay)
	require.NoError(t, err)
	backend, err := overlay.Sub("extensions::jaeger_storage::backends::some-storage::clickhouse")
	require.NoError(t, err)
	var cfg ch.Configuration
	require.NoError(t, backend.Unmarshal(&cfg))
	// When the overlay has no entry at this path, Sub() returns an empty configuration and no
	// error, and the suite would then pass without a hoisted column.
	require.NotEmpty(t, cfg.HoistedAttributes)
	// Without a text index on a hoisted column, the fulltext cases of the suite would pass
	// from a scan alone.
	require.True(t,
		slices.ContainsFunc(cfg.HoistedAttributes, func(attribute ch.HoistedAttribute) bool {
			return attribute.TextIndex.HasValue()
		}),
		"no hoisted attribute in %s has a text index", clickHouseHoistedAttributesOverlay)
	return cfg.HoistedAttributes
}

// TestClickHouseStorage_HoistedAttributes runs the same suite against tables with hoisted
// columns, so every search must return what it returns without them.
func TestClickHouseStorage_HoistedAttributes(t *testing.T) {
	runClickHouseStorageSuiteWithLayout(t, "jaeger_hoisted", "nested")
}

// TestClickHouseStorage_MapLayout runs the same suite against tables in the map layout, so
// every search must return what it returns from the nested layout. The tables also have the
// hoisted columns, which in this layout are computed from a map.
func TestClickHouseStorage_MapLayout(t *testing.T) {
	runClickHouseStorageSuiteWithLayout(t, "jaeger_map", "map")
}

// textIndexTraces returns textIndexSpanCount traces of one span each. Every span has the
// attribute "note" with words of its own, and only the span at needleIndex has the words
// "needle" and "word" in it.
func textIndexTraces(start time.Time, needleIndex int) ptrace.Traces {
	traces := ptrace.NewTraces()
	resourceSpans := traces.ResourceSpans().AppendEmpty()
	resourceSpans.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, textIndexServiceName)
	spans := resourceSpans.ScopeSpans().AppendEmpty().Spans()
	spans.EnsureCapacity(textIndexSpanCount)
	for i := range textIndexSpanCount {
		span := spans.AppendEmpty()
		span.SetTraceID(textIndexTraceID(i))
		var spanID pcommon.SpanID
		binary.BigEndian.PutUint64(spanID[:], uint64(i+1))
		span.SetSpanID(spanID)
		span.SetName("text-index-operation")
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
		note := fmt.Sprintf("ordinary text of span %d", i)
		if i == needleIndex {
			note = "the Needle-Word is in this span"
		}
		span.Attributes().PutStr("note", note)
	}
	return traces
}

// textIndexTraceID returns the ID of the trace that holds the span at index.
func textIndexTraceID(index int) pcommon.TraceID {
	var traceID pcommon.TraceID
	binary.BigEndian.PutUint64(traceID[8:], uint64(index+1))
	return traceID
}

// queryPlanNode is one step of a query plan, as EXPLAIN json = 1, indexes = 1 prints it.
type queryPlanNode struct {
	// Indexes holds what each index of a table did to the granules, in the order in which
	// ClickHouse applies them. Only a step that reads a MergeTree table has it.
	Indexes []queryPlanIndex `json:"Indexes"`
	Plans   []queryPlanNode  `json:"Plans"`
}

// queryPlanIndex is the number of granules that one index received and passed on.
type queryPlanIndex struct {
	Type             string `json:"Type"`
	InitialGranules  int    `json:"Initial Granules"`
	SelectedGranules int    `json:"Selected Granules"`
}

// skipIndexes returns the entries of the skip indexes that the steps of the plan under node
// used. A text index is a skip index.
func (node queryPlanNode) skipIndexes() []queryPlanIndex {
	var skipIndexes []queryPlanIndex
	for _, index := range node.Indexes {
		if index.Type == "Skip" {
			skipIndexes = append(skipIndexes, index)
		}
	}
	for _, child := range node.Plans {
		skipIndexes = append(skipIndexes, child.skipIndexes()...)
	}
	return skipIndexes
}

// TestClickHouseStorage_TextIndex runs on a real server, because ClickHouse uses a text index
// only for a condition on exactly the indexed expression and ignores it without an error
// otherwise. The test judges the use of the index by the granules that the query plan
// selects, because a plan also names an index that excluded nothing.
func TestClickHouseStorage_TextIndex(t *testing.T) {
	SkipUnlessEnv(t, StorageClickHouse)
	if ClickHouseClusterName() != "" {
		t.Skip("The test asserts the granules in the query plan of one MergeTree table, and the plan of a query of a Distributed table does not show them. " +
			"The text index is a property of the storage table, which the run against a single node covers.")
	}
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	const database = "jaeger_text_index"
	RecreateClickHouseDatabase(t, database)
	storage := &ClickHouseStorageIntegration{}
	storage.initialize(t, database, "nested", []ch.HoistedAttribute{
		{
			Key:       "note",
			Level:     "span",
			Type:      "string",
			Column:    "span_note",
			TextIndex: configoptional.Some(ch.TextIndex{}),
		},
	})
	ctx := context.Background()
	start := time.Now().Add(-time.Minute)
	const needleIndex = textIndexSpanCount / 2
	require.NoError(t, storage.TraceWriter.WriteTraces(ctx, textIndexTraces(start, needleIndex)))

	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{"127.0.0.1:9000"},
		Auth: clickhouse.Auth{
			Database: database,
			Username: "default",
			Password: "password",
		},
	})
	require.NoError(t, err)
	defer conn.Close()

	var predicate builder.Predicate
	tests := []struct {
		name      string
		condition *expression.Call
		// conditionSQLFragment is a piece of the SQL of this operator's condition; the newest
		// statement in the query log that holds it is the statement of the search.
		conditionSQLFragment string
	}{
		{
			name:                 "fulltext",
			condition:            predicate.Span().Attr("note").Fulltext("needle"),
			conditionSQLFragment: "hasAllTokens(lower(",
		},
		{
			name:                 "phrase",
			condition:            predicate.Span().Attr("note").Phrase("needle", "word"),
			conditionSQLFragment: "hasSubstr(tokens(lower(",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// The filter names the level of the attribute and joins the condition with AND,
			// which is the form that the index narrows.
			query := filterQuery(t, predicate.And(
				predicate.Resource().Service.Eq(textIndexServiceName),
				test.condition,
			), start.Add(-time.Minute), start.Add(time.Minute))
			foundTraceIDs, _, err := storage.findTraceIDs(ctx, *query)
			require.NoError(t, err)
			require.Equal(t, []pcommon.TraceID{textIndexTraceID(needleIndex)}, foundTraceIDs)

			// The query log holds the statement that the reader sent, with its bound values
			// written into it, so the plan below is the plan of that statement.
			require.NoError(t, conn.Exec(ctx, "SYSTEM FLUSH LOGS"))
			var emittedQuery string
			require.NoError(t, conn.QueryRow(ctx, `
SELECT query
FROM system.query_log
WHERE type = 'QueryFinish' AND current_database = ? AND position(query, ?) > 0 AND position(query, 'system.query_log') = 0
ORDER BY event_time_microseconds DESC
LIMIT 1`, database, test.conditionSQLFragment).Scan(&emittedQuery))

			var planJSON string
			require.NoError(t, conn.QueryRow(ctx, "EXPLAIN json = 1, indexes = 1 "+emittedQuery).Scan(&planJSON))
			t.Logf("plan of the emitted query:\n%s", planJSON)
			var plans []struct {
				Plan queryPlanNode `json:"Plan"`
			}
			require.NoError(t, json.Unmarshal([]byte(planJSON), &plans))
			require.Len(t, plans, 1)
			skipIndexes := plans[0].Plan.skipIndexes()
			// The condition names one indexed expression, and the other indexes of the table
			// are on columns that the filter does not read.
			require.Len(t, skipIndexes, 1)
			assert.Greater(t, skipIndexes[0].InitialGranules, 1, "the spans must fill several granules, or the plan cannot show that the index excluded any")
			assert.Equal(t, 1, skipIndexes[0].SelectedGranules, "the index must select only the granule of the one matching span")
		})
	}
}

// TestClickHouseWriteIdempotency checks the Writer contract: a retried write
// stores each span once, whatever the batch boundaries, and two spans that share
// a span ID but differ in content stay distinct.
func TestClickHouseWriteIdempotency(t *testing.T) {
	SkipUnlessEnv(t, StorageClickHouse)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	s := &ClickHouseStorageIntegration{
		StorageIntegration: StorageIntegration{
			Capabilities: capabilities.ClickHouse(),
		},
	}
	s.initialize(t, "jaeger", "nested", nil)
	t.Cleanup(func() { s.cleanUp(t) })
	ctx := context.Background()

	trace := idempotencyTrace()
	// The first delivery carries the whole trace. The retries then split,
	// reorder and recombine it, so apart from the final exact repeat no retry
	// repeats an insert block: ClickHouse's insert-block deduplication cannot be
	// what collapses them, only the content hash of the rows can.
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, trace))                 // [0 1 2]
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, subTrace(trace, 1)))    // [1]
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, subTrace(trace, 2, 0))) // [2 0]
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, subTrace(trace, 0)))    // [0]
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, subTrace(trace, 2)))    // [2]
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, trace))                 // [0 1 2], the exact first batch
	require.NoError(t, s.TraceWriter.WriteTraces(ctx, ptrace.NewTraces()))

	iterTraces := s.TraceReader.GetTraces(ctx, tracestore.GetTraceParams{
		TraceID: jptrace.GetTraceID(trace),
	})
	traces, err := jiter.CollectWithErrors(jptrace.AggregateTraces(iterTraces))
	require.NoError(t, err)
	require.Len(t, traces, 1)
	actual := traces[0]
	require.Equal(t, 3, actual.SpanCount(), "each span must be stored once")

	type spanKey struct {
		id   pcommon.SpanID
		name string
		kind ptrace.SpanKind
	}
	seen := map[spanKey]int{}
	for _, span := range jptrace.SpanIter(actual) {
		seen[spanKey{id: span.SpanID(), name: span.Name(), kind: span.Kind()}]++
	}
	require.Equal(t, map[spanKey]int{
		{id: spanID(1), name: "shared", kind: ptrace.SpanKindServer}:   1,
		{id: spanID(1), name: "shared", kind: ptrace.SpanKindClient}:   1,
		{id: spanID(2), name: "unique", kind: ptrace.SpanKindInternal}: 1,
	}, seen)

	// The rows were really inserted more than once; FINAL is what collapses
	// them. A background merge may already have collapsed some parts, so the
	// physical count is a lower bound while the FINAL count is exact.
	conn := s.newConn(t)
	var physical, collapsed uint64
	require.NoError(t, conn.QueryRow(ctx, "SELECT count() FROM spans").Scan(&physical))
	require.NoError(t, conn.QueryRow(ctx, "SELECT count() FROM spans FINAL").Scan(&collapsed))
	t.Logf("physical rows=%d, rows after FINAL=%d", physical, collapsed)
	require.GreaterOrEqual(t, physical, uint64(3))
	require.Equal(t, uint64(3), collapsed)
}

// newConn opens a second connection to the test database, for assertions on the
// rows the writer stored rather than on what the reader returns.
func (s *ClickHouseStorageIntegration) newConn(t *testing.T) driver.Conn {
	t.Helper()
	basic := s.config.Auth.Basic.Get()
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: s.config.Addresses,
		Auth: clickhouse.Auth{
			Database: s.config.Database,
			Username: basic.Username,
			Password: string(basic.Password),
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return conn
}

// subTrace returns the spans of trace at indexes, with their resource and scope.
func subTrace(trace ptrace.Traces, indexes ...int) ptrace.Traces {
	out := ptrace.NewTraces()
	srcRS := trace.ResourceSpans().At(0)
	dstRS := out.ResourceSpans().AppendEmpty()
	srcRS.Resource().CopyTo(dstRS.Resource())
	srcSS := srcRS.ScopeSpans().At(0)
	dstSS := dstRS.ScopeSpans().AppendEmpty()
	srcSS.Scope().CopyTo(dstSS.Scope())
	for _, i := range indexes {
		srcSS.Spans().At(i).CopyTo(dstSS.Spans().AppendEmpty())
	}
	return out
}

func spanID(v byte) pcommon.SpanID {
	var id pcommon.SpanID
	id[7] = v
	return id
}

// idempotencyTrace builds one trace of three spans: two that share a span ID,
// as a client and a server span of one request do, and one with its own ID.
func idempotencyTrace() ptrace.Traces {
	trace := ptrace.NewTraces()
	rs := trace.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "idempotency-service")
	ss := rs.ScopeSpans().AppendEmpty()
	ss.Scope().SetName("idempotency-scope")

	var traceID pcommon.TraceID
	traceID[15] = 0x42
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(id byte, name string, kind ptrace.SpanKind, offset time.Duration) {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(traceID)
		span.SetSpanID(spanID(id))
		span.SetName(name)
		span.SetKind(kind)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start.Add(offset)))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(offset + time.Second)))
	}
	add(1, "shared", ptrace.SpanKindServer, 0)
	add(1, "shared", ptrace.SpanKindClient, 0)
	add(2, "unique", ptrace.SpanKindInternal, time.Second)
	return trace
}
