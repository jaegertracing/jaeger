// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/basicauthextension"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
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
	// The compose file runs a single replica with an embedded Keeper, so this suite creates
	// the schema with the replicated engines, and requireReplicatedTables checks that it did.
	// The e2e suite creates the local engines through cmd/jaeger/config-clickhouse.yaml; in CI
	// the two suites run in separate containers, and against one shared server whichever
	// suite creates the tables first fixes their engine, which the check then reports.
	cfg.TableEngine = ch.TableEngine{
		Replicated: configoptional.Some(ch.ReplicatedEngine{
			KeeperPath:  "/clickhouse/tables/{shard}/{database}/{table}",
			ReplicaName: "{replica}",
		}),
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
	requireReplicatedTables(t, cfg)

	s.TraceReader, err = f.CreateTraceReader()
	require.NoError(t, err)
	s.TraceWriter, err = f.CreateTraceWriter()
	require.NoError(t, err)
	s.DependencyReader, err = f.CreateDependencyReader()
	require.NoError(t, err)
	s.DependencyWriter, err = f.CreateDependencyWriter()
	require.NoError(t, err)
}

// requireReplicatedTables asserts that every table the factory created carries a Replicated*
// engine. Every CREATE TABLE is IF NOT EXISTS, so without this check a schema rendered with
// the local engines would pass the suite unnoticed.
func requireReplicatedTables(t *testing.T, cfg ch.Configuration) {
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
	require.Equal(t, map[string]string{
		"attribute_metadata":  "ReplicatedAggregatingMergeTree",
		"dependencies":        "ReplicatedMergeTree",
		"operations":          "ReplicatedAggregatingMergeTree",
		"services":            "ReplicatedAggregatingMergeTree",
		"spans":               "ReplicatedMergeTree",
		"trace_id_timestamps": "ReplicatedAggregatingMergeTree",
	}, engines)
}

// testTraceIDTimestamps checks that trace_id_timestamps records the end of the
// latest-finishing span as the trace end.
func (s *ClickHouseStorageIntegration) testTraceIDTimestamps(t *testing.T) {
	defer s.cleanUp(t)
	ctx := context.Background()
	writer, reader := s.TraceWriter, s.TraceReader

	const service = "trace-id-timestamps-service"
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	type span struct {
		start    time.Duration
		duration time.Duration
	}
	tests := []struct {
		name    string
		traceID pcommon.TraceID
		spans   []span
		end     time.Duration
	}{
		{
			name:    "single span",
			traceID: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x7e, 1}),
			spans:   []span{{start: 0, duration: 5 * time.Second}},
			end:     5 * time.Second,
		},
		{
			// The span that finishes last is not the one that starts last.
			name:    "multiple spans",
			traceID: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x7e, 2}),
			spans: []span{
				{start: 0, duration: 10 * time.Second},
				{start: 1 * time.Second, duration: 2 * time.Second},
				{start: 3 * time.Second, duration: 1 * time.Second},
			},
			end: 10 * time.Second,
		},
		{
			// The span ends after the last instant DateTime64(9) can hold, so its
			// start stands in for the end instead of failing the insert.
			name:    "span ending past DateTime64 range",
			traceID: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x7e, 3}),
			spans:   []span{{start: 0, duration: time.Date(2263, 1, 1, 0, 0, 0, 0, time.UTC).Sub(base)}},
			end:     0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := ptrace.NewTraces()
			rs := td.ResourceSpans().AppendEmpty()
			rs.Resource().Attributes().PutStr("service.name", service)
			ss := rs.ScopeSpans().AppendEmpty()
			for i, sp := range tt.spans {
				otelSpan := ss.Spans().AppendEmpty()
				otelSpan.SetTraceID(tt.traceID)
				otelSpan.SetSpanID(pcommon.SpanID([8]byte{0, 0, 0, 0, 0, 0, tt.traceID[15], byte(i + 1)}))
				otelSpan.SetName("op")
				otelSpan.SetStartTimestamp(pcommon.NewTimestampFromTime(base.Add(sp.start)))
				otelSpan.SetEndTimestamp(pcommon.NewTimestampFromTime(base.Add(sp.start + sp.duration)))
			}
			require.NoError(t, writer.WriteTraces(ctx, td))

			var found []tracestore.FoundTraceID
			for chunk, err := range reader.FindTraceIDs(ctx, tracestore.TraceQueryParams{
				ServiceName:  service,
				Attributes:   pcommon.NewMap(),
				StartTimeMin: base.Add(-time.Minute),
				StartTimeMax: base.Add(time.Minute),
				SearchDepth:  10,
			}) {
				require.NoError(t, err)
				for _, id := range chunk.Results {
					if id.TraceID == tt.traceID {
						found = append(found, id)
					}
				}
			}
			require.Len(t, found, 1)
			assert.Equal(t, base, found[0].Start.UTC())
			assert.Equal(t, base.Add(tt.end), found[0].End.UTC())
		})
	}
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
	t.Run("TraceIDTimestamps", s.testTraceIDTimestamps)
}

func TestClickHouseStorage(t *testing.T) {
	runClickHouseStorageSuite(t, "jaeger", "nested", nil)
}

// runClickHouseStorageSuiteWithLayout runs the storage suite against a database that it
// creates anew, whose tables are in attributeLayout and have the hoisted columns. Each such
// run needs a database of its own, because the backend neither adds a column to an existing
// table nor converts its layout.
func runClickHouseStorageSuiteWithLayout(t *testing.T, database string, attributeLayout string) {
	SkipUnlessEnv(t, StorageClickHouse)
	RecreateClickHouseDatabase(t, database)
	runClickHouseStorageSuite(t, database, attributeLayout, ClickHouseHoistedAttributes)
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
			foundTraceIDs, _, err := storage.findPaginatedTraceIDs(ctx, *query)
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
