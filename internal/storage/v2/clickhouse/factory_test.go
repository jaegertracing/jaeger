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
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	chproto "github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	clickhousemigrate "github.com/golang-migrate/migrate/v4/database/clickhouse"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/basicauthextension"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
	chtracestore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

func TestFactory(t *testing.T) {
	tests := []struct {
		name         string
		createSchema bool
	}{
		{
			name:         "without schema creation",
			createSchema: false,
		},
		{
			name:         "with schema creation",
			createSchema: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
			defer srv.Close()

			cfg := Configuration{
				Protocol: "http",
				Addresses: []string{
					srv.Listener.Addr().String(),
				},
				Database: "default",
				Auth: Authentication{
					Basic: configoptional.Some(basicauthextension.ClientAuthSettings{
						Username: "user",
						Password: "password",
					}),
				},
				CreateSchema: tt.createSchema,
				TableEngine:  localTableEngine,
			}

			f, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
			require.NoError(t, err)
			require.NotNil(t, f)

			tr, err := f.CreateTraceReader()
			require.NoError(t, err)
			require.NotNil(t, tr)

			tw, err := f.CreateTraceWriter()
			require.NoError(t, err)
			require.NotNil(t, tw)

			dr, err := f.CreateDependencyReader()
			require.NoError(t, err)
			require.NotNil(t, dr)

			dw, err := f.CreateDependencyWriter()
			require.NoError(t, err)
			require.NotNil(t, dw)

			mr, err := f.CreateMetricsReader()
			require.NoError(t, err)
			require.NotNil(t, mr)

			err = f.Purge(context.Background())
			require.NoError(t, err)

			require.NoError(t, f.Close())
		})
	}
}

// localTableEngine is the engine the unit tests create the schema with.
var localTableEngine = TableEngine{
	MergeTree: configoptional.Some(MergeTreeEngine{}),
}

// buildSchema renders the schema statements for cfg as NewFactory does, with the attribute
// layout and the hoisted columns that cfg selects.
func buildSchema(cfg Configuration) ([]schemaStatement, error) {
	layout, err := cfg.attributeLayout()
	if err != nil {
		return nil, err
	}
	hoistedColumns, err := newHoistedColumns(cfg.HoistedAttributes, layout)
	if err != nil {
		return nil, err
	}
	return renderSchemaStatements(cfg, layout, hoistedColumns)
}
func TestNewFactory_Errors(t *testing.T) {
	servicesCreationQuery := `CREATE TABLE
    IF NOT EXISTS services (name String) ENGINE = AggregatingMergeTree
ORDER BY
    (name)`
	tests := []struct {
		name          string
		failureConfig clickhousetest.FailureConfig
		expectedError string
	}{
		{
			name: "ping error",
			failureConfig: clickhousetest.FailureConfig{
				clickhousetest.PingQuery: assert.AnError,
			},
			expectedError: "failed to ping ClickHouse",
		},
		{
			name: "migration execution error",
			failureConfig: clickhousetest.FailureConfig{
				servicesCreationQuery: assert.AnError,
			},
			expectedError: "failed to apply migrations",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := clickhousetest.NewServer(tt.failureConfig)
			defer srv.Close()

			cfg := Configuration{
				Protocol: "http",
				Addresses: []string{
					srv.Listener.Addr().String(),
				},
				DialTimeout:  1 * time.Second,
				CreateSchema: true,
				TableEngine:  localTableEngine,
			}

			f, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
			require.ErrorContains(t, err, tt.expectedError)
			require.Nil(t, f)
		})
	}
}

func TestPurge(t *testing.T) {
	tests := []struct {
		name          string
		failureConfig clickhousetest.FailureConfig
		expectedError string
	}{
		{
			name: "truncate spans table error",
			failureConfig: clickhousetest.FailureConfig{
				sql.TruncateSpans: assert.AnError,
			},
			expectedError: "failed to purge spans",
		},
		{
			name: "truncate services table error",
			failureConfig: clickhousetest.FailureConfig{
				sql.TruncateServices: assert.AnError,
			},
			expectedError: "failed to purge services",
		},
		{
			name: "truncate operations table error",
			failureConfig: clickhousetest.FailureConfig{
				sql.TruncateOperations: assert.AnError,
			},
			expectedError: "failed to purge operations",
		},
		{
			name: "truncate trace_id_timestamps table error",
			failureConfig: clickhousetest.FailureConfig{
				sql.TruncateTraceIDTimestamps: assert.AnError,
			},
			expectedError: "failed to purge trace_id_timestamps",
		},
		{
			name: "truncate attribute_metadata table error",
			failureConfig: clickhousetest.FailureConfig{
				sql.TruncateAttributeMetadata: assert.AnError,
			},
			expectedError: "failed to purge attribute_metadata",
		},
		{
			name: "truncate dependencies table error",
			failureConfig: clickhousetest.FailureConfig{
				sql.TruncateDependencies: assert.AnError,
			},
			expectedError: "failed to purge dependencies",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := clickhousetest.NewServer(tt.failureConfig)
			defer srv.Close()

			cfg := Configuration{
				Protocol: "http",
				Addresses: []string{
					srv.Listener.Addr().String(),
				},
				DialTimeout:  1 * time.Second,
				CreateSchema: true,
				TableEngine:  localTableEngine,
			}

			f, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, f.Close())
			})

			err = f.Purge(context.Background())
			require.ErrorContains(t, err, tt.expectedError)
		})
	}
}

// TestPurge_DistributedLayout checks that Purge truncates each Distributed table and then its
// storage table when the schema has Distributed tables.
func TestPurge_DistributedLayout(t *testing.T) {
	fakeServer := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(fakeServer.Close)
	var mu sync.Mutex
	var truncateStatements []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(string(body), "TRUNCATE ") {
			mu.Lock()
			truncateStatements = append(truncateStatements, string(body))
			mu.Unlock()
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		fakeServer.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	cfg.TableEngine = TableEngine{
		Replicated: configoptional.Some(ReplicatedEngine{}),
		Cluster: configoptional.Some(ClusterConfig{
			Name: "my_cluster",
		}),
	}
	f, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, f.Close())
	})

	require.NoError(t, f.Purge(context.Background()))
	mu.Lock()
	defer mu.Unlock()
	clickhousetest.VerifyQuerySnapshot(t, strings.Join(truncateStatements, "\n"))
}

func TestGetProtocol(t *testing.T) {
	tests := []struct {
		protocol string
		expected clickhouse.Protocol
	}{
		{
			protocol: "http",
			expected: clickhouse.HTTP,
		},
		{
			protocol: "native",
			expected: clickhouse.Native,
		},
		{
			protocol: "",
			expected: clickhouse.Native,
		},
		{
			protocol: "unknown",
			expected: clickhouse.Native,
		},
	}

	for _, tt := range tests {
		t.Run(tt.protocol, func(t *testing.T) {
			result := getProtocol(tt.protocol)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestNewFactory_TLSLoadError(t *testing.T) {
	cfg := Configuration{
		Protocol:  "native",
		Addresses: []string{"localhost:9440"},
		TLS: configoptional.Some(configtls.ClientConfig{
			Config: configtls.Config{
				CAFile: "/nonexistent/ca.pem",
			},
		}),
	}
	f, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
	require.ErrorContains(t, err, "failed to load TLS configuration")
	require.Nil(t, f)
}

func TestNewFactory_TLSLoadSuccess(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	defer srv.Close()
	cfg := Configuration{
		Protocol:  "native",
		Addresses: []string{srv.Listener.Addr().String()},
		TLS: configoptional.Some(configtls.ClientConfig{
			InsecureSkipVerify: true,
		}),
	}
	// TLS config loads successfully; connection fails because the test server is plain (no TLS).
	_, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "failed to load TLS configuration")
}

func TestNewSchemaBuilder_Errors(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	defer srv.Close()

	cfg := Configuration{
		Protocol:     "http",
		Addresses:    []string{srv.Listener.Addr().String()},
		CreateSchema: true,
		TableEngine:  localTableEngine,
	}
	opts, err := Options(context.Background(), cfg)
	require.NoError(t, err)

	t.Run("binary version determination error", func(t *testing.T) {
		orig := newSourceDriver
		defer func() { newSourceDriver = orig }()
		newSourceDriver = func(_ fs.FS, _ string) (source.Driver, error) {
			return &mockSourceDriver{firstErr: errors.New("mock binary version error")}, nil
		}
		b := newSchemaBuilder(cfg, opts)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "failed to apply migrations: mock binary version error")
	})

	t.Run("source driver error", func(t *testing.T) {
		orig := newSourceDriver
		defer func() { newSourceDriver = orig }()
		newSourceDriver = func(_ fs.FS, _ string) (source.Driver, error) {
			return nil, errors.New("mock source driver error")
		}
		b := newSchemaBuilder(cfg, opts)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "failed to create migration source driver: mock source driver error")
	})

	t.Run("database driver error", func(t *testing.T) {
		orig := newDatabaseDriver
		defer func() { newDatabaseDriver = orig }()
		newDatabaseDriver = func(_ *dbsql.DB, _ *clickhousemigrate.Config) (database.Driver, error) {
			return nil, errors.New("mock database driver error")
		}
		b := newSchemaBuilder(cfg, opts)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "failed to create migration database driver: mock database driver error")
	})

	t.Run("migrate instance error", func(t *testing.T) {
		orig := newMigrateInstance
		defer func() { newMigrateInstance = orig }()
		newMigrateInstance = func(_ string, _ source.Driver, _ string, _ database.Driver) (*migrate.Migrate, error) {
			return nil, errors.New("mock migrate instance error")
		}
		b := newSchemaBuilder(cfg, opts)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "failed to create migrate instance: mock migrate instance error")
	})
}

func schemaReadOnlyTestServer(t *testing.T, hasMigrations bool, version int64, dirty uint8, spanCols []string) *httptest.Server {
	fakeServer := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(fakeServer.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		query := string(body)
		switch {
		case strings.Contains(query, "name = 'schema_migrations'"):
			block := chproto.NewBlock()
			block.AddColumn("1", "UInt8")
			if hasMigrations {
				block.Append(uint8(1))
			}
			var buf proto.Buffer
			block.Encode(&buf, clickhouse.ClientTCPProtocolVersion)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(buf.Buf)
		case strings.Contains(query, "FROM schema_migrations"):
			block := chproto.NewBlock()
			block.AddColumn("version", "Int64")
			block.AddColumn("dirty", "UInt8")
			block.Append(version, dirty)
			var buf proto.Buffer
			block.Encode(&buf, clickhouse.ClientTCPProtocolVersion)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(buf.Buf)
		case strings.Contains(query, "FROM system.columns"):
			block := chproto.NewBlock()
			block.AddColumn("name", "String")
			for _, col := range spanCols {
				block.Append(col)
			}
			var buf proto.Buffer
			block.Encode(&buf, clickhouse.ClientTCPProtocolVersion)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(buf.Buf)
		default:
			r.Body = io.NopCloser(bytes.NewReader(body))
			fakeServer.Config.Handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSchemaBuilder_VersionChecking(t *testing.T) {
	t.Run("binary version error", func(t *testing.T) {
		srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
		defer srv.Close()
		cfg := Configuration{
			Protocol:     "http",
			Addresses:    []string{srv.Listener.Addr().String()},
			CreateSchema: false,
		}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		orig := newSourceDriver
		defer func() { newSourceDriver = orig }()
		newSourceDriver = func(_ fs.FS, _ string) (source.Driver, error) {
			return &mockSourceDriver{firstErr: errors.New("mock binary version error")}, nil
		}
		b := newSchemaBuilder(cfg, opts)
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "failed to determine binary schema version: mock binary version error")
	})

	t.Run("database version newer than binary refuses startup", func(t *testing.T) {
		srv := schemaReadOnlyTestServer(t, true, 3, 0, nil)
		cfg := Configuration{
			Protocol:     "http",
			Addresses:    []string{srv.Listener.Addr().String()},
			CreateSchema: false,
		}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		b := newSchemaBuilder(cfg, opts)
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "database schema version 3 is newer than binary version 2")
	})

	t.Run("database version older than binary refuses startup", func(t *testing.T) {
		srv := schemaReadOnlyTestServer(t, true, 1, 0, nil)
		cfg := Configuration{
			Protocol:     "http",
			Addresses:    []string{srv.Listener.Addr().String()},
			CreateSchema: false,
		}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		b := newSchemaBuilder(cfg, opts)
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "database schema version 1 is older than binary version 2")
	})

	t.Run("dirty database schema refuses startup", func(t *testing.T) {
		srv := schemaReadOnlyTestServer(t, true, 2, 1, nil)
		cfg := Configuration{
			Protocol:     "http",
			Addresses:    []string{srv.Listener.Addr().String()},
			CreateSchema: false,
		}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		b := newSchemaBuilder(cfg, opts)
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "database schema is dirty at version 2")
	})

	t.Run("database version equal to binary allows startup", func(t *testing.T) {
		srv := schemaReadOnlyTestServer(t, true, 2, 0, nil)
		cfg := Configuration{
			Protocol:     "http",
			Addresses:    []string{srv.Listener.Addr().String()},
			CreateSchema: false,
		}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		b := newSchemaBuilder(cfg, opts)
		err = b.build(context.Background(), conn)
		require.NoError(t, err)
	})

	t.Run("unversioned schema missing required column refuses startup", func(t *testing.T) {
		srv := schemaReadOnlyTestServer(t, false, 0, 0, []string{"id", "trace_id"})
		cfg := Configuration{
			Protocol:     "http",
			Addresses:    []string{srv.Listener.Addr().String()},
			CreateSchema: false,
		}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		b := newSchemaBuilder(cfg, opts)
		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "spans table is missing required column")
	})
}

func TestSchemaBuilder_ConcurrencyAndRetry(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	defer srv.Close()

	cfg := Configuration{
		Protocol:     "http",
		Addresses:    []string{srv.Listener.Addr().String()},
		CreateSchema: true,
		TableEngine:  localTableEngine,
	}
	opts, err := Options(context.Background(), cfg)
	require.NoError(t, err)

	t.Run("retry on ErrDirty succeeds when cleared", func(t *testing.T) {
		b := newSchemaBuilder(cfg, opts)
		b.backoffInitialInterval = 1 * time.Millisecond
		b.backoffMaxElapsedTime = 200 * time.Millisecond
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		attempts := 0
		orig := newDatabaseDriver
		defer func() { newDatabaseDriver = orig }()
		newDatabaseDriver = func(db *dbsql.DB, config *clickhousemigrate.Config) (database.Driver, error) {
			drv, err := orig(db, config)
			require.NoError(t, err)
			return &mockFlakyDriver{
				Driver: drv,
				versionFn: func() (int, bool, error) {
					attempts++
					if attempts == 1 {
						return 1, true, nil // dirty!
					}
					return 1, false, nil // clean on second try!
				},
			}, nil
		}

		err = b.build(context.Background(), conn)
		require.NoError(t, err)
		assert.Equal(t, 2, attempts)
	})

	t.Run("retry on ErrDirty times out after bounded backoff", func(t *testing.T) {
		b := newSchemaBuilder(cfg, opts)
		b.backoffInitialInterval = 1 * time.Millisecond
		b.backoffMaxElapsedTime = 10 * time.Millisecond
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		orig := newDatabaseDriver
		defer func() { newDatabaseDriver = orig }()
		newDatabaseDriver = func(db *dbsql.DB, config *clickhousemigrate.Config) (database.Driver, error) {
			drv, err := orig(db, config)
			require.NoError(t, err)
			return &mockFlakyDriver{
				Driver: drv,
				versionFn: func() (int, bool, error) {
					return 1, true, nil // always dirty!
				},
			}, nil
		}

		err = b.build(context.Background(), conn)
		require.ErrorContains(t, err, "schema migration dirty after backoff")
	})

	t.Run("context canceled during retry backoff", func(t *testing.T) {
		b := newSchemaBuilder(cfg, opts)
		b.backoffInitialInterval = 50 * time.Millisecond
		b.backoffMaxElapsedTime = 5 * time.Second
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		orig := newDatabaseDriver
		defer func() { newDatabaseDriver = orig }()
		newDatabaseDriver = func(db *dbsql.DB, config *clickhousemigrate.Config) (database.Driver, error) {
			drv, err := orig(db, config)
			require.NoError(t, err)
			return &mockFlakyDriver{
				Driver: drv,
				versionFn: func() (int, bool, error) {
					return 1, true, nil // dirty
				},
			}, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
		}()

		err = b.build(ctx, conn)
		require.ErrorIs(t, err, context.Canceled)
	})
}

type mockFlakyDriver struct {
	database.Driver
	versionFn func() (int, bool, error)
}

func (m *mockFlakyDriver) Version() (int, bool, error) {
	if m.versionFn != nil {
		return m.versionFn()
>>>>>>> 05693e514 (feat(clickhouse): adopt golang-migrate framework (#9789))
	}
	return m.Driver.Version()
}

func TestLatestBinaryVersion(t *testing.T) {
	t.Run("first version error", func(t *testing.T) {
		drv := &mockSourceDriver{firstErr: errors.New("mock first error")}
		_, err := latestBinaryVersion(drv)
		require.ErrorContains(t, err, "mock first error")
	})

	t.Run("next version error", func(t *testing.T) {
		drv := &mockSourceDriver{
			firstVersion: 1,
			nextErr:      errors.New("mock next error"),
		}
		_, err := latestBinaryVersion(drv)
		require.ErrorContains(t, err, "mock next error")
	})

	t.Run("multiple versions", func(t *testing.T) {
		drv := &mockSourceDriver{
			firstVersion: 1,
			nextFn: func(v uint) (uint, error) {
				if v == 1 {
					return 2, nil
				}
				return 0, os.ErrNotExist
			},
		}
		v, err := latestBinaryVersion(drv)
		require.NoError(t, err)
		assert.Equal(t, uint(2), v)
	})

	t.Run("no migrations", func(t *testing.T) {
		drv := &mockSourceDriver{firstErr: os.ErrNotExist}
		v, err := latestBinaryVersion(drv)
		require.NoError(t, err)
		assert.Equal(t, uint(0), v)
	})
}

type mockSourceDriver struct {
	firstVersion uint
	firstErr     error
	nextVersion  uint
	nextErr      error
	nextFn       func(uint) (uint, error)
}

func (m *mockSourceDriver) Open(_ string) (source.Driver, error) { return m, nil }
func (*mockSourceDriver) Close() error                           { return nil }
func (m *mockSourceDriver) First() (uint, error)                 { return m.firstVersion, m.firstErr }
func (*mockSourceDriver) Prev(_ uint) (uint, error)              { return 0, os.ErrNotExist }
func (m *mockSourceDriver) Next(v uint) (uint, error) {
	if m.nextFn != nil {
		return m.nextFn(v)
	}
	return m.nextVersion, m.nextErr
}

func (*mockSourceDriver) ReadUp(_ uint) (io.ReadCloser, string, error) {
	return nil, "", os.ErrNotExist
}

func (*mockSourceDriver) ReadDown(_ uint) (io.ReadCloser, string, error) {
	return nil, "", os.ErrNotExist
}

func TestLoadTemplate(t *testing.T) {
	tests := []struct {
		name     string
		tmplBody string
		data     any
		expected string
		errorMsg string
	}{
		{
			name:     "valid template",
			tmplBody: "Hello {{ .Name }}",
			data:     struct{ Name string }{Name: "Jaeger"},
			expected: "Hello Jaeger",
		},
		{
			name:     "parse error",
			tmplBody: "{{ bad syntax",
			data:     nil,
			errorMsg: "failed to parse",
		},
		{
			name:     "execution error",
			tmplBody: "Hello {{ .Name.Invalid }}",
			data:     struct{ Name string }{Name: "Jaeger"},
			errorMsg: "failed to execute",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := loadTemplate("test_tmpl", tt.tmplBody, tt.data)
			if tt.errorMsg != "" {
				require.ErrorContains(t, err, tt.errorMsg)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, res)
			}
		})
	}
}

func TestCreateSpansTableTemplate(t *testing.T) {
	t.Run("without TTL", func(t *testing.T) {
		queryWithoutTTL, err := loadTemplate("test_no_ttl", sql.CreateSpansTable, schemaTemplateParams{TTLSeconds: 0, MergeTree: "MergeTree"})
		require.NoError(t, err)
		assert.NotContains(t, queryWithoutTTL, "TTL start_time")
	})

	t.Run("with TTL", func(t *testing.T) {
		queryWithTTL, err := loadTemplate("test_ttl", sql.CreateSpansTable, schemaTemplateParams{TTLSeconds: 86400, MergeTree: "MergeTree", layout: chtracestore.NestedLayout{}})
		require.NoError(t, err)
		assert.Contains(t, queryWithTTL, "TTL start_time + INTERVAL 86400 SECOND DELETE")
	})
}

// TestSchemaBuilder_AttributeLayout snapshots, for each attribute layout, the statements
// that depend on it: the spans table and the three views that collect attribute keys. The
// spans table has one hoisted column per stored type and level, a key that needs escaping,
// a column name that is a keyword, and a codec that ClickHouse stores in another spelling.
func TestSchemaBuilder_AttributeLayout(t *testing.T) {
	for _, layout := range []string{"nested", "map"} {
		t.Run(layout+" layout", func(t *testing.T) {
			statements, err := buildSchema(Configuration{
				CreateSchema:    true,
				TableEngine:     localTableEngine,
				AttributeLayout: layout,
				HoistedAttributes: []HoistedAttribute{
					{
						Key:    "gen_ai.request.model",
						Level:  "span",
						Type:   "string",
						Column: "span_str",
					},
					{
						Key:    "gen_ai.usage.input_tokens",
						Level:  "span",
						Type:   "int",
						Column: "span_int",
					},
					{
						Key:    "ratio",
						Level:  "span",
						Type:   "double",
						Column: "span_double",
					},
					{
						Key:    "cached",
						Level:  "span",
						Type:   "bool",
						Column: "span_bool",
					},
					{
						Key:    "gen_ai.request.model",
						Level:  "resource",
						Type:   "string",
						Column: "resource_str",
					},
					{
						Key:    "shard",
						Level:  "resource",
						Type:   "int",
						Column: "resource_int",
						Codec:  "ZSTD(03)",
					},
					{
						Key:    `it's a \key`,
						Level:  "resource",
						Type:   "string",
						Column: "index",
					},
				},
			})
			require.NoError(t, err)
			var queries []string
			for _, statement := range statements {
				switch statement.name {
				case "spans table",
					"attribute metadata materialized view",
					"event attribute metadata materialized view",
					"link attribute metadata materialized view":
					queries = append(queries, statement.query)
				default:
				}
			}
			clickhousetest.VerifyQuerySnapshot(t, queries...)
		})
	}
}

// TestSchemaBuilder_TextIndex snapshots the spans table of a configuration in which two of
// three hoisted attributes have a text index. Each index follows its column, and the column
// without the section gets none.
func TestSchemaBuilder_TextIndex(t *testing.T) {
	statements, err := buildSchema(Configuration{
		CreateSchema: true,
		TableEngine:  localTableEngine,
		HoistedAttributes: []HoistedAttribute{
			{
				Key:       "gen_ai.prompt",
				Level:     "span",
				Type:      "string",
				Column:    "gen_ai_prompt",
				TextIndex: configoptional.Some(TextIndex{}),
			},
			{
				Key:    "gen_ai.request.model",
				Level:  "span",
				Type:   "string",
				Column: "gen_ai_request_model",
			},
			{
				Key:       "note",
				Level:     "resource",
				Type:      "string",
				Column:    "index",
				TextIndex: configoptional.Some(TextIndex{}),
			},
		},
	})
	require.NoError(t, err)
	spansTableIndex := slices.IndexFunc(builder.statements, func(statement schemaStatement) bool {
		return statement.name == "spans table"
	})
	require.NotEqual(t, -1, spansTableIndex)
	clickhousetest.VerifyQuerySnapshot(t, builder.statements[spansTableIndex].query)
=======
// TestCreateSpansTable_HoistedColumns snapshots the spans table with one hoisted column per
// stored type and level, a key that needs escaping, a column name that is a keyword, and a
// codec that ClickHouse stores in another spelling.
func TestCreateSpansTable_HoistedColumns(t *testing.T) {
	hoisted, err := newHoistedColumns([]HoistedAttribute{
		{
			Key:    "gen_ai.request.model",
			Level:  "span",
			Type:   "string",
			Column: "span_str",
		},
		{
			Key:    "gen_ai.usage.input_tokens",
			Level:  "span",
			Type:   "int",
			Column: "span_int",
		},
		{
			Key:    "ratio",
			Level:  "span",
			Type:   "double",
			Column: "span_double",
		},
		{
			Key:    "cached",
			Level:  "span",
			Type:   "bool",
			Column: "span_bool",
		},
		{
			Key:    "gen_ai.request.model",
			Level:  "resource",
			Type:   "string",
			Column: "resource_str",
		},
		{
			Key:    "shard",
			Level:  "resource",
			Type:   "int",
			Column: "resource_int",
			Codec:  "ZSTD(03)",
		},
		{
			Key:    `it's a \key`,
			Level:  "resource",
			Type:   "string",
			Column: "index",
		},
	})
	require.NoError(t, err)
	params := schemaTemplateParams{MergeTree: "MergeTree"}
	for _, column := range hoisted {
		params.HoistedColumns = append(params.HoistedColumns, column.Definition())
	}
	query, err := loadTemplate("test_hoisted", sql.CreateSpansTable, params)
	require.NoError(t, err)
	clickhousetest.VerifyQuerySnapshot(t, query)
}

func TestNewSchemaBuilder_InvalidHoistedAttribute(t *testing.T) {
	b := newSchemaBuilder(Configuration{
		CreateSchema:      true,
		TableEngine:       localTableEngine,
		HoistedAttributes: []HoistedAttribute{{Key: "k"}},
	}, nil)
	_, err := b.migrationSourceFS()
	require.ErrorContains(t, err, "hoisted_attributes[0]")
>>>>>>> 7ea3cbf30 (fix(clickhouse): address rebase conflicts and CodeRabbit review feedback (#9789))
}

// TestNewFactory_SpansTableMissing checks that the factory runs the check: the test server
// answers every query with no rows, so neither the configured column nor the table is found.
func TestNewFactory_SpansTableMissing(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	defer srv.Close()

	_, err := NewFactory(context.Background(), Configuration{
		Protocol:  "http",
		Addresses: []string{srv.Listener.Addr().String()},
		Database:  "default",
		HoistedAttributes: []HoistedAttribute{
			{
				Key:    "k",
				Level:  "span",
				Type:   "string",
				Column: "k_column",
			},
		},
	}, telemetry.NoopSettings())
	require.ErrorContains(t, err, "the spans table does not exist")
}

// hoistedColumnServer is a test server that has a spans table and no spans_local table. Its
// spans table declares every hoisted column as state, and has a text index with
// textIndexTokenizer on every searched expression, or no text index when that is empty. The
// server records the queries it receives.
func hoistedColumnServer(t *testing.T, state hoistedColumnState, textIndexTokenizer string) (srv *httptest.Server, queries *[]string) {
	fakeServer := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(fakeServer.Close)
	queries = new([]string)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*queries = append(*queries, string(body))
		block := chproto.NewBlock()
		switch {
		case strings.Contains(string(body), "same_expression"):
			block.AddColumn("type", "String")
			block.AddColumn("default_kind", "String")
			block.AddColumn("default_expression", "String")
			block.AddColumn("compression_codec", "String")
			block.AddColumn("same_expression", "UInt8")
			block.Append(state.Type, state.Kind, state.Expression, state.Codec, state.SameExpression)
		case strings.Contains(string(body), "FROM system.data_skipping_indices") && textIndexTokenizer != "":
			block.AddColumn("tokenizer", "String")
			block.AddColumn("processor_arguments", "Array(String)")
			block.Append(textIndexTokenizer, []string{})
		case strings.Contains(string(body), "FROM system.tables") && !strings.Contains(string(body), "schema_migrations"):
			block.AddColumn("name", "String")
			block.AddColumn("engine", "String")
			block.Append("spans", "MergeTree")
		default:
			r.Body = io.NopCloser(bytes.NewReader(body))
			fakeServer.Config.Handler.ServeHTTP(w, r)
			return
		}
		var buf proto.Buffer
		block.Encode(&buf, clickhouse.ClientTCPProtocolVersion)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(buf.Buf)
	}))
	t.Cleanup(srv.Close)
	return srv, queries
}

// TestNewFactory_HoistedColumns checks that the factory creates the schema before it checks the
// columns, and starts when the spans table declares them as configured.
func TestNewFactory_HoistedColumns(t *testing.T) {
	srv, queries := hoistedColumnServer(t, hoistedColumnState{
		Type:           "Nullable(Int64)",
		Kind:           "MATERIALIZED",
		Codec:          "CODEC(ZSTD(1))",
		SameExpression: 1,
	}, "")
	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	cfg.CreateSchema = true
	cfg.TableEngine = localTableEngine
	cfg.HoistedAttributes = []HoistedAttribute{
		{
			Key:    "gen_ai.usage.input_tokens",
			Level:  "span",
			Type:   "int",
			Column: "input_tokens",
		},
	}

	factory, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, factory.Close()) })

	createQueryIndex := slices.IndexFunc(*queries, func(q string) bool {
		return strings.Contains(q, "IF NOT EXISTS spans (")
	})
	checkQueryIndex := slices.IndexFunc(*queries, func(q string) bool {
		return strings.Contains(q, "same_expression")
	})
	require.NotEqual(t, -1, createQueryIndex)
	require.Greater(t, checkQueryIndex, createQueryIndex)
	// The driver writes the bind values into the query, so the text shows which value went to
	// which placeholder.
	assert.Contains(t, (*queries)[checkQueryIndex], "name = 'input_tokens'")
	assert.Contains(t, (*queries)[checkQueryIndex], `concat('SELECT ', 'if(has(int_attributes.key, \'gen_ai.usage.input_tokens\')`)
}

// hoistedTextIndexConfiguration returns a configuration that creates the schema on the server
// at address, with one hoisted attribute that has a text index.
func hoistedTextIndexConfiguration(address string) Configuration {
	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{address}
	cfg.CreateSchema = true
	cfg.TableEngine = localTableEngine
	cfg.HoistedAttributes = []HoistedAttribute{
		{
			Key:       "gen_ai.prompt",
			Level:     "span",
			Type:      "string",
			Column:    "gen_ai_prompt",
			TextIndex: configoptional.Some(TextIndex{}),
		},
	}
	return cfg
}

// TestNewFactory_HoistedTextIndex checks that the factory declares the text index in the
// table it creates, looks the index up afterwards by its table and its expression, and
// starts when the table has it.
func TestNewFactory_HoistedTextIndex(t *testing.T) {
	srv, queries := hoistedColumnServer(t, hoistedColumnState{
		Type:           "Nullable(String)",
		Kind:           "MATERIALIZED",
		Codec:          "CODEC(ZSTD(1))",
		SameExpression: 1,
	}, "splitByNonAlpha")

	factory, err := NewFactory(context.Background(), hoistedTextIndexConfiguration(srv.Listener.Addr().String()), telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, factory.Close()) })

	createQueryIndex := slices.IndexFunc(*queries, func(q string) bool {
		return strings.Contains(q, "IF NOT EXISTS spans (")
	})
	checkQueryIndex := slices.IndexFunc(*queries, func(q string) bool {
		return strings.Contains(q, "FROM system.data_skipping_indices")
	})
	require.NotEqual(t, -1, createQueryIndex)
	require.Greater(t, checkQueryIndex, createQueryIndex)
	// TestSchemaBuilder_TextIndex snapshots the definition. The name shows here that the
	// configured section reached the statement that the factory ran.
	assert.Contains(t, (*queries)[createQueryIndex], "INDEX idx_gen_ai_prompt_text ")
	// The driver writes the bind values into the query, so the text shows which value went to
	// which placeholder.
	assert.Contains(t, (*queries)[checkQueryIndex], "table = 'spans'")
	assert.Contains(t, (*queries)[checkQueryIndex], "concat('SELECT ', 'lower(`gen_ai_prompt`)')")
}

func TestCreateTraceReader_LogsHoistedColumns(t *testing.T) {
	tests := []struct {
		name               string
		hoistedAttributes  []HoistedAttribute
		columnType         string
		textIndexTokenizer string
		expected           []any
	}{
		{
			name: "text index",
			hoistedAttributes: []HoistedAttribute{
				{
					Key:       "gen_ai.prompt",
					Level:     "span",
					Type:      "string",
					Column:    "gen_ai_prompt",
					TextIndex: configoptional.Some(TextIndex{}),
				},
			},
			columnType:         "Nullable(String)",
			textIndexTokenizer: "splitByNonAlpha",
			expected: []any{
				map[string]any{
					"level":      "span",
					"key":        "gen_ai.prompt",
					"type":       "str",
					"column":     "gen_ai_prompt",
					"text_index": true,
				},
			},
		},
		{
			name: "no text index",
			hoistedAttributes: []HoistedAttribute{
				{
					Key:    "gen_ai.usage.input_tokens",
					Level:  "span",
					Type:   "int",
					Column: "input_tokens",
				},
			},
			columnType: "Nullable(Int64)",
			expected: []any{
				map[string]any{
					"level":      "span",
					"key":        "gen_ai.usage.input_tokens",
					"type":       "int",
					"column":     "input_tokens",
					"text_index": false,
				},
			},
		},
		{
			name:     "no hoisted column",
			expected: []any{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := hoistedColumnServer(t, hoistedColumnState{
				Type:           tt.columnType,
				Kind:           "MATERIALIZED",
				Codec:          "CODEC(ZSTD(1))",
				SameExpression: 1,
			}, tt.textIndexTokenizer)
			cfg := DefaultConfiguration()
			cfg.Protocol = "http"
			cfg.Addresses = []string{srv.Listener.Addr().String()}
			cfg.HoistedAttributes = tt.hoistedAttributes
			core, observed := observer.New(zap.InfoLevel)
			telset := telemetry.NoopSettings()
			telset.Logger = zap.New(core)

			factory, err := NewFactory(context.Background(), cfg, telset)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, factory.Close()) })
			_, err = factory.CreateTraceReader()
			require.NoError(t, err)

			lines := observed.FilterMessage("hoisted columns that the trace reader searches").All()
			require.Len(t, lines, 1)
			assert.Equal(t, zap.InfoLevel, lines[0].Level)
			assert.Equal(t, map[string]any{"hoisted_columns": tt.expected}, lines[0].ContextMap())
		})
	}
}

func TestCreateMetricsReader_DoesNotLogHoistedColumns(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(srv.Close)
	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	core, observed := observer.New(zap.InfoLevel)
	telset := telemetry.NoopSettings()
	telset.Logger = zap.New(core)

	factory, err := NewFactory(context.Background(), cfg, telset)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, factory.Close()) })
	_, err = factory.CreateMetricsReader()
	require.NoError(t, err)

	assert.Empty(t, observed.FilterMessage("hoisted columns that the trace reader searches").All())
}

// TestNewFactory_HoistedTextIndexMissing checks that the factory refuses to start when the
// spans table has the column and no text index on it.
func TestNewFactory_HoistedTextIndexMissing(t *testing.T) {
	srv, _ := hoistedColumnServer(t, hoistedColumnState{
		Type:           "Nullable(String)",
		Kind:           "MATERIALIZED",
		Codec:          "CODEC(ZSTD(1))",
		SameExpression: 1,
	}, "")

	_, err := NewFactory(context.Background(), hoistedTextIndexConfiguration(srv.Listener.Addr().String()), telemetry.NoopSettings())
	require.ErrorContains(t, err, "text index of the hoisted attribute column")
}

func TestNewFactory_InvalidHoistedAttribute(t *testing.T) {
	_, err := NewFactory(context.Background(), Configuration{
		HoistedAttributes: []HoistedAttribute{{Key: "k"}},
	}, telemetry.NoopSettings())
	require.ErrorContains(t, err, "hoisted_attributes[0]")
}

// TestCreateTraceReader_HoistedColumns checks that a reader created by the factory searches
// the configured hoisted columns.
func TestCreateTraceReader_HoistedColumns(t *testing.T) {
	srv, queries := hoistedColumnServer(t, hoistedColumnState{
		Type:           "Nullable(Int64)",
		Kind:           "MATERIALIZED",
		Codec:          "CODEC(ZSTD(1))",
		SameExpression: 1,
	}, "")
	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	cfg.HoistedAttributes = []HoistedAttribute{
		{
			Key:    "gen_ai.usage.input_tokens",
			Level:  "span",
			Type:   "int",
			Column: "input_tokens",
		},
	}
	factory, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, factory.Close()) })
	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)

	attributes := pcommon.NewMap()
	attributes.PutInt("gen_ai.usage.input_tokens", 7)
	for _, err := range reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{Attributes: attributes}) {
		require.NoError(t, err)
	}

	// The driver writes the bind value into the query.
	assert.Contains(t, (*queries)[len(*queries)-1], "(s.`input_tokens` IS NOT NULL AND s.`input_tokens` = 7)")
}

func TestCreateTraceReader_RequestMetrics(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(srv.Close)
	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	metricsFactory := metricstest.NewFactory(0)
	t.Cleanup(metricsFactory.Stop)
	telset := telemetry.NoopSettings()
	telset.Metrics = metricsFactory
	factory, err := NewFactory(context.Background(), cfg, telset)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, factory.Close()) })
	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)

	_, err = reader.GetServices(context.Background())
	require.NoError(t, err)

	metricsFactory.AssertCounterMetrics(t, metricstest.ExpectedMetric{
		Name: "requests",
		Tags: map[string]string{
			"operation": "get_services",
			"result":    "ok",
		},
		Value: 1,
	})
}

func TestCreateWriters_WriteMetrics(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(srv.Close)
	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	metricsFactory := metricstest.NewFactory(0)
	t.Cleanup(metricsFactory.Stop)
	factory, err := NewFactory(context.Background(), cfg, telemetry.Settings{
		Logger:  zap.NewNop(),
		Metrics: metricsFactory,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, factory.Close()) })
	traceWriter, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	dependencyWriter, err := factory.CreateDependencyWriter()
	require.NoError(t, err)

	require.NoError(t, traceWriter.WriteTraces(context.Background(), ptrace.NewTraces()))
	// The test server describes no columns for an insert, so a batch that holds a row fails
	// on append. The batch of dependencies always holds one row and is counted as an error.
	err = dependencyWriter.WriteDependencies(context.Background(), time.Now(), nil)
	require.ErrorContains(t, err, "failed to append to batch")

	clickhousetest.AssertOneBatchReported(t, metricsFactory, map[string]string{"table": "spans"}, false)
	clickhousetest.AssertOneBatchReported(t, metricsFactory, map[string]string{"table": "dependencies"}, true)
}

func TestNewFactory_InvalidAttributeLayout(t *testing.T) {
	_, err := NewFactory(context.Background(), Configuration{AttributeLayout: "json"}, telemetry.NoopSettings())
	require.ErrorContains(t, err, "attribute_layout must be nested or map")
}

// TestNewFactory_InvalidCluster checks that NewFactory rejects an invalid cluster block
// before attempting to connect, the same way it rejects an invalid attribute layout.
func TestNewFactory_InvalidCluster(t *testing.T) {
	cfg := Configuration{
		CreateSchema: true,
		TableEngine: TableEngine{
			MergeTree: configoptional.Some(MergeTreeEngine{}),
			Cluster:   configoptional.Some(ClusterConfig{Name: "it's"}),
		},
	}
	_, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
	require.ErrorContains(t, err, "`table_engine.cluster.name` must not contain a single quote or a backslash")
}

// TestNewFactory_MergeTreeClusterWarns checks that NewFactory logs a warning, rather than
// failing, when the cluster block distributes a merge_tree engine, which shards without
// replicas.
func TestNewFactory_MergeTreeClusterWarns(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	defer srv.Close()

	core, observed := observer.New(zap.WarnLevel)
	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Database = "jaeger"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	cfg.CreateSchema = true
	cfg.TableEngine = TableEngine{
		MergeTree: configoptional.Some(MergeTreeEngine{}),
		Cluster:   configoptional.Some(ClusterConfig{Name: "my_cluster"}),
	}
	f, err := NewFactory(context.Background(), cfg, telemetry.Settings{
		Logger:  zap.New(core),
		Metrics: metrics.NullFactory,
	})
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.Equal(t, 1, observed.Len())
	assert.Contains(t, observed.All()[0].Message, "the data has no second copy")
}

// TestNewFactory_AttributeLayoutMismatch checks that the factory runs the layout check
// before it creates the schema: the test server reports a spans table in the map layout, and
// the configuration is nested. A view of the other layout would fail to create with an error
// that does not name the layout.
func TestNewFactory_AttributeLayoutMismatch(t *testing.T) {
	fakeServer := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(fakeServer.Close)
	var schemaStatements atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "CREATE ") {
			schemaStatements.Add(1)
		}
		if !strings.Contains(string(body), "name IN ('str_attributes'") {
			r.Body = io.NopCloser(bytes.NewReader(body))
			fakeServer.Config.Handler.ServeHTTP(w, r)
			return
		}
		block := chproto.NewBlock()
		block.AddColumn("type", "String")
		block.Append("Map(String, String)")
		var buf proto.Buffer
		block.Encode(&buf, clickhouse.ClientTCPProtocolVersion)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(buf.Buf)
	}))
	t.Cleanup(srv.Close)
	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	cfg.CreateSchema = true
	cfg.TableEngine = localTableEngine

	_, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())

	require.ErrorContains(t, err, "the spans table declares its string attributes as Map(String, String), which is not the nested layout")
	assert.Zero(t, schemaStatements.Load())
}

func TestCreateTraceIDTimestampsTableTemplate(t *testing.T) {
	t.Run("without TTL", func(t *testing.T) {
		queryWithoutTTL, err := loadTemplate("test_no_ttl_trace", sql.CreateTraceIDTimestampsTable, schemaTemplateParams{TTLSeconds: 0, AggregatingMergeTree: "AggregatingMergeTree"})
		require.NoError(t, err)
		assert.NotContains(t, queryWithoutTTL, "TTL end")
	})

	t.Run("with TTL", func(t *testing.T) {
		queryWithTTL, err := loadTemplate("test_ttl_trace", sql.CreateTraceIDTimestampsTable, schemaTemplateParams{TTLSeconds: 86400, AggregatingMergeTree: "AggregatingMergeTree"})
		require.NoError(t, err)
		assert.Contains(t, queryWithTTL, "TTL end + INTERVAL 86400 SECOND DELETE")
	})
}

// TestSchemaBuilder_Engines checks that the rendered initial migration carries the ENGINE
// clause the configured TableEngine renders, and preserves configured TTL.
func TestSchemaBuilder_Engines(t *testing.T) {
	tests := []struct {
		name            string
		engine          TableEngine
		ttl             time.Duration
		wantMergeTree   string
		wantAggregating string
	}{
		{
			name:            "merge_tree",
			engine:          localTableEngine,
			wantMergeTree:   "ENGINE = MergeTree",
			wantAggregating: "ENGINE = AggregatingMergeTree",
		},
		{
			name: "replicated with server defaults",
			engine: TableEngine{
				Replicated: configoptional.Some(ReplicatedEngine{}),
			},
			wantMergeTree:   "ENGINE = ReplicatedMergeTree",
			wantAggregating: "ENGINE = ReplicatedAggregatingMergeTree",
		},
		{
			name: "replicated with keeper path and replica name",
			engine: TableEngine{
				Replicated: configoptional.Some(ReplicatedEngine{
					KeeperPath:  "/clickhouse/tables/{shard}/{database}/{table}",
					ReplicaName: "{replica}",
				}),
			},
			ttl:             24 * time.Hour,
			wantMergeTree:   "ENGINE = ReplicatedMergeTree('/clickhouse/tables/{shard}/{database}/{table}', '{replica}')",
			wantAggregating: "ENGINE = ReplicatedAggregatingMergeTree('/clickhouse/tables/{shard}/{database}/{table}', '{replica}')",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newSchemaBuilder(Configuration{
				CreateSchema: true,
				TableEngine:  tt.engine,
				TTL:          tt.ttl,
			}, nil)
			mfs, err := b.migrationSourceFS()
			require.NoError(t, err)
			data, err := fs.ReadFile(mfs, "000001_initial_schema.up.sql")
			require.NoError(t, err)
			rendered := string(data)
			assert.NotContains(t, rendered, "{{")
			assert.Regexp(t, regexp.QuoteMeta(tt.wantMergeTree)+`\s`, rendered)
			assert.Regexp(t, regexp.QuoteMeta(tt.wantAggregating)+`\s`, rendered)
			if tt.ttl > 0 {
				assert.Contains(t, rendered, "TTL start_time + INTERVAL 86400 SECOND DELETE")
				assert.Contains(t, rendered, "TTL end + INTERVAL 86400 SECOND DELETE")
			} else {
				assert.NotContains(t, rendered, "TTL start_time")
				assert.NotContains(t, rendered, "TTL end")
			}
		})
	}

	t.Run("unset engine is refused", func(t *testing.T) {
		b := newSchemaBuilder(Configuration{CreateSchema: true}, nil)
		_, err := b.migrationSourceFS()
		require.ErrorContains(t, err, "`create_schema` requires `table_engine`")
	})
}

// TestSchemaBuilder_Distributed snapshots the whole schema with and without
// table_engine.cluster, one file per case with each statement under its name, so that the
// two layouts can be compared side by side.
func TestSchemaBuilder_Distributed(t *testing.T) {
	tests := []struct {
		name        string
		tableEngine TableEngine
	}{
		{
			name: "with cluster",
			tableEngine: TableEngine{
				Replicated: configoptional.Some(ReplicatedEngine{}),
				Cluster:    configoptional.Some(ClusterConfig{Name: "my_cluster"}),
			},
		},
		{
			name:        "without cluster",
			tableEngine: localTableEngine,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder, err := buildSchema(Configuration{
				CreateSchema: true,
				TableEngine:  tt.tableEngine,
			})
			require.NoError(t, err)
			var schema strings.Builder
			for _, stmt := range builder.statements {
				fmt.Fprintf(&schema, "-- %s\n%s\n\n", stmt.name, strings.TrimSpace(stmt.query))
			}
			clickhousetest.VerifyQuerySnapshot(t, schema.String())
		})
	}
}

func TestNewFactory_KeepsExplicitZeroCacheSettings(t *testing.T) {
	srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	defer srv.Close()

	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	cfg.AttributeMetadataCacheTTL = 0
	cfg.AttributeMetadataCacheMaxSize = 0

	f, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()

	assert.Zero(t, f.config.AttributeMetadataCacheTTL)
	assert.Zero(t, f.config.AttributeMetadataCacheMaxSize)
}

// TestSchemaTemplateFunctions_UnknownValue checks that a template which names a level or a
// type of attribute group that does not exist fails to render.
func TestSchemaTemplateFunctions_UnknownValue(t *testing.T) {
	params := schemaTemplateParams{layout: chtracestore.MapLayout{}}
	for template, wantErr := range map[string]string{
		`{{ .ColumnTypeFn "bytes" }}`: `"bytes" is not a type of attribute group`,
		`{{ .KeysFn "span" "text" }}`: `"text" is not a type of attribute group`,
		`{{ .KeysFn "trace" "str" }}`: `"trace" is not a level of attributes`,
	} {
		_, err := loadTemplate("test", template, params)
		require.ErrorContains(t, err, wantErr)
	}
}

func TestBaselineSchemaStatements(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		stmts, err := BaselineSchemaStatements()
		require.NoError(t, err)
		assert.Len(t, stmts, 12)
		assert.Len(t, SchemaObjects, 12)
		assert.Len(t, DropSchemaObjectsStatements, 13)
	})

	t.Run("first template error", func(t *testing.T) {
		orig := loadTemplate
		defer func() { loadTemplate = orig }()
		loadTemplate = func(_, _ string, _ any) (string, error) {
			return "", errors.New("mock template error")
		}
		_, err := BaselineSchemaStatements()
		require.ErrorContains(t, err, "mock template error")
	})

	t.Run("second template error", func(t *testing.T) {
		orig := loadTemplate
		defer func() { loadTemplate = orig }()
		calls := 0
		loadTemplate = func(name, tmplBody string, data any) (string, error) {
			calls++
			if calls == 2 {
				return "", errors.New("mock template error 2")
			}
			return orig(name, tmplBody, data)
		}
		_, err := BaselineSchemaStatements()
		require.ErrorContains(t, err, "mock template error 2")
	})
}

func TestRenderedMigrationFileInfo(t *testing.T) {
	b := newSchemaBuilder(Configuration{
		CreateSchema: true,
		TableEngine:  localTableEngine,
	}, nil)
	mfs, err := b.migrationSourceFS()
	require.NoError(t, err)
	f, err := mfs.Open("000001_initial_schema.up.sql")
	require.NoError(t, err)
	defer f.Close()
	info, err := f.Stat()
	require.NoError(t, err)
	assert.Equal(t, "000001_initial_schema.up.sql", info.Name())
	assert.Positive(t, info.Size())
	assert.Equal(t, fs.FileMode(0o444), info.Mode())
	assert.True(t, info.ModTime().IsZero())
	assert.False(t, info.IsDir())
	assert.Nil(t, info.Sys())
}

type mockSQLDriverConn struct {
	sqldriver.Conn
}

type mockSQLConnector struct {
	conn    sqldriver.Conn
	connErr error
	driver  sqldriver.Driver
}

func (m *mockSQLConnector) Connect(context.Context) (sqldriver.Conn, error) {
	if m.connErr != nil {
		return nil, m.connErr
	}
	return m.conn, nil
}

func (m *mockSQLConnector) Driver() sqldriver.Driver { return m.driver }

func TestContextConnectorAndConn(t *testing.T) {
	baseCtx, cancel := context.WithCancel(context.Background())
	cancel()

	connErr := errors.New("connect failed")
	cc := &contextConnector{
		inner: &mockSQLConnector{connErr: connErr},
		ctx:   baseCtx,
	}
	_, err := cc.Connect(context.Background())
	require.ErrorIs(t, err, connErr)
	assert.Nil(t, cc.Driver())

	plainConn := &contextConn{Conn: &mockSQLDriverConn{}, ctx: baseCtx}
	_, err = plainConn.ExecContext(context.Background(), "SELECT 1", nil)
	require.ErrorIs(t, err, sqldriver.ErrSkip)
	rows, err := plainConn.QueryContext(context.Background(), "SELECT 1", nil)
	if rows != nil {
		_ = rows.Close()
	}
	require.ErrorIs(t, err, sqldriver.ErrSkip)
}

func TestSchemaReadOnly_ErrorPaths(t *testing.T) {
	t.Run("schema_migrations table check query error", func(t *testing.T) {
		srv := clickhousetest.NewServer(clickhousetest.FailureConfig{
			"schema_migrations": errors.New("table check failed"),
		})
		defer srv.Close()
		cfg := Configuration{Protocol: "http", Addresses: []string{srv.Listener.Addr().String()}}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		err = checkSchemaReadOnly(context.Background(), conn, 2)
		require.ErrorContains(t, err, "failed to check schema_migrations table")
	})

	t.Run("schema_migrations version query error", func(t *testing.T) {
		srv := clickhousetest.NewServer(clickhousetest.FailureConfig{
			"FROM schema_migrations": errors.New("version read failed"),
		})
		defer srv.Close()
		// Wrap server so schema_migrations table check returns 1 row while SELECT FROM schema_migrations errors.
		wrapper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "name = 'schema_migrations'") {
				block := chproto.NewBlock()
				block.AddColumn("1", "UInt8")
				block.Append(uint8(1))
				var buf proto.Buffer
				block.Encode(&buf, clickhouse.ClientTCPProtocolVersion)
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(buf.Buf)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			srv.Config.Handler.ServeHTTP(w, r)
		}))
		defer wrapper.Close()

		cfg := Configuration{Protocol: "http", Addresses: []string{wrapper.Listener.Addr().String()}}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		err = checkSchemaReadOnly(context.Background(), conn, 2)
		require.ErrorContains(t, err, "failed to read database schema version")
	})

	t.Run("negative schema version refused", func(t *testing.T) {
		srv := schemaReadOnlyTestServer(t, true, -1, 0, nil)
		cfg := Configuration{Protocol: "http", Addresses: []string{srv.Listener.Addr().String()}}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		err = checkSchemaReadOnly(context.Background(), conn, 2)
		require.ErrorContains(t, err, "is invalid")
	})

	t.Run("spans columns query error", func(t *testing.T) {
		srv := clickhousetest.NewServer(clickhousetest.FailureConfig{
			"FROM system.columns": errors.New("columns read failed"),
		})
		defer srv.Close()
		cfg := Configuration{Protocol: "http", Addresses: []string{srv.Listener.Addr().String()}}
		opts, err := Options(context.Background(), cfg)
		require.NoError(t, err)
		conn, err := clickhouse.Open(opts)
		require.NoError(t, err)
		defer conn.Close()

		err = checkRequiredSpanColumns(context.Background(), conn)
		require.ErrorContains(t, err, "failed to read spans table columns")
	})
}

type mockSetVersionErrDriver struct {
	database.Driver
	err error
}

func (m *mockSetVersionErrDriver) SetVersion(int, bool) error {
	return m.err
}

func TestDrainingDatabaseDriver_SetVersionError(t *testing.T) {
	gate := newMigrationBodyGate()
	drv := &drainingDatabaseDriver{
		Driver: &mockSetVersionErrDriver{err: errors.New("set version failed")},
		gate:   gate,
	}
	err := drv.SetVersion(1, true)
	require.ErrorContains(t, err, "set version failed")
}

func TestSchemaBuilder_MigrationTemplateError(t *testing.T) {
	orig := loadTemplate
	defer func() { loadTemplate = orig }()
	loadTemplate = func(_, _ string, _ any) (string, error) {
		return "", errors.New("mock migration template error")
	}
	b := newSchemaBuilder(Configuration{CreateSchema: true, TableEngine: localTableEngine}, nil)
	_, err := b.migrationSourceFS()
	require.ErrorContains(t, err, "mock migration template error")
}
