// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerstorage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/storagetest"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/configauth"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/pdata/ptrace"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/internal/storageconfig"
	"github.com/jaegertracing/jaeger/internal/config/promcfg"
	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	esmetrics "github.com/jaegertracing/jaeger/internal/storage/metricstore/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/grpc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

type errorFactory struct {
	closeErr error
}

func (errorFactory) CreateTraceReader() (tracestore.Reader, error) {
	panic("not implemented")
}

func (errorFactory) CreateTraceWriter() (tracestore.Writer, error) {
	panic("not implemented")
}

func (errorFactory) CreateMetricsReader() (metricstore.Reader, error) { panic("not implemented") }

func (e errorFactory) Close() error {
	return e.closeErr
}

func setupMockServer(t *testing.T, response []byte, statusCode int) *httptest.Server {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		w.Write(response)
	}))
	require.NotNil(t, mockServer)
	t.Cleanup(mockServer.Close)

	return mockServer
}

func getVersionResponse(t *testing.T) []byte {
	versionResponse, e := json.Marshal(map[string]any{
		"version": map[string]any{
			"number": "7",
		},
	})
	require.NoError(t, e)
	return versionResponse
}

func TestGetExtension(t *testing.T) {
	idA := component.NewIDWithName(componentType, "a")
	idB := component.NewIDWithName(componentType, "b")
	otherTypeID := component.MustNewIDWithName("other_type", "a")
	unnamedExt := newStorageExt(ID, &Config{}, noopTelemetrySettings())
	extA := newStorageExt(idA, &Config{}, noopTelemetrySettings())
	extB := newStorageExt(idB, &Config{}, noopTelemetrySettings())

	tests := []struct {
		name        string
		extensions  map[component.ID]component.Component
		id          component.ID
		expected    Extension
		expectedErr string
	}{
		{
			name:       "no ID and one unnamed extension",
			extensions: map[component.ID]component.Component{ID: unnamedExt},
			expected:   unnamedExt,
		},
		{
			name:       "no ID and one named extension",
			extensions: map[component.ID]component.Component{idA: extA},
			expected:   extA,
		},
		{
			name: "no ID and an extension of another type",
			extensions: map[component.ID]component.Component{
				idA:         extA,
				otherTypeID: &mockNonHTTPExtension{},
			},
			expected: extA,
		},
		{
			name:       "no ID and two extensions",
			extensions: map[component.ID]component.Component{idA: extA, idB: extB},
			expectedErr: "multiple 'jaeger_storage' extensions are configured; " +
				"set storage_extension on each component that uses storage, " +
				"or declare all backends in one extension",
		},
		{
			name:        "no ID and no extension",
			extensions:  map[component.ID]component.Component{otherTypeID: &mockNonHTTPExtension{}},
			expectedErr: "cannot find extension 'jaeger_storage' (make sure it's defined earlier in the config)",
		},
		{
			name:        "no ID and a component that is not a storage extension",
			extensions:  map[component.ID]component.Component{ID: &mockNonHTTPExtension{}},
			expectedErr: "extension 'jaeger_storage' is not of expected type 'jaeger_storage'",
		},
		{
			name:       "ID of one of two extensions",
			extensions: map[component.ID]component.Component{idA: extA, idB: extB},
			id:         idB,
			expected:   extB,
		},
		{
			name:       "ID of the unnamed extension beside a named one",
			extensions: map[component.ID]component.Component{ID: unnamedExt, idA: extA},
			id:         ID,
			expected:   unnamedExt,
		},
		{
			name:       "ID that no extension has",
			extensions: map[component.ID]component.Component{ID: unnamedExt, idA: extA},
			id:         idB,
			expectedErr: "cannot find extension 'jaeger_storage/b' named by storage_extension " +
				"(make sure it's defined in the config)",
		},
		{
			name: "ID of another type",
			extensions: map[component.ID]component.Component{
				ID:          unnamedExt,
				otherTypeID: &mockNonHTTPExtension{},
			},
			id:          otherTypeID,
			expectedErr: "extension 'other_type/a' named by storage_extension is not a jaeger_storage extension",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			host := storagetest.NewStorageHost()
			for id, ext := range test.extensions {
				host.WithExtension(id, ext)
			}
			got, err := GetExtension(test.id, host)
			if test.expectedErr != "" {
				require.EqualError(t, err, test.expectedErr)
				return
			}
			require.NoError(t, err)
			require.Same(t, test.expected, got)
		})
	}
}

func TestDependencyID(t *testing.T) {
	idA := component.NewIDWithName(componentType, "a")
	require.Equal(t, ID, DependencyID(component.ID{}))
	require.Equal(t, idA, DependencyID(idA))
}

func TestFactoryErrorNamesTheExtension(t *testing.T) {
	cfg := &Config{
		Config: storageconfig.Config{
			TraceBackends: map[string]storageconfig.TraceBackend{
				"no-servers": {Cassandra: &cassandra.Options{}},
			},
			MetricBackends: map[string]storageconfig.MetricBackend{
				"no-servers": {Prometheus: &storageconfig.PrometheusConfiguration{}},
			},
		},
	}
	ext := newStorageExt(component.NewIDWithName(componentType, "a"), cfg, noopTelemetrySettings())
	require.NoError(t, ext.Start(t.Context(), componenttest.NewNopHost()))

	_, err := ext.TraceStorageFactory("foo")
	require.EqualError(t, err, "storage 'foo' not declared in 'jaeger_storage/a' extension configuration")

	_, err = ext.MetricStorageFactory("bar")
	require.EqualError(t, err, "metric storage 'bar' not declared in 'jaeger_storage/a' extension configuration")

	_, err = ext.TraceStorageFactory("no-servers")
	require.EqualError(t, err, "'jaeger_storage/a' extension: failed to initialize storage 'no-servers': Connection.Servers: non zero value required")

	_, err = ext.MetricStorageFactory("no-servers")
	require.ErrorContains(t, err, "failed to initialize metrics storage 'no-servers' in 'jaeger_storage/a' extension: ")
}

func TestStorageExtensionTenancyBlock(t *testing.T) {
	newExtension := func(t *testing.T, options tenancy.Options) Extension {
		ext, err := NewFactory().Create(
			t.Context(),
			extension.Settings{
				ID:                ID,
				TelemetrySettings: noopTelemetrySettings(),
				BuildInfo:         component.NewDefaultBuildInfo(),
			},
			&Config{
				Config: storageconfig.Config{
					TraceBackends: map[string]storageconfig.TraceBackend{
						"memory": {
							Memory: &memory.Configuration{
								MaxTraces: 10000,
							},
						},
					},
				},
				Tenancy: options,
			},
		)
		require.NoError(t, err)
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		require.NoError(t, ext.Start(t.Context(), host))
		t.Cleanup(func() {
			require.NoError(t, ext.Shutdown(context.Background()))
		})
		storageExt, err := GetExtension(component.ID{}, host)
		require.NoError(t, err)
		return storageExt
	}
	writeAs := func(t *testing.T, ext Extension, tenant string) error {
		factory, err := ext.TraceStorageFactory("memory")
		require.NoError(t, err)
		writer, err := factory.CreateTraceWriter()
		require.NoError(t, err)
		traces := ptrace.NewTraces()
		traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		return writer.WriteTraces(tenancy.WithTenant(t.Context(), tenant), traces)
	}

	t.Run("TenancyOptions returns the block", func(t *testing.T) {
		options := tenancy.Options{
			Enabled: true,
			Header:  "x-scope",
			Tenants: []string{"acme", "globex"},
		}
		require.Equal(t, options, newExtension(t, options).TenancyOptions())
	})

	t.Run("memory backend rejects an unknown non-empty tenant", func(t *testing.T) {
		ext := newExtension(t, tenancy.Options{Enabled: true, Tenants: []string{"acme"}})
		require.NoError(t, writeAs(t, ext, "acme"))
		require.ErrorContains(t, writeAs(t, ext, "globex"), "tenant is not in the configured tenant list")
	})

	t.Run("memory backend fails to initialize with an empty tenant list", func(t *testing.T) {
		ext := newExtension(t, tenancy.Options{Enabled: true})
		_, err := ext.TraceStorageFactory("memory")
		require.ErrorContains(t, err, "multi-tenancy is enabled with an empty tenant list")
	})

	t.Run("memory backend rejects the tenant of a legacy block", func(t *testing.T) {
		ext := newExtension(t, tenancy.Options{})
		legacyOptions := tenancy.Options{Enabled: true, Tenants: []string{"acme"}}
		resolvedOptions := tenancy.ResolvedOptions(ext.TenancyOptions(), legacyOptions, "jaeger_query", zap.NewNop())
		require.True(t, tenancy.NewManager(&resolvedOptions).Valid("acme"))

		require.EqualError(t, writeAs(t, ext, "acme"),
			`tenant "acme" received, but multi_tenancy is not enabled in jaeger_storage; `+
				"move the multi_tenancy block there")
		require.NoError(t, writeAs(t, ext, ""))
	})
}

func TestStorageFactoryBadShutdownError(t *testing.T) {
	shutdownError := errors.New("shutdown error")
	ext := storageExt{
		factories: map[string]tracestore.Factory{
			"foo": errorFactory{closeErr: shutdownError},
		},
	}
	err := ext.Shutdown(t.Context())
	require.ErrorIs(t, err, shutdownError)
}

func TestGetFactory(t *testing.T) {
	const name = "foo"
	const metricname = "bar"
	host := storagetest.NewStorageHost().WithExtension(ID, startStorageExtension(t, name, metricname))
	ext, err := GetExtension(component.ID{}, host)
	require.NoError(t, err)

	f, err := ext.TraceStorageFactory(name)
	require.NoError(t, err)
	require.NotNil(t, f)

	mf, err := ext.MetricStorageFactory(metricname)
	require.NoError(t, err)
	require.NotNil(t, mf)
}

func TestBadger(t *testing.T) {
	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"foo": {
				Badger: &badger.Config{
					Ephemeral:             true,
					MaintenanceInterval:   5,
					MetricsUpdateInterval: 10,
				},
			},
		},
	})
	ctx := t.Context()
	err := ext.Start(ctx, componenttest.NewNopHost())
	require.NoError(t, err)
	require.NoError(t, ext.Shutdown(ctx))
}

func TestGRPC(t *testing.T) {
	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"foo": {
				GRPC: &grpc.Config{
					ClientConfig: configgrpc.ClientConfig{
						Endpoint: "localhost:12345",
					},
				},
			},
		},
	})
	ctx := t.Context()
	err := ext.Start(ctx, componenttest.NewNopHost())
	require.NoError(t, err)
	require.NoError(t, ext.Shutdown(ctx))
}

func TestMetricBackends(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	tests := []struct {
		name   string
		config storageconfig.Config
	}{
		{
			name: "Prometheus",
			config: storageconfig.Config{
				MetricBackends: map[string]storageconfig.MetricBackend{
					"foo": {
						Prometheus: &storageconfig.PrometheusConfiguration{
							Configuration: promcfg.Configuration{
								ServerURL: mockServer.URL,
							},
						},
					},
				},
			},
		},
		{
			name: "Elasticsearch",
			config: storageconfig.Config{
				MetricBackends: map[string]storageconfig.MetricBackend{
					"foo": {
						Elasticsearch: &esmetrics.Configuration{Configuration: escfg.Configuration{
							Servers:  []string{mockServer.URL},
							LogLevel: "info",
						}},
					},
				},
			},
		},
		{
			name: "OpenSearch",
			config: storageconfig.Config{
				MetricBackends: map[string]storageconfig.MetricBackend{
					"foo": {
						Opensearch: &esmetrics.Configuration{Configuration: escfg.Configuration{
							Servers:  []string{mockServer.URL},
							LogLevel: "info",
						}},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext := makeStorageExtension(t, tt.config)
			ctx := t.Context()
			err := ext.Start(ctx, componenttest.NewNopHost())
			require.NoError(t, err)
			require.NoError(t, ext.Shutdown(ctx))
		})
	}
}

func TestMetricsBackendCloseError(t *testing.T) {
	shutdownError := errors.New("shutdown error")
	ext := storageExt{
		metricsFactories: map[string]storage.MetricStoreFactory{
			"foo": errorFactory{closeErr: shutdownError},
		},
	}
	err := ext.Shutdown(t.Context())
	require.ErrorIs(t, err, shutdownError)
}

func TestStartError(t *testing.T) {
	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"foo": {},
		},
	})
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.ErrorContains(t, err, "invalid configuration for trace storage 'foo'")
	require.ErrorContains(t, err, "empty configuration")
}

func TestMetricStorageStartError(t *testing.T) {
	tests := []struct {
		name          string
		config        storageconfig.Config
		expectedError string
	}{
		{
			name: "Prometheus backend initialization error",
			config: storageconfig.Config{
				MetricBackends: map[string]storageconfig.MetricBackend{
					"foo": {
						Prometheus: &storageconfig.PrometheusConfiguration{
							Configuration: promcfg.Configuration{},
						},
					},
				},
			},
			expectedError: "failed to initialize metrics storage 'foo'",
		},
		{
			name: "Elasticsearch backend initialization error",
			config: storageconfig.Config{
				MetricBackends: map[string]storageconfig.MetricBackend{
					"foo": {
						Elasticsearch: &esmetrics.Configuration{},
					},
				},
			},
			expectedError: "Servers: non zero value required",
		},
		{
			name: "OpenSearch backend initialization error",
			config: storageconfig.Config{
				MetricBackends: map[string]storageconfig.MetricBackend{
					"foo": {
						Opensearch: &esmetrics.Configuration{},
					},
				},
			},
			expectedError: "Servers: non zero value required",
		},
		{
			name: "ClickHouse backend initialization error",
			config: storageconfig.Config{
				MetricBackends: map[string]storageconfig.MetricBackend{
					"foo": {
						ClickHouse: &clickhouse.Configuration{},
					},
				},
			},
			expectedError: "failed to initialize metrics storage 'foo'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext := makeStorageExtension(t, tt.config)
			// With lazy initialization, Start() should not fail
			// Instead, errors occur when accessing the factory
			err := ext.Start(t.Context(), componenttest.NewNopHost())
			if err != nil {
				// Some backends may fail validation during Start()
				require.ErrorContains(t, err, tt.expectedError)
			} else {
				// If Start() succeeds, error should occur when accessing factory
				storageExt := ext.(Extension)
				_, err := storageExt.MetricStorageFactory("foo")
				require.ErrorContains(t, err, tt.expectedError)
			}
		})
	}
}

func TestElasticsearch(t *testing.T) {
	server := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"foo": {
				Elasticsearch: &escfg.Configuration{
					Servers:  []string{server.URL},
					LogLevel: "error",
				},
			},
		},
	})
	ctx := t.Context()
	err := ext.Start(ctx, componenttest.NewNopHost())
	require.NoError(t, err)
	require.NoError(t, ext.Shutdown(ctx))
}

func TestOpenSearch(t *testing.T) {
	server := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"foo": {
				Opensearch: &escfg.Configuration{
					Servers:  []string{server.URL},
					LogLevel: "error",
				},
			},
		},
	})
	ctx := t.Context()
	err := ext.Start(ctx, componenttest.NewNopHost())
	require.NoError(t, err)
	require.NoError(t, ext.Shutdown(ctx))
}

func TestCassandraError(t *testing.T) {
	// since we cannot successfully create storage factory for Cassandra
	// without running a Cassandra server, we only test the error case.
	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"cassandra": {
				Cassandra: &cassandra.Options{},
			},
		},
	})
	// With lazy initialization, Start() should not fail
	// Instead, errors occur when accessing the factory
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	if err != nil {
		// Config validation may catch this during Start()
		require.ErrorContains(t, err, "Servers: non zero value required")
	} else {
		// If Start() succeeds, error should occur when accessing factory
		storageExt := ext.(Extension)
		_, err := storageExt.TraceStorageFactory("cassandra")
		require.ErrorContains(t, err, "failed to initialize storage 'cassandra'")
		require.ErrorContains(t, err, "Servers: non zero value required")
	}
}

func TestClickHouse(t *testing.T) {
	testServer := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(testServer.Close)
	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"foo": {
				ClickHouse: &clickhouse.Configuration{
					Protocol: "http",
					Addresses: []string{
						testServer.Listener.Addr().String(),
					},
				},
			},
		},
	})
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)
	require.NoError(t, ext.Shutdown(t.Context()))
}

func noopTelemetrySettings() component.TelemetrySettings {
	return component.TelemetrySettings{
		Logger:         zap.L(),
		TracerProvider: nooptrace.NewTracerProvider(),
		MeterProvider:  noopmetric.NewMeterProvider(),
	}
}

func makeStorageExtension(t *testing.T, config storageconfig.Config) component.Component {
	extensionFactory := NewFactory()
	ctx := t.Context()
	ext, err := extensionFactory.Create(
		ctx,
		extension.Settings{
			ID:                ID,
			TelemetrySettings: noopTelemetrySettings(),
			BuildInfo:         component.NewDefaultBuildInfo(),
		},
		&Config{Config: config},
	)
	require.NoError(t, err)
	return ext
}

func TestStorageBackend_DefaultCases(t *testing.T) {
	config := storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"unconfigured": {},
		},
	}

	ext := makeStorageExtension(t, config)
	err := ext.Start(t.Context(), componenttest.NewNopHost())

	require.Error(t, err)
	require.Contains(t, err.Error(), "empty configuration")

	config = storageconfig.Config{
		MetricBackends: map[string]storageconfig.MetricBackend{
			"unconfigured": {},
		},
	}

	ext = makeStorageExtension(t, config)
	err = ext.Start(t.Context(), componenttest.NewNopHost())
	require.Error(t, err)
	require.Contains(t, err.Error(), "empty configuration")
}

func startStorageExtension(t *testing.T, memstoreName string, promstoreName string) component.Component {
	config := storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			memstoreName: {
				Memory: &memory.Configuration{
					MaxTraces: 10000,
				},
			},
		},
		MetricBackends: map[string]storageconfig.MetricBackend{
			promstoreName: {
				Prometheus: &storageconfig.PrometheusConfiguration{
					Configuration: promcfg.Configuration{
						ServerURL: "localhost:12345",
					},
				},
			},
		},
	}
	require.NoError(t, (&Config{Config: config}).Validate())

	ext := makeStorageExtension(t, config)
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, ext.Shutdown(context.Background()))
	})
	return ext
}

// Test authenticator resolution - exact component ID.
func TestGetAuthenticator_Success(t *testing.T) {
	tests := []struct {
		name string
		id   component.ID
	}{
		{
			name: "type only",
			id:   component.MustNewID("sigv4auth"),
		},
		{
			name: "type and name",
			id:   component.MustNewIDWithName("basicauth", "prom"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockAuth := &mockHTTPAuthenticator{}
			host := storagetest.NewStorageHost().WithExtension(tt.id, mockAuth)
			ext := newStorageExt(ID, &Config{}, noopTelemetrySettings())

			auth, err := ext.getAuthenticator(host, tt.id)
			require.NoError(t, err)
			require.Same(t, mockAuth, auth)
		})
	}
}

// Test authenticator not found
func TestGetAuthenticator_NotFound(t *testing.T) {
	host := componenttest.NewNopHost()

	cfg := &Config{}
	ext := newStorageExt(ID, cfg, noopTelemetrySettings())

	auth, err := ext.getAuthenticator(host, component.MustNewID("nonexistent"))
	require.Error(t, err)
	require.Nil(t, auth)
	require.Contains(t, err.Error(), "authenticator extension 'nonexistent' not found")
}

// Test authenticator wrong type
func TestGetAuthenticator_WrongType(t *testing.T) {
	mockExt := &mockNonHTTPExtension{}

	host := storagetest.NewStorageHost().
		WithExtension(component.MustNewID("wrongtype"), mockExt)

	cfg := &Config{}
	ext := newStorageExt(ID, cfg, noopTelemetrySettings())

	auth, err := ext.getAuthenticator(host, component.MustNewID("wrongtype"))
	require.Nil(t, auth)
	require.EqualError(t, err, "extension 'wrongtype' does not implement extensionauth.HTTPClient")
}

func TestGetAuthenticator_SelectsExactIDOverSameName(t *testing.T) {
	exact := &mockHTTPAuthenticator{}
	sameName := &mockHTTPAuthenticator{}
	host := storagetest.NewStorageHost().
		WithExtension(component.MustNewID("basicauth"), exact).
		WithExtension(component.MustNewIDWithName("basicauth", "basicauth"), sameName)

	ext := newStorageExt(ID, &Config{}, noopTelemetrySettings())

	// Repeat so that a lookup which depends on map iteration order gets caught.
	for range 100 {
		auth, err := ext.getAuthenticator(host, component.MustNewID("basicauth"))
		require.NoError(t, err)
		require.Same(t, exact, auth)
	}
}

func TestGetAuthenticator_RejectsNamePartOrTypeOnly(t *testing.T) {
	tests := []struct {
		name            string
		authenticatorID component.ID
		extensionID     component.ID
		errContains     string
	}{
		{
			name:            "name part",
			authenticatorID: component.MustNewID("prom"),
			extensionID:     component.MustNewIDWithName("basicauth", "prom"),
			errContains:     "authenticator extension 'prom' not found",
		},
		{
			name:            "type only",
			authenticatorID: component.MustNewID("sigv4auth"),
			extensionID:     component.MustNewIDWithName("sigv4auth", "sigv4auth"),
			errContains:     "authenticator extension 'sigv4auth' not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := storagetest.NewStorageHost().
				WithExtension(tt.extensionID, &mockHTTPAuthenticator{})
			ext := newStorageExt(ID, &Config{}, noopTelemetrySettings())

			auth, err := ext.getAuthenticator(host, tt.authenticatorID)
			require.Nil(t, auth)
			require.ErrorContains(t, err, tt.errContains)
		})
	}
}

// Test metric backend with valid authenticator
func TestMetricBackendWithAuthenticator(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	mockAuth := &mockHTTPAuthenticator{}

	host := storagetest.NewStorageHost().
		WithExtension(ID, makeStorageExtension(t, storageconfig.Config{
			MetricBackends: map[string]storageconfig.MetricBackend{
				"prometheus": {
					Prometheus: &storageconfig.PrometheusConfiguration{
						Configuration: promcfg.Configuration{
							ServerURL: mockServer.URL,
						},
						Authentication: escfg.Authentication{
							Config: configauth.Config{
								AuthenticatorID: component.MustNewID("sigv4auth"),
							},
						},
					},
				},
			},
		})).
		WithExtension(component.MustNewID("sigv4auth"), mockAuth)

	ext := host.GetExtensions()[ID]
	require.NoError(t, ext.Start(t.Context(), host))

	factory, err := ext.(Extension).MetricStorageFactory("prometheus")
	require.NoError(t, err)
	require.NotNil(t, factory)

	t.Cleanup(func() {
		require.NoError(t, ext.(extension.Extension).Shutdown(context.Background()))
	})
}

// Test metric backend with invalid authenticator name
func TestMetricBackendWithInvalidAuthenticator(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)

	config := storageconfig.Config{
		MetricBackends: map[string]storageconfig.MetricBackend{
			"prometheus": {
				Prometheus: &storageconfig.PrometheusConfiguration{
					Configuration: promcfg.Configuration{
						ServerURL: mockServer.URL,
					},
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("sigv4auth"),
						},
					},
				},
			},
		},
	}

	ext := makeStorageExtension(t, config)
	// With lazy initialization, Start() should not fail
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)

	// Error should occur when accessing factory
	storageExt := ext.(Extension)
	_, err = storageExt.MetricStorageFactory("prometheus")
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get HTTP authenticator")
}

// Mock HTTP authenticator for testing
type mockHTTPAuthenticator struct {
	component.Component
}

func (*mockHTTPAuthenticator) RoundTripper(base http.RoundTripper) (http.RoundTripper, error) {
	return &mockRoundTripper{base: base}, nil
}

func (*mockHTTPAuthenticator) Start(context.Context, component.Host) error {
	return nil
}

func (*mockHTTPAuthenticator) Shutdown(context.Context) error {
	return nil
}

// Mock RoundTripper for testing
type mockRoundTripper struct {
	base http.RoundTripper
}

func (m *mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer mock-token")
	if m.base != nil {
		return m.base.RoundTrip(req)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

// Mock non-HTTP extension for testing wrong type scenario
type mockNonHTTPExtension struct {
	component.Component
}

func (*mockNonHTTPExtension) Start(context.Context, component.Host) error {
	return nil
}

func (*mockNonHTTPExtension) Shutdown(context.Context) error {
	return nil
}

// Test resolveAuthenticator helper
func TestResolveAuthenticator(t *testing.T) {
	const (
		backendType = "elasticsearch"
		backendName = "test"
	)

	tests := []struct {
		name        string
		authCfg     escfg.Authentication
		setupHost   func() component.Host
		wantErr     bool
		errContains string
	}{
		{
			name:      "empty authenticator returns nil",
			authCfg:   escfg.Authentication{},
			setupHost: componenttest.NewNopHost,
			wantErr:   false,
		},
		{
			name: "valid authenticator",
			authCfg: escfg.Authentication{
				Config: configauth.Config{
					AuthenticatorID: component.MustNewID("sigv4auth"),
				},
			},
			setupHost: func() component.Host {
				return storagetest.NewStorageHost().
					WithExtension(component.MustNewID("sigv4auth"), &mockHTTPAuthenticator{})
			},
			wantErr: false,
		},
		{
			name: "authenticator not found",
			authCfg: escfg.Authentication{
				Config: configauth.Config{
					AuthenticatorID: component.MustNewID("notfound"),
				},
			},
			setupHost:   componenttest.NewNopHost,
			wantErr:     true,
			errContains: "failed to get HTTP authenticator for elasticsearch backend 'test'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			telset := telemetry.Settings{
				Logger:         zap.L(),
				TracerProvider: nooptrace.NewTracerProvider(),
				MeterProvider:  noopmetric.NewMeterProvider(),
			}
			ext := &storageExt{telset: telset}
			host := tt.setupHost()

			auth, err := ext.resolveAuthenticator(host, tt.authCfg, backendType, backendName)

			if tt.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.errContains)
				return
			}
			require.NoError(t, err)
			// Check if authenticator ID is empty
			if tt.authCfg.AuthenticatorID.String() == "" {
				require.Nil(t, auth)
			} else {
				require.NotNil(t, auth)
			}
		})
	}
}

// Test getAuthenticator with empty authenticator name
func TestGetAuthenticatorEmptyName(t *testing.T) {
	cfg := &Config{}
	ext := newStorageExt(ID, cfg, noopTelemetrySettings())

	host := componenttest.NewNopHost()

	// Call with empty authenticator name
	auth, err := ext.getAuthenticator(host, component.ID{})

	require.NoError(t, err)
	require.Nil(t, auth)
}

// Test Elasticsearch with valid authenticator integration
func TestElasticsearchWithAuthenticator(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	mockAuth := &mockHTTPAuthenticator{}

	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"elasticsearch": {
				Elasticsearch: &escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("sigv4auth"),
						},
					},
				},
			},
		},
	})
	host := storagetest.NewStorageHost().
		WithExtension(ID, ext).
		WithExtension(component.MustNewID("sigv4auth"), mockAuth)

	err := ext.Start(t.Context(), host)
	require.NoError(t, err)
	require.NoError(t, ext.Shutdown(t.Context()))
}

// Test OpenSearch with valid authenticator integration
func TestOpenSearchWithAuthenticator(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	mockAuth := &mockHTTPAuthenticator{}

	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"opensearch": {
				Opensearch: &escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("sigv4auth"),
						},
					},
				},
			},
		},
	})
	host := storagetest.NewStorageHost().
		WithExtension(ID, ext).
		WithExtension(component.MustNewID("sigv4auth"), mockAuth)

	err := ext.Start(t.Context(), host)
	require.NoError(t, err)
	require.NoError(t, ext.Shutdown(t.Context()))
}

// Test Elasticsearch with missing authenticator
func TestElasticsearchWithMissingAuthenticator(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)

	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"elasticsearch": {
				Elasticsearch: &escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("nonexistent"),
						},
					},
				},
			},
		},
	})
	// With lazy initialization, Start() should not fail
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)

	// Error should occur when accessing factory
	storageExt := ext.(Extension)
	_, err = storageExt.TraceStorageFactory("elasticsearch")
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get HTTP authenticator")
}

// Test OpenSearch trace backend with missing authenticator
func TestOpenSearchTraceWithMissingAuthenticator(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)

	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"opensearch": {
				Opensearch: &escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("nonexistent"),
						},
					},
				},
			},
		},
	})
	// With lazy initialization, Start() should not fail
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)

	// Error should occur when accessing factory
	storageExt := ext.(Extension)
	_, err = storageExt.TraceStorageFactory("opensearch")
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get HTTP authenticator")
}

// Test Elasticsearch with wrong authenticator type
func TestElasticsearchWithWrongAuthenticatorType(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	wrongAuth := &mockNonHTTPExtension{}

	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"elasticsearch": {
				Elasticsearch: &escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("wrongtype"),
						},
					},
				},
			},
		},
	})
	host := storagetest.NewStorageHost().
		WithExtension(ID, ext).
		WithExtension(component.MustNewID("wrongtype"), wrongAuth)

	// With lazy initialization, Start() should not fail
	err := ext.Start(t.Context(), host)
	require.NoError(t, err)

	// Error should occur when accessing factory
	storageExt := ext.(Extension)
	_, err = storageExt.TraceStorageFactory("elasticsearch")
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not implement extensionauth.HTTPClient")
}

// Test OpenSearch with wrong authenticator type
func TestOpenSearchWithWrongAuthenticatorType(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	wrongAuth := &mockNonHTTPExtension{}

	ext := makeStorageExtension(t, storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"opensearch": {
				Opensearch: &escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("wrongtype"),
						},
					},
				},
			},
		},
	})
	host := storagetest.NewStorageHost().
		WithExtension(ID, ext).
		WithExtension(component.MustNewID("wrongtype"), wrongAuth)

	// With lazy initialization, Start() should not fail
	err := ext.Start(t.Context(), host)
	require.NoError(t, err)

	// Error should occur when accessing factory
	storageExt := ext.(Extension)
	_, err = storageExt.TraceStorageFactory("opensearch")
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not implement extensionauth.HTTPClient")
}

// Test Elasticsearch metrics backend with invalid authenticator
func TestElasticsearchMetricsWithInvalidAuthenticator(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)

	ext := makeStorageExtension(t, storageconfig.Config{
		MetricBackends: map[string]storageconfig.MetricBackend{
			"elasticsearch": {
				Elasticsearch: &esmetrics.Configuration{Configuration: escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("nonexistent"),
						},
					},
				}},
			},
		},
	})
	// With lazy initialization, Start() should not fail
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)

	// Error should occur when accessing factory
	storageExt := ext.(Extension)
	_, err = storageExt.MetricStorageFactory("elasticsearch")
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get HTTP authenticator")
}

// Test OpenSearch metrics backend with invalid authenticator
func TestOpenSearchMetricsWithInvalidAuthenticator(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)

	ext := makeStorageExtension(t, storageconfig.Config{
		MetricBackends: map[string]storageconfig.MetricBackend{
			"opensearch": {
				Opensearch: &esmetrics.Configuration{Configuration: escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
					Authentication: escfg.Authentication{
						Config: configauth.Config{
							AuthenticatorID: component.MustNewID("nonexistent"),
						},
					},
				}},
			},
		},
	})
	// With lazy initialization, Start() should not fail
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)

	// Error should occur when accessing factory
	storageExt := ext.(Extension)
	_, err = storageExt.MetricStorageFactory("opensearch")
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get HTTP authenticator")
}

// TestLazyInitialization tests that factories are only created when accessed
func TestLazyInitialization(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)

	config := storageconfig.Config{
		TraceBackends: map[string]storageconfig.TraceBackend{
			"memory1": {
				Memory: &memory.Configuration{
					MaxTraces: 10000,
				},
			},
			"memory2": {
				Memory: &memory.Configuration{
					MaxTraces: 5000,
				},
			},
			"elasticsearch": {
				Elasticsearch: &escfg.Configuration{
					Servers:  []string{mockServer.URL},
					LogLevel: "error",
				},
			},
		},
	}

	ext := makeStorageExtension(t, config)
	storageExt := ext.(*storageExt)

	// Start should succeed without initializing any factories
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)

	// Verify no factories have been created yet
	storageExt.factoryMu.Lock()
	require.Empty(t, storageExt.factories, "No factories should be initialized after Start()")
	storageExt.factoryMu.Unlock()

	// Access memory1 - should initialize only that factory
	f1, err := storageExt.TraceStorageFactory("memory1")
	require.NoError(t, err)
	require.NotNil(t, f1)

	storageExt.factoryMu.Lock()
	require.Len(t, storageExt.factories, 1, "Only one factory should be initialized")
	require.Contains(t, storageExt.factories, "memory1")
	storageExt.factoryMu.Unlock()

	// Access elasticsearch - should initialize another factory
	f2, err := storageExt.TraceStorageFactory("elasticsearch")
	require.NoError(t, err)
	require.NotNil(t, f2)

	storageExt.factoryMu.Lock()
	require.Len(t, storageExt.factories, 2, "Two factories should be initialized")
	require.Contains(t, storageExt.factories, "memory1")
	require.Contains(t, storageExt.factories, "elasticsearch")
	storageExt.factoryMu.Unlock()

	// Access memory1 again - should return cached factory
	f1Again, err := storageExt.TraceStorageFactory("memory1")
	require.NoError(t, err)
	require.Same(t, f1, f1Again, "Should return the same cached factory instance")

	// memory2 should still not be initialized
	storageExt.factoryMu.Lock()
	require.NotContains(t, storageExt.factories, "memory2", "memory2 should not be initialized yet")
	storageExt.factoryMu.Unlock()

	require.NoError(t, ext.Shutdown(t.Context()))
}

// TestLazyInitializationMetrics tests lazy initialization for metric storage
func TestLazyInitializationMetrics(t *testing.T) {
	mockServer := setupMockServer(t, getVersionResponse(t), http.StatusOK)

	config := storageconfig.Config{
		MetricBackends: map[string]storageconfig.MetricBackend{
			"prometheus1": {
				Prometheus: &storageconfig.PrometheusConfiguration{
					Configuration: promcfg.Configuration{
						ServerURL: mockServer.URL,
					},
				},
			},
			"prometheus2": {
				Prometheus: &storageconfig.PrometheusConfiguration{
					Configuration: promcfg.Configuration{
						ServerURL: mockServer.URL,
					},
				},
			},
		},
	}

	ext := makeStorageExtension(t, config)
	storageExt := ext.(*storageExt)

	// Start should succeed without initializing any factories
	err := ext.Start(t.Context(), componenttest.NewNopHost())
	require.NoError(t, err)

	// Verify no factories have been created yet
	storageExt.factoryMu.Lock()
	require.Empty(t, storageExt.metricsFactories, "No metric factories should be initialized after Start()")
	storageExt.factoryMu.Unlock()

	// Access prometheus1 - should initialize only that factory
	mf1, err := storageExt.MetricStorageFactory("prometheus1")
	require.NoError(t, err)
	require.NotNil(t, mf1)

	storageExt.factoryMu.Lock()
	require.Len(t, storageExt.metricsFactories, 1, "Only one metric factory should be initialized")
	require.Contains(t, storageExt.metricsFactories, "prometheus1")
	storageExt.factoryMu.Unlock()

	// prometheus2 should still not be initialized
	storageExt.factoryMu.Lock()
	require.NotContains(t, storageExt.metricsFactories, "prometheus2", "prometheus2 should not be initialized yet")
	storageExt.factoryMu.Unlock()

	require.NoError(t, ext.Shutdown(t.Context()))
}
