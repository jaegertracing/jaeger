// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/template"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.uber.org/zap"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore/metricstoremetrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore/spanstoremetrics"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/tracestoremetrics"
	chdepstore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/depstore"
	chmetricstore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
	chtracestore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

const (
	// localTableSuffix is the suffix of the name of a storage table under the distributed layout.
	localTableSuffix = "_local"

	dependenciesTable = "dependencies"
)

var (
	_ io.Closer                  = (*Factory)(nil)
	_ depstore.Factory           = (*Factory)(nil)
	_ tracestore.Factory         = (*Factory)(nil)
	_ storage.MetricStoreFactory = (*Factory)(nil)
	_ storage.Purger             = (*Factory)(nil)
)

// schemaTemplateParams is what the CREATE TABLE and materialized-view templates under
// sql/ are rendered with.
type schemaTemplateParams struct {
	// TTLSeconds is the retention of spans and trace_id_timestamps; zero renders no TTL clause.
	TTLSeconds int64
	// MergeTree is the ENGINE clause body of the tables that hold raw rows.
	MergeTree string
	// ReplacingMergeTree is the ENGINE clause body of the spans table, whose rows
	// collapse on their sort key.
	ReplacingMergeTree string
	// AggregatingMergeTree is the ENGINE clause body of the derived tables, whose rows
	// collapse on their sort key.
	AggregatingMergeTree string
	// HoistedColumns holds the hoisted columns of the spans table. The template renders the
	// definition of each and, for a column with a text index, the definition of the index.
	HoistedColumns []chtracestore.HoistedColumn
	// LocalTableSuffix is "_local" under the distributed layout (table_engine.cluster
	// set), "" otherwise. The tables and the views take it in every table name, so that
	// the views attach to the storage tables.
	LocalTableSuffix string
	// layout is the layout of the typed attribute groups of the spans table. The templates
	// reach it through the methods below.
	layout chtracestore.AttributeLayout
}

// ColumnTypeFn is the template function that renders the type of the column of an attribute
// group of the given type, such as bool.
func (p schemaTemplateParams) ColumnTypeFn(attributeType chtracestore.AttributeType) (string, error) {
	if !attributeType.Valid() {
		return "", fmt.Errorf("%q is not a type of attribute group", attributeType)
	}
	return p.layout.ColumnTypeSQL(attributeType), nil
}

// KeysFn is the template function that renders the keys of the attribute group of the given
// level and type, such as resource and bool.
func (p schemaTemplateParams) KeysFn(level expression.Level, attributeType chtracestore.AttributeType) (string, error) {
	group, err := chtracestore.NewAttributeGroup(level, attributeType)
	if err != nil {
		return "", err
	}
	return p.layout.KeysSQL(group), nil
}

// distributedTableParams is what create_distributed_table.sql is rendered with, once per
// public name in the schema, under the distributed layout.
type distributedTableParams struct {
	// Table is the public name.
	Table string
	// LocalTable is the storage table that Table forwards to, Table with the schema's
	// "_local" suffix.
	LocalTable string
	// Cluster is table_engine.cluster.name.
	Cluster string
	// ShardingKey is the expression Distributed(...) shards inserts by, or "" for a table
	// whose rows don't belong to one trace or one point in time, which needs none.
	ShardingKey string
}

type schemaStatement struct {
	name  string
	query string
}

type schemaBuilder struct {
	statements []schemaStatement
}

// newSchemaBuilder renders the statements that create the schema, for the attribute layout
// and the hoisted columns that the factory resolved from cfg, and cfg's own TableEngine.
func newSchemaBuilder(
	cfg Configuration,
	layout chtracestore.AttributeLayout,
	hoistedColumns []chtracestore.HoistedColumn,
) (*schemaBuilder, error) {
	engineClauses := make(map[engineFamily]string, 3)
	for _, family := range []engineFamily{mergeTreeFamily, replacingMergeTreeFamily, aggregatingMergeTreeFamily} {
		clause, err := cfg.TableEngine.engineClause(family)
		if err != nil {
			return nil, err
		}
		engineClauses[family] = clause
	}
	cluster, err := cfg.TableEngine.clusterConfig()
	if err != nil {
		return nil, err
	}
	suffix := ""
	if cluster != nil {
		suffix = localTableSuffix
	}
	params := schemaTemplateParams{
		layout:               layout,
		TTLSeconds:           int64(cfg.TTL / time.Second),
		MergeTree:            engineClauses[mergeTreeFamily],
		ReplacingMergeTree:   engineClauses[replacingMergeTreeFamily],
		AggregatingMergeTree: engineClauses[aggregatingMergeTreeFamily],
		HoistedColumns:       hoistedColumns,
		LocalTableSuffix:     suffix,
	}
	// Every statement is rendered as a template, and one without template actions renders
	// to itself. The materialized views carry no engine of their own, because each writes
	// TO its target table.
	//
	// publicName is the name that the reader and the writers use for a table, such as
	// spans; it is empty for a materialized view. When TableEngine.Cluster is set, query
	// creates the storage table as <publicName>_local, and a Distributed table named
	// publicName is created after it. shardingKey is set only for a table whose rows belong to one trace
	// or one point in time.
	schema := []struct {
		name        string
		query       string
		publicName  string
		shardingKey string
	}{
		{"spans table", sql.CreateSpansTable, spansTable, "cityHash64(trace_id)"},
		{"services table", sql.CreateServicesTable, "services", ""},
		{"services materialized view", sql.CreateServicesMaterializedView, "", ""},
		{"operations table", sql.CreateOperationsTable, "operations", ""},
		{"operations materialized view", sql.CreateOperationsMaterializedView, "", ""},
		{"trace id timestamps table", sql.CreateTraceIDTimestampsTable, "trace_id_timestamps", "cityHash64(trace_id)"},
		{"trace id timestamps materialized view", sql.CreateTraceIDTimestampsMaterializedView, "", ""},
		{"attribute metadata table", sql.CreateAttributeMetadataTable, "attribute_metadata", ""},
		{"attribute metadata materialized view", sql.CreateAttributeMetadataMaterializedView, "", ""},
		{"event attribute metadata materialized view", sql.CreateEventAttributeMetadataMaterializedView, "", ""},
		{"link attribute metadata materialized view", sql.CreateLinkAttributeMetadataMaterializedView, "", ""},
		{"dependencies table", sql.CreateDependenciesTable, dependenciesTable, "cityHash64(timestamp)"},
	}
	builder := &schemaBuilder{}
	for _, s := range schema {
		query, err := loadTemplate(s.name, s.query, params)
		if err != nil {
			return nil, err
		}
		builder.statements = append(builder.statements, schemaStatement{name: s.name, query: query})
		if cluster != nil && s.publicName != "" {
			name := strings.TrimSuffix(s.name, "table") + "distributed table"
			distributedQuery, err := loadTemplate(name, sql.CreateDistributedTable, distributedTableParams{
				Table:       s.publicName,
				LocalTable:  s.publicName + suffix,
				Cluster:     cluster.Name,
				ShardingKey: s.shardingKey,
			})
			if err != nil {
				return nil, err
			}
			builder.statements = append(builder.statements, schemaStatement{name: name, query: distributedQuery})
		}
	}
	return builder, nil
}

func (b *schemaBuilder) build(ctx context.Context, conn driver.Conn) error {
	for _, statement := range b.statements {
		if err := conn.Exec(ctx, statement.query); err != nil {
			return fmt.Errorf("failed to create %s: %w", statement.name, err)
		}
	}
	return nil
}

type Factory struct {
	config Configuration
	telset telemetry.Settings
	conn   driver.Conn
	// hoistedColumns holds the configured hoisted columns. It is set only after the startup
	// check passes, which is what lets the reader search them.
	hoistedColumns []chtracestore.HoistedColumn
	// attributeLayout is the configured layout of the typed attribute groups, set with
	// hoistedColumns.
	attributeLayout chtracestore.AttributeLayout
	// deduplicateSpans is set when the spans table engine supports FINAL, which is what
	// collapses the rows of a retried write.
	deduplicateSpans bool
	// spansHasSpanHash is set when the spans table has the span_hash column, which the
	// writer needs for idempotent writes. A legacy table without it still accepts writes,
	// just without deduplication.
	spansHasSpanHash bool
}

func NewFactory(ctx context.Context, cfg Configuration, telset telemetry.Settings) (*Factory, error) {
	layout, err := cfg.attributeLayout()
	if err != nil {
		return nil, err
	}
	hoistedColumns, err := newHoistedColumns(cfg.HoistedAttributes, layout)
	if err != nil {
		return nil, err
	}
	var builder *schemaBuilder
	if cfg.CreateSchema {
		if cfg.TableEngine.Cluster.HasValue() && cfg.TableEngine.MergeTree.HasValue() {
			telset.Logger.Warn("table_engine.cluster is set with merge_tree: the data has no second copy, " +
				"and a node that is down affects every shard, not only its own (RFC 0022 §6.8)")
		}
		builder, err = newSchemaBuilder(cfg, layout, hoistedColumns)
		if err != nil {
			return nil, err
		}
	}

	f := &Factory{
		config: cfg,
		telset: telset,
	}
	opts := &clickhouse.Options{
		Protocol: getProtocol(f.config.Protocol),
		Addr:     f.config.Addresses,
		Auth: clickhouse.Auth{
			Database: f.config.Database,
		},
		DialTimeout: f.config.DialTimeout,
	}
	basicAuth := f.config.Auth.Basic.Get()
	if basicAuth != nil {
		opts.Auth.Username = basicAuth.Username
		opts.Auth.Password = string(basicAuth.Password)
	}
	if tlsCfg := f.config.TLS.Get(); tlsCfg != nil {
		loaded, tlsErr := tlsCfg.LoadTLSConfig(ctx)
		if tlsErr != nil {
			return nil, fmt.Errorf("failed to load TLS configuration: %w", tlsErr)
		}
		opts.TLS = loaded
	}
	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create ClickHouse connection: %w", err)
	}

	success := false
	defer func() {
		if !success {
			_ = conn.Close()
		}
	}()

	if err = conn.Ping(ctx); err != nil {
		return nil, fmt.Errorf("failed to ping ClickHouse: %w", err)
	}

	// The layout is checked before the schema is created, because CREATE TABLE IF NOT EXISTS
	// leaves a table of the other layout as it is, and a view that is created over that table
	// fails with an error that does not name the layout. A table that does not exist passes.
	if err := checkAttributeLayout(ctx, conn, layout); err != nil {
		return nil, err
	}

	if builder != nil {
		if err := builder.build(ctx, conn); err != nil {
			return nil, err
		}
	}

	// The hoisted columns are checked whether or not the schema was just built, because
	// CREATE TABLE IF NOT EXISTS leaves an existing table as it is.
	if err := checkHoistedColumns(ctx, conn, hoistedColumns); err != nil {
		return nil, err
	}

	// CREATE TABLE IF NOT EXISTS leaves an existing table as it is, so the engine of the
	// spans table decides whether FINAL, and with it the collapse of retried writes, is
	// available. A probe error (for example ACCESS_DENIED when the collector credential
	// cannot read the spans table) must not block writer creation: writers only need to
	// insert, while readers need FINAL. Log a warning and disable deduplication instead.
	deduplicateSpans, spansExists, probeErr := spansSupportFinal(ctx, conn)
	if probeErr != nil {
		telset.Logger.Warn("could not determine whether the spans table supports FINAL: " +
			probeErr.Error() + "; retried writes are not deduplicated")
		deduplicateSpans = false
		spansExists = true
	}
	if spansExists && !deduplicateSpans {
		telset.Logger.Warn("the spans table does not use a ReplacingMergeTree engine: " +
			"retried writes are stored more than once. Recreate the table with the current schema " +
			"to make writes idempotent")
	}

	// The writer needs span_hash for idempotent writes. Probe whether the column exists,
	// so writes to a legacy table without it still succeed (without deduplication).
	spansHasSpanHash, err := spansHasSpanHashColumn(ctx, conn)
	if err != nil {
		telset.Logger.Warn("could not determine whether the spans table has span_hash: " +
			err.Error() + "; writes assume the column is absent")
		spansHasSpanHash = false
	}

	success = true
	f.conn = newDeadlineHidingConn(conn, opts.Protocol)
	f.hoistedColumns = hoistedColumns
	f.attributeLayout = layout
	f.deduplicateSpans = deduplicateSpans
	f.spansHasSpanHash = spansHasSpanHash
	return f, nil
}

// spansFinalProbe asks the server whether the spans table accepts FINAL. It reads no
// rows, but the query is planned against every table it reaches, including the storage
// tables of a Distributed table on remote shards.
const spansFinalProbe = "SELECT 1 FROM " + spansTable + " FINAL LIMIT 0"

// spansFinalCheckTimeout bounds the lookup and the probe, so a shard that accepts the
// connection but never answers cannot block startup forever.
const spansFinalCheckTimeout = 30 * time.Second

// spansSupportFinal reports whether the spans table exists and whether FINAL can be
// used on it. FINAL is what collapses the rows of a retried write in a
// ReplacingMergeTree, and no other engine of the schema supports it.
//
// The capability is probed rather than inferred from the engine of the spans table,
// because under the Distributed layout the rows live in spans_local on the shards:
// the coordinator need not hold that table, and a shard may run another engine. The
// probe reaches whatever the Distributed table forwards to, and ClickHouse rejects it
// as ILLEGAL_FINAL if any table it reaches does not support FINAL. An engine that
// cannot be determined is an error, not silently "unsupported".
var spansSupportFinal = func(ctx context.Context, conn driver.Conn) (supported, exists bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, spansFinalCheckTimeout)
	defer cancel()
	exists, err = spansTableExists(ctx, conn)
	if err != nil || !exists {
		return false, exists, err
	}
	probeErr := conn.Exec(ctx, spansFinalProbe)
	if probeErr == nil {
		return true, true, nil
	}
	var exception *clickhouse.Exception
	if errors.As(probeErr, &exception) && exception.Code == 181 { // ILLEGAL_FINAL
		return false, true, nil
	}
	return false, true, fmt.Errorf(
		"failed to determine whether the spans table supports FINAL within %s, "+
			"check that it is reachable and readable: %w", spansFinalCheckTimeout, probeErr)
}

// spansHasSpanHashColumn reports whether the spans table has the span_hash column.
// It probes with a no-op SELECT that returns no rows but validates the column name.
var spansHasSpanHashColumn = func(ctx context.Context, conn driver.Conn) (bool, error) {
	const probe = "SELECT span_hash FROM " + spansTable + " LIMIT 0"
	err := conn.Exec(ctx, probe)
	if err == nil {
		return true, nil
	}
	var exception *clickhouse.Exception
	if errors.As(err, &exception) {
		// Code 47 is ClickHouse's UNKNOWN_COLUMN: the table exists but lacks span_hash.
		if exception.Code == 47 {
			return false, nil
		}
	}
	return false, fmt.Errorf("failed to determine whether the spans table has span_hash: %w", err)
}

// spansTableExists reports whether the public spans table exists in the current
// database. It reads only the coordinator, which is enough to tell a missing table from
// a probe that failed.
func spansTableExists(ctx context.Context, conn driver.Conn) (bool, error) {
	rows, err := conn.Query(ctx, sql.SelectTableEngines, spansTable, spansTable+localTableSuffix)
	if err != nil {
		return false, fmt.Errorf("failed to read the engine of the spans table: %w", err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var name, engine string
		if err := rows.Scan(&name, &engine); err != nil {
			return false, fmt.Errorf("failed to read the engine of the spans table: %w", err)
		}
		if name == spansTable {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("failed to read the engine of the spans table: %w", err)
	}
	return found, nil
}

func (f *Factory) CreateTraceReader() (tracestore.Reader, error) {
	// The line is logged here and not in NewFactory, because a factory built for a metric
	// backend creates no trace reader, so nothing searches the columns that its line would
	// list. The line is logged for an empty list as well, so that an operator who configured
	// hoisted attributes and sees an empty list knows that the configuration did not reach the
	// factory.
	f.telset.Logger.Info("hoisted columns that the trace reader searches", zap.Objects("hoisted_columns", f.hoistedColumns))
	reader := chtracestore.NewReader(f.conn, f.attributeLayout, chtracestore.ReaderConfig{
		HoistedColumns:                f.hoistedColumns,
		DefaultSearchDepth:            f.config.DefaultSearchDepth,
		MaxSearchDepth:                f.config.MaxSearchDepth,
		AttributeMetadataCacheTTL:     f.config.AttributeMetadataCacheTTL,
		AttributeMetadataCacheMaxSize: f.config.AttributeMetadataCacheMaxSize,
		SkipDeduplication:             !f.deduplicateSpans,
	}, f.telset)
	return tracestoremetrics.NewReaderDecorator(reader, f.telset.Metrics), nil
}

func (f *Factory) CreateTraceWriter() (tracestore.Writer, error) {
	return chtracestore.NewWriter(f.conn, f.attributeLayout, f.tableWriteMetrics(spansTable), f.spansHasSpanHash), nil
}

func (f *Factory) CreateDependencyReader() (depstore.Reader, error) {
	return chdepstore.NewDependencyReader(f.conn), nil
}

func (f *Factory) CreateDependencyWriter() (depstore.Writer, error) {
	return chdepstore.NewDependencyWriter(f.conn, f.tableWriteMetrics(dependenciesTable)), nil
}

// tableWriteMetrics returns the write metrics of one ClickHouse table. The table is a label
// and not a part of the metric name, so that one query covers the writers of all tables.
func (f *Factory) tableWriteMetrics(table string) *spanstoremetrics.WriteMetrics {
	return spanstoremetrics.NewWriter(f.telset.Metrics.Namespace(metrics.NSOptions{
		Tags: map[string]string{"table": table},
	}), "")
}

func (f *Factory) CreateMetricsReader() (metricstore.Reader, error) {
	return metricstoremetrics.NewReaderDecorator(
		chmetricstore.NewReader(f.conn, !f.deduplicateSpans),
		f.telset.Metrics,
	), nil
}

func (f *Factory) Close() error {
	return f.conn.Close()
}

// Purge removes the rows of the tables that Jaeger writes and reads. Under the distributed
// layout it truncates each Distributed table and then its storage table, because the first
// statement removes only the rows that the Distributed table still holds in its queue for the
// shards, and the second removes the rows that the shards already store.
func (f *Factory) Purge(ctx context.Context) error {
	tables := []struct {
		name  string
		query string
	}{
		{"spans", sql.TruncateSpans},
		{"services", sql.TruncateServices},
		{"operations", sql.TruncateOperations},
		{"trace_id_timestamps", sql.TruncateTraceIDTimestamps},
		{"attribute_metadata", sql.TruncateAttributeMetadata},
		{"dependencies", sql.TruncateDependencies},
	}

	for _, table := range tables {
		statements := []string{table.query}
		if f.config.TableEngine.Cluster.HasValue() {
			// Every statement ends with the public name of its table, so the suffix turns it
			// into the statement for the storage table.
			statements = append(statements, table.query+localTableSuffix)
		}
		for _, statement := range statements {
			if err := f.conn.Exec(ctx, statement); err != nil {
				return fmt.Errorf("failed to purge %s: %w", table.name, err)
			}
		}
	}
	return nil
}

func getProtocol(protocol string) clickhouse.Protocol {
	if protocol == "http" {
		return clickhouse.HTTP
	}
	return clickhouse.Native
}

// loadTemplate is defined as a variable to allow overriding it in tests.
var loadTemplate func(name, tmplBody string, data any) (string, error) = loadTemplateImpl

func loadTemplateImpl(name, tmplBody string, data any) (string, error) {
	tmpl, err := template.New(name).Parse(tmplBody)
	if err != nil {
		return "", fmt.Errorf("failed to parse %s template: %w", name, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute %s template: %w", name, err)
	}
	return buf.String(), nil
}
