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
	"github.com/golang-migrate/migrate/v4"
	clickhousemigrate "github.com/golang-migrate/migrate/v4/database/clickhouse"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/basicauthextension"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/confmap/confmaptest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
	ch "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
	chsql "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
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
		"spans":               "ReplicatedMergeTree",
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
			"spans_local":               "ReplicatedMergeTree",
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
	if ClickHouseClusterName() != "" {
		s.Capabilities = s.Capabilities.WithoutRepeatableReads()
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

func TestClickHouseMigrationSmoke(t *testing.T) {
	SkipUnlessEnv(t, StorageClickHouse)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})

	cfg := ch.DefaultConfiguration()
	cfg.Addresses = []string{"127.0.0.1:9000"}
	cfg.Database = "jaeger_smoke_test"
	cfg.CreateSchema = true
	cfg.Auth = ch.Authentication{
		Basic: configoptional.Some(basicauthextension.ClientAuthSettings{
			Username: "default",
			Password: "password",
		}),
	}

	opts, err := ch.Options(context.Background(), cfg)
	require.NoError(t, err)

	adminCfg := cfg
	adminCfg.Database = "default"
	adminOpts, err := ch.Options(context.Background(), adminCfg)
	require.NoError(t, err)
	adminDB := clickhouse.OpenDB(adminOpts)
	t.Cleanup(func() {
		_ = adminDB.Close()
	})

	ctx := context.Background()
	_, err = adminDB.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS jaeger_smoke_test")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := adminDB.ExecContext(context.Background(), "DROP DATABASE IF EXISTS jaeger_smoke_test")
		require.NoError(t, dropErr)
	})

	smokeDB := clickhouse.OpenDB(opts)
	defer smokeDB.Close()

	dropAll := func() {
		for _, stmt := range ch.DropSchemaObjectsStatements {
			_, err := smokeDB.ExecContext(ctx, stmt)
			require.NoError(t, err)
		}
	}

	// 1. Clean up any existing objects
	dropAll()

	// 2. Apply v001 migration directly
	migrateDB := clickhouse.OpenDB(opts)
	defer migrateDB.Close()
	sourceDriver, err := iofs.New(chsql.MigrationFiles, ".")
	require.NoError(t, err)
	dbDriver, err := clickhousemigrate.WithInstance(migrateDB, &clickhousemigrate.Config{
		DatabaseName:          cfg.Database,
		MultiStatementEnabled: true,
	})
	require.NoError(t, err)
	m, err := migrate.NewWithInstance("iofs", sourceDriver, "clickhouse", dbDriver)
	require.NoError(t, err)
	err = m.Migrate(1)
	require.NoError(t, err)
	sourceErr, dbErr := m.Close()
	require.NoError(t, sourceErr)
	require.NoError(t, dbErr)

	// 3. Upgrade to latest version (v002) via NewFactory with CreateSchema: true
	f, err := ch.NewFactory(ctx, cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// 4. Dump schema DDL using SHOW CREATE TABLE
	migratedDDLs := make(map[string]string)
	for _, obj := range ch.SchemaObjects {
		var ddl string
		err := smokeDB.QueryRowContext(ctx, "SHOW CREATE TABLE "+obj).Scan(&ddl)
		require.NoError(t, err, "failed to SHOW CREATE TABLE for %s after migration", obj)
		migratedDDLs[obj] = ddl
	}

	// 5. Drop all objects
	dropAll()

	// 6. Recreate directly with the schema baseline
	baselineStmts, err := ch.BaselineSchemaStatements()
	require.NoError(t, err)
	for _, stmt := range baselineStmts {
		_, err := smokeDB.ExecContext(ctx, stmt)
		require.NoError(t, err, "failed to execute baseline statement: %s", stmt)
	}

	// 7. Dump schema DDL using SHOW CREATE TABLE and assert exact match
	for _, obj := range ch.SchemaObjects {
		var baselineDDL string
		err := smokeDB.QueryRowContext(ctx, "SHOW CREATE TABLE "+obj).Scan(&baselineDDL)
		require.NoError(t, err, "failed to SHOW CREATE TABLE for %s after baseline creation", obj)
		assert.Equal(t, baselineDDL, migratedDDLs[obj], "schema mismatch for object %s", obj)
	}
}
