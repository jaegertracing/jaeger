// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"bytes"
	"context"
	dbsql "database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/cenkalti/backoff/v7"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	clickhousemigrate "github.com/golang-migrate/migrate/v4/database/clickhouse"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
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
	chsql "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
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

var (
	newSourceDriver    = iofs.New
	newDatabaseDriver  = clickhousemigrate.WithInstance
	newMigrateInstance = migrate.NewWithInstance
)

type schemaBuilder struct {
	cfg                    Configuration
	opts                   *clickhouse.Options
	backoffInitialInterval time.Duration
	backoffMaxElapsedTime  time.Duration
}

func newSchemaBuilder(cfg Configuration, opts *clickhouse.Options) *schemaBuilder {
	return &schemaBuilder{
		cfg:                    cfg,
		opts:                   opts,
		backoffInitialInterval: 100 * time.Millisecond,
		backoffMaxElapsedTime:  15 * time.Second,
	}
}

type migrationBodyGate struct {
	mu        sync.Mutex
	cond      *sync.Cond
	activeVer uint
	failed    bool
	closed    bool
}

func newMigrationBodyGate() *migrationBodyGate {
	g := &migrationBodyGate{}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *migrationBodyGate) reset() {
	g.mu.Lock()
	g.activeVer = 0
	g.failed = false
	g.closed = false
	g.cond.Broadcast()
	g.mu.Unlock()
}

func (g *migrationBodyGate) allow(version uint) {
	g.mu.Lock()
	if version > g.activeVer {
		g.activeVer = version
		g.cond.Broadcast()
	}
	g.mu.Unlock()
}

func (g *migrationBodyGate) waitTurn(version uint) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for version > g.activeVer && !g.failed && !g.closed {
		g.cond.Wait()
	}
	if g.failed || g.closed {
		return io.EOF
	}
	return nil
}

func (g *migrationBodyGate) migrationFailed() {
	g.mu.Lock()
	g.failed = true
	g.cond.Broadcast()
	g.mu.Unlock()
}

func (g *migrationBodyGate) close() {
	g.mu.Lock()
	g.closed = true
	g.cond.Broadcast()
	g.mu.Unlock()
}

type gatedSourceDriver struct {
	source.Driver
	gate *migrationBodyGate
}

func (s *gatedSourceDriver) ReadUp(version uint) (io.ReadCloser, string, error) {
	rc, id, err := s.Driver.ReadUp(version)
	if err != nil {
		return nil, "", err
	}
	return &gatedReadCloser{
		rc:      rc,
		version: version,
		gate:    s.gate,
	}, id, nil
}

type gatedReadCloser struct {
	rc      io.ReadCloser
	version uint
	gate    *migrationBodyGate
	waited  bool
}

func (g *gatedReadCloser) Read(p []byte) (n int, err error) {
	if !g.waited {
		if err := g.gate.waitTurn(g.version); err != nil {
			return 0, err
		}
		g.waited = true
	}
	return g.rc.Read(p)
}

func (g *gatedReadCloser) Close() error {
	return g.rc.Close()
}

type drainingDatabaseDriver struct {
	database.Driver
	gate *migrationBodyGate
}

func (d *drainingDatabaseDriver) SetVersion(version int, dirty bool) error {
	err := d.Driver.SetVersion(version, dirty)
	if err != nil {
		if d.gate != nil {
			d.gate.migrationFailed()
		}
		return err
	}
	if d.gate != nil && dirty && version >= 0 {
		d.gate.allow(uint(version))
	}
	return nil
}

func (d *drainingDatabaseDriver) Run(r io.Reader) error {
	err := d.Driver.Run(r)
	if err != nil {
		if d.gate != nil {
			d.gate.migrationFailed()
		}
		if closer, ok := r.(io.Closer); ok {
			_ = closer.Close()
		}
		_, _ = io.Copy(io.Discard, r)
		return err
	}
	return nil
}

func latestBinaryVersion(src source.Driver) (uint, error) {
	v, err := src.First()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	for {
		next, err := src.Next(v)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return v, nil
			}
			return 0, err
		}
		v = next
	}
}

type renderedMigrationFS struct {
	base     fs.FS
	rendered map[string][]byte
}

func (r renderedMigrationFS) Open(name string) (fs.File, error) {
	if data, ok := r.rendered[name]; ok {
		return &renderedMigrationFile{
			name:   name,
			data:   data,
			reader: bytes.NewReader(data),
		}, nil
	}
	return r.base.Open(name)
}

func (r renderedMigrationFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(r.base, name)
}

type renderedMigrationFile struct {
	name   string
	data   []byte
	reader *bytes.Reader
}

func (f *renderedMigrationFile) Stat() (fs.FileInfo, error) {
	return renderedMigrationFileInfo{name: f.name, size: int64(len(f.data))}, nil
}

func (f *renderedMigrationFile) Read(p []byte) (int, error) {
	return f.reader.Read(p)
}

func (*renderedMigrationFile) Close() error {
	return nil
}

type renderedMigrationFileInfo struct {
	name string
	size int64
}

func (fi renderedMigrationFileInfo) Name() string    { return fi.name }
func (fi renderedMigrationFileInfo) Size() int64     { return fi.size }
func (renderedMigrationFileInfo) Mode() fs.FileMode  { return 0o444 }
func (renderedMigrationFileInfo) ModTime() time.Time { return time.Time{} }
func (renderedMigrationFileInfo) IsDir() bool        { return false }
func (renderedMigrationFileInfo) Sys() any           { return nil }

func effectiveMigrationCtx(base, incoming context.Context) context.Context {
	if base != nil && (incoming == nil || incoming == context.Background()) {
		return base
	}
	return incoming
}

type contextConnector struct {
	inner sqldriver.Connector
	ctx   context.Context
}

func (c *contextConnector) Connect(ctx context.Context) (sqldriver.Conn, error) {
	conn, err := c.inner.Connect(effectiveMigrationCtx(c.ctx, ctx))
	if err != nil {
		return nil, err
	}
	return &contextConn{Conn: conn, ctx: c.ctx}, nil
}

func (c *contextConnector) Driver() sqldriver.Driver {
	return c.inner.Driver()
}

type contextConn struct {
	sqldriver.Conn
	ctx context.Context
}

func (c *contextConn) ExecContext(ctx context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Result, error) {
	if execer, ok := c.Conn.(sqldriver.ExecerContext); ok {
		return execer.ExecContext(effectiveMigrationCtx(c.ctx, ctx), query, args)
	}
	return nil, sqldriver.ErrSkip
}

func (c *contextConn) QueryContext(ctx context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Rows, error) {
	if queryer, ok := c.Conn.(sqldriver.QueryerContext); ok {
		return queryer.QueryContext(effectiveMigrationCtx(c.ctx, ctx), query, args)
	}
	return nil, sqldriver.ErrSkip
}

func (b *schemaBuilder) migrationSourceFS() (fs.FS, error) {
	mergeTree, err := b.cfg.TableEngine.engineClause(mergeTreeFamily)
	if err != nil {
		return nil, err
	}
	aggregatingMergeTree, err := b.cfg.TableEngine.engineClause(aggregatingMergeTreeFamily)
	if err != nil {
		return nil, err
	}
	hoistedColumns, err := newHoistedColumns(b.cfg.HoistedAttributes)
	if err != nil {
		return nil, err
	}
	params := schemaTemplateParams{
		TTLSeconds:           int64(b.cfg.TTL / time.Second),
		MergeTree:            mergeTree,
		AggregatingMergeTree: aggregatingMergeTree,
	}
	for _, column := range hoistedColumns {
		params.HoistedColumns = append(params.HoistedColumns, column.Definition())
	}
	raw, err := fs.ReadFile(chsql.MigrationFiles, "000001_initial_schema.up.sql")
	if err != nil {
		return nil, fmt.Errorf("failed to read initial schema migration: %w", err)
	}
	rendered, err := loadTemplate("000001_initial_schema.up.sql", string(raw), params)
	if err != nil {
		return nil, err
	}
	return renderedMigrationFS{
		base: chsql.MigrationFiles,
		rendered: map[string][]byte{
			"000001_initial_schema.up.sql": []byte(rendered),
		},
	}, nil
}

var requiredSpanColumns = []string{
	"resource_schema_url",
	"scope_schema_url",
	"flags",
	"dropped_attributes_count",
	"dropped_events_count",
	"dropped_links_count",
	"events.dropped_attributes_count",
	"links.dropped_attributes_count",
	"links.flags",
	"scope_dropped_attributes_count",
}

func checkSchemaReadOnly(ctx context.Context, conn driver.Conn, binaryVersion uint) error {
	rows, err := conn.Query(ctx, chsql.SelectSchemaMigrationsTable)
	if err != nil {
		return fmt.Errorf("failed to check schema_migrations table: %w", err)
	}
	hasMigrationsTable := rows.Next()
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return fmt.Errorf("failed to check schema_migrations table: %w", rowsErr)
	}
	_ = rows.Close()

	if hasMigrationsTable {
		vRows, err := conn.Query(ctx, chsql.SelectSchemaMigrationVersion)
		if err != nil {
			return fmt.Errorf("failed to read database schema version: %w", err)
		}
		var dbVersion int64
		var dirty uint8
		hasVersion := vRows.Next()
		if hasVersion {
			if scanErr := vRows.Scan(&dbVersion, &dirty); scanErr != nil {
				_ = vRows.Close()
				return fmt.Errorf("failed to read database schema version: %w", scanErr)
			}
		}
		if rowsErr := vRows.Err(); rowsErr != nil {
			_ = vRows.Close()
			return fmt.Errorf("failed to read database schema version: %w", rowsErr)
		}
		_ = vRows.Close()

		if hasVersion {
			if dirty != 0 {
				return fmt.Errorf("database schema is dirty at version %d", dbVersion)
			}
			if dbVersion < 0 {
				return fmt.Errorf("database schema version %d is invalid", dbVersion)
			}
			if uint64(dbVersion) > uint64(binaryVersion) {
				return fmt.Errorf("database schema version %d is newer than binary version %d", dbVersion, binaryVersion)
			}
			if uint64(dbVersion) < uint64(binaryVersion) {
				return fmt.Errorf("database schema version %d is older than binary version %d", dbVersion, binaryVersion)
			}
			return nil
		}
	}

	return checkRequiredSpanColumns(ctx, conn)
}

func checkRequiredSpanColumns(ctx context.Context, conn driver.Conn) error {
	rows, err := conn.Query(ctx, chsql.SelectSpansColumns)
	if err != nil {
		return fmt.Errorf("failed to read spans table columns: %w", err)
	}
	defer rows.Close()

	present := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("failed to scan spans table column: %w", err)
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to read spans table columns: %w", err)
	}

	for _, col := range requiredSpanColumns {
		if !present[col] {
			return fmt.Errorf("spans table is missing required column %q; run schema migrations", col)
		}
	}
	return nil
}

func (b *schemaBuilder) build(ctx context.Context, conn driver.Conn) error {
	if !b.cfg.CreateSchema {
		rawSource, err := newSourceDriver(chsql.MigrationFiles, ".")
		if err != nil {
			return fmt.Errorf("failed to create migration source driver: %w", err)
		}
		defer rawSource.Close()
		binaryVersion, err := latestBinaryVersion(rawSource)
		if err != nil {
			return fmt.Errorf("failed to determine binary schema version: %w", err)
		}
		return checkSchemaReadOnly(ctx, conn, binaryVersion)
	}

	migrationFS, err := b.migrationSourceFS()
	if err != nil {
		return err
	}

	db := dbsql.OpenDB(&contextConnector{
		inner: clickhouse.Connector(b.opts),
		ctx:   ctx,
	})
	defer db.Close()

	sourceDriver, err := newSourceDriver(migrationFS, ".")
	if err != nil {
		return fmt.Errorf("failed to create migration source driver: %w", err)
	}

	dbName := b.cfg.Database
	if dbName == "" {
		dbName = "default"
	}

	dbDriver, err := newDatabaseDriver(db, &clickhousemigrate.Config{
		DatabaseName:          dbName,
		MultiStatementEnabled: true,
	})
	if err != nil {
		_ = sourceDriver.Close()
		return fmt.Errorf("failed to create migration database driver: %w", err)
	}

	gate := newMigrationBodyGate()
	defer gate.close()

	gatedSource := &gatedSourceDriver{
		Driver: sourceDriver,
		gate:   gate,
	}

	wrappedDriver := &drainingDatabaseDriver{
		Driver: dbDriver,
		gate:   gate,
	}

	m, err := newMigrateInstance("iofs", gatedSource, "clickhouse", wrappedDriver)
	if err != nil {
		_ = sourceDriver.Close()
		_ = dbDriver.Close()
		return fmt.Errorf("failed to create migrate instance: %w", err)
	}
	defer m.Close()

	return b.applyMigrations(ctx, m, gate)
}

func (b *schemaBuilder) applyMigrations(ctx context.Context, m *migrate.Migrate, gate *migrationBodyGate) error {
	startTime := time.Now()
	expBackoff := backoff.NewExponentialBackOff()
	expBackoff.InitialInterval = b.backoffInitialInterval
	expBackoff.MaxInterval = 2 * time.Second
	expBackoff.Reset()

	for {
		gate.reset()

		err := m.Up()
		if err == nil || errors.Is(err, migrate.ErrNoChange) {
			return nil
		}

		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}

		var dirtyErr migrate.ErrDirty
		if !errors.As(err, &dirtyErr) {
			return fmt.Errorf("failed to apply migrations: %w", err)
		}

		if time.Since(startTime) >= b.backoffMaxElapsedTime {
			return fmt.Errorf("schema migration dirty after backoff: %w", err)
		}

		delay := expBackoff.NextBackOff()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// Options creates ClickHouse client options from the configuration.
func Options(ctx context.Context, cfg Configuration) (*clickhouse.Options, error) {
	opts := &clickhouse.Options{
		Protocol: getProtocol(cfg.Protocol),
		Addr:     cfg.Addresses,
		Auth: clickhouse.Auth{
			Database: cfg.Database,
		},
		DialTimeout: cfg.DialTimeout,
	}
	basicAuth := cfg.Auth.Basic.Get()
	if basicAuth != nil {
		opts.Auth.Username = basicAuth.Username
		opts.Auth.Password = string(basicAuth.Password)
	}
	if tlsCfg := cfg.TLS.Get(); tlsCfg != nil {
		loaded, tlsErr := tlsCfg.LoadTLSConfig(ctx)
		if tlsErr != nil {
			return nil, fmt.Errorf("failed to load TLS configuration: %w", tlsErr)
		}
		opts.TLS = loaded
	}
	return opts, nil
}

// SchemaObjects contains all tables and materialized views defined in the schema.
var SchemaObjects = []string{
	"spans",
	"services",
	"services_mv",
	"operations",
	"operations_mv",
	"trace_id_timestamps",
	"trace_id_timestamps_mv",
	"attribute_metadata",
	"attribute_metadata_mv",
	"event_attribute_metadata_mv",
	"link_attribute_metadata_mv",
	"dependencies",
}

// DropSchemaObjectsStatements contains DROP statements in safe dependency order.
var DropSchemaObjectsStatements = []string{
	"DROP VIEW IF EXISTS link_attribute_metadata_mv",
	"DROP VIEW IF EXISTS event_attribute_metadata_mv",
	"DROP VIEW IF EXISTS attribute_metadata_mv",
	"DROP VIEW IF EXISTS trace_id_timestamps_mv",
	"DROP VIEW IF EXISTS operations_mv",
	"DROP VIEW IF EXISTS services_mv",
	"DROP TABLE IF EXISTS dependencies",
	"DROP TABLE IF EXISTS attribute_metadata",
	"DROP TABLE IF EXISTS trace_id_timestamps",
	"DROP TABLE IF EXISTS operations",
	"DROP TABLE IF EXISTS services",
	"DROP TABLE IF EXISTS spans",
	"DROP TABLE IF EXISTS schema_migrations",
}

// BaselineSchemaStatements returns the 12 schema baseline DDL statements without TTL.
func BaselineSchemaStatements() ([]string, error) {
	params := schemaTemplateParams{
		TTLSeconds:           0,
		MergeTree:            "MergeTree",
		AggregatingMergeTree: "AggregatingMergeTree",
	}
	createSpansTableQuery, err := loadTemplate("create_spans_table", chsql.CreateSpansTable, params)
	if err != nil {
		return nil, err
	}
	createServicesTableQuery, err := loadTemplate("create_services_table", chsql.CreateServicesTable, params)
	if err != nil {
		return nil, err
	}
	createOperationsTableQuery, err := loadTemplate("create_operations_table", chsql.CreateOperationsTable, params)
	if err != nil {
		return nil, err
	}
	createTraceIDTsTableQuery, err := loadTemplate("create_trace_id_timestamps_table", chsql.CreateTraceIDTimestampsTable, params)
	if err != nil {
		return nil, err
	}
	createAttrMetadataTableQuery, err := loadTemplate("create_attribute_metadata_table", chsql.CreateAttributeMetadataTable, params)
	if err != nil {
		return nil, err
	}
	createDepsTableQuery, err := loadTemplate("create_dependencies_table", chsql.CreateDependenciesTable, params)
	if err != nil {
		return nil, err
	}

	return []string{
		createSpansTableQuery,
		createServicesTableQuery,
		chsql.CreateServicesMaterializedView,
		createOperationsTableQuery,
		chsql.CreateOperationsMaterializedView,
		createTraceIDTsTableQuery,
		chsql.CreateTraceIDTimestampsMaterializedView,
		createAttrMetadataTableQuery,
		chsql.CreateAttributeMetadataMaterializedView,
		chsql.CreateEventAttributeMetadataMaterializedView,
		chsql.CreateLinkAttributeMetadataMaterializedView,
		createDepsTableQuery,
	}, nil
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
	if cfg.CreateSchema && cfg.TableEngine.Cluster.HasValue() && cfg.TableEngine.MergeTree.HasValue() {
		telset.Logger.Warn("table_engine.cluster is set with merge_tree: the data has no second copy, " +
			"and a node that is down affects every shard, not only its own (RFC 0022 §6.8)")
	}
	opts, err := Options(ctx, cfg)
	if err != nil {
		return nil, err
	}

	builder := newSchemaBuilder(cfg, opts)

	f := &Factory{
		config: cfg,
		telset: telset,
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

	if err := builder.build(ctx, conn); err != nil {
		return nil, err
	}

	// The hoisted columns are checked whether or not the schema was just built, because
	// CREATE TABLE IF NOT EXISTS leaves an existing table as it is.
	if err := checkHoistedColumns(ctx, conn, hoistedColumns); err != nil {
		return nil, err
	}

	success = true
	f.conn = newDeadlineHidingConn(conn, opts.Protocol)
	f.hoistedColumns = hoistedColumns
	f.attributeLayout = layout
	return f, nil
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
	}, f.telset)
	return tracestoremetrics.NewReaderDecorator(reader, f.telset.Metrics), nil
}

func (f *Factory) CreateTraceWriter() (tracestore.Writer, error) {
	return chtracestore.NewWriter(f.conn, f.attributeLayout, f.tableWriteMetrics(spansTable)), nil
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
		chmetricstore.NewReader(f.conn),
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
		{"spans", chsql.TruncateSpans},
		{"services", chsql.TruncateServices},
		{"operations", chsql.TruncateOperations},
		{"trace_id_timestamps", chsql.TruncateTraceIDTimestamps},
		{"attribute_metadata", chsql.TruncateAttributeMetadata},
		{"dependencies", chsql.TruncateDependencies},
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
