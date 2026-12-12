// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerstorage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/jaegertracing/jaeger/cmd/internal/storageconfig"
	"github.com/jaegertracing/jaeger/internal/config/promcfg"
	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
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

type wrappedFactory struct {
	tracestore.Factory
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

func TestStorageFactoryBadHostError(t *testing.T) {
	_, err := getStorageFactory("something", componenttest.NewNopHost())
	require.ErrorContains(t, err, "cannot find extension")
}

func TestStorageFactoryBadNameError(t *testing.T) {
	host := storagetest.NewStorageHost().WithExtension(ID, startStorageExtension(t, "foo", ""))
	_, err := getStorageFactory("bar", host)
	require.ErrorContains(t, err, "not declared")
}

func TestMetricsFactoryBadHostError(t *testing.T) {
	_, err := GetMetricStorageFactory("something", componenttest.NewNopHost())
	require.ErrorContains(t, err, "cannot find extension")
}

func TestMetricsFactoryBadNameError(t *testing.T) {
	host := storagetest.NewStorageHost().WithExtension(ID, startStorageExtension(t, "", "foo"))
	_, err := GetMetricStorageFactory("bar", host)
	require.ErrorContains(t, err, "not declared")
}

func TestStorageExtensionType(t *testing.T) {
	host := storagetest.NewStorageHost().WithExtension(ID, startStorageExtension(t, "", "foo"))
	_, err := findExtension(host)
	require.NoError(t, err)
}

func TestStorageTenancyOptions(t *testing.T) {
	t.Run("matching lists are order independent", func(t *testing.T) {
		ext := startStorageExtension(t, "memory", "").(*storageExt)
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"a", "b"}}, "memory"))
		_, err := GetTraceStoreFactory("memory", host)
		require.NoError(t, err)
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"b", "a"}}, "memory"))
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{}, "memory"))
	})

	t.Run("different lists fail after initialization", func(t *testing.T) {
		ext := startStorageExtension(t, "memory", "").(*storageExt)
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"a"}}, "memory"))
		_, err := GetTraceStoreFactory("memory", host)
		require.NoError(t, err)
		require.ErrorContains(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"b"}}, "memory"), "conflicting multi_tenancy tenant lists")
	})

	t.Run("enabled list conflicts with unrestricted tenancy on shared memory", func(t *testing.T) {
		ext := startStorageExtension(t, "memory", "").(*storageExt)
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"a"}}, "memory"))
		require.ErrorContains(t, ConfigureTenancy(host, tenancy.Options{Enabled: true}, "memory"), "conflicting multi_tenancy tenant lists for storage \"memory\"")
	})

	t.Run("empty list fails before initialization", func(t *testing.T) {
		ext := startStorageExtension(t, "memory", "").(*storageExt)
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true}, "memory"))
		_, err := GetTraceStoreFactory("memory", host)
		require.ErrorContains(t, err, "multi-tenancy is enabled with an empty tenant list")
	})

	t.Run("empty list fails after initialization", func(t *testing.T) {
		ext := startStorageExtension(t, "memory", "").(*storageExt)
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		_, err := GetTraceStoreFactory("memory", host)
		require.NoError(t, err)
		require.ErrorContains(t, ConfigureTenancy(host, tenancy.Options{Enabled: true}, "memory"), "multi-tenancy is enabled with an empty tenant list")
	})

	t.Run("list set after initialization is enforced", func(t *testing.T) {
		ext := startStorageExtension(t, "memory", "").(*storageExt)
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		factory, err := GetTraceStoreFactory("memory", host)
		require.NoError(t, err)
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"allowed"}}, "memory"))

		writer, err := factory.CreateTraceWriter()
		require.NoError(t, err)
		traces := ptrace.NewTraces()
		traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		require.ErrorContains(t,
			writer.WriteTraces(tenancy.WithTenant(t.Context(), "outside"), traces),
			"tenant is not in the configured tenant list")
		require.NoError(t, writer.WriteTraces(tenancy.WithTenant(t.Context(), "allowed"), traces))
	})

	t.Run("list is refused when the memory factory cannot take it", func(t *testing.T) {
		ext := startStorageExtension(t, "memory", "").(*storageExt)
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		_, err := GetTraceStoreFactory("memory", host)
		require.NoError(t, err)
		// Stands in for a decorator that wraps the memory factory.
		ext.factories["memory"] = wrappedFactory{ext.factories["memory"]}

		err = ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"allowed"}}, "memory")
		require.ErrorContains(t, err, `cannot apply multi_tenancy tenant list to storage "memory"`)
		require.NotContains(t, ext.tenancyOptions, "memory")
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{}, "memory"))
	})

	t.Run("unknown storage extension", func(t *testing.T) {
		require.ErrorContains(t, ConfigureTenancy(componenttest.NewNopHost(), tenancy.Options{}), "cannot find extension")
	})
}

func TestStorageTenancyOptionsAreScopedToConfiguredBackends(t *testing.T) {
	newHost := func(t *testing.T, backends map[string]storageconfig.TraceBackend) component.Host {
		ext := makeStorageExtension(t, storageconfig.Config{TraceBackends: backends})
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		require.NoError(t, ext.Start(t.Context(), host))
		t.Cleanup(func() {
			require.NoError(t, ext.Shutdown(t.Context()))
		})
		return host
	}

	elasticsearch := storageconfig.TraceBackend{
		Elasticsearch: &escfg.Configuration{Servers: []string{"http://localhost:9200"}},
	}
	memoryBackend := storageconfig.TraceBackend{
		Memory: &memory.Configuration{MaxTraces: 10000},
	}

	t.Run("separate Elasticsearch and memory backends", func(t *testing.T) {
		for _, remoteFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("remote starts first=%t", remoteFirst), func(t *testing.T) {
				host := newHost(t, map[string]storageconfig.TraceBackend{
					"query":  elasticsearch,
					"remote": memoryBackend,
				})
				configureQuery := func() {
					require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true}, "query"))
				}
				configureRemote := func() {
					require.NoError(t, ConfigureTenancy(host, tenancy.Options{}, "remote"))
					_, err := GetTraceStoreFactory("remote", host)
					require.NoError(t, err)
				}

				if remoteFirst {
					configureRemote()
					configureQuery()
				} else {
					configureQuery()
					configureRemote()
				}
			})
		}
	})

	t.Run("different lists on Elasticsearch backends", func(t *testing.T) {
		host := newHost(t, map[string]storageconfig.TraceBackend{
			"query":  elasticsearch,
			"remote": elasticsearch,
		})
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true}, "query"))
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"team-a"}}, "remote"))
	})

	t.Run("failure on a later name leaves earlier names unchanged", func(t *testing.T) {
		ext := makeStorageExtension(t, storageconfig.Config{TraceBackends: map[string]storageconfig.TraceBackend{
			"first":  memoryBackend,
			"second": memoryBackend,
		}})
		host := storagetest.NewStorageHost().WithExtension(ID, ext)
		require.NoError(t, ext.Start(t.Context(), host))
		t.Cleanup(func() {
			require.NoError(t, ext.Shutdown(t.Context()))
		})
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"team-a"}}, "second"))

		err := ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"team-b"}}, "first", "second")
		require.ErrorContains(t, err, "conflicting multi_tenancy tenant lists for storage \"second\"")
		storage := ext.(*storageExt)
		require.NotContains(t, storage.tenancyOptions, "first")
		require.Equal(t, []string{"team-a"}, storage.tenancyOptions["second"].Tenants)
	})

	t.Run("different lists on distinct memory backends", func(t *testing.T) {
		host := newHost(t, map[string]storageconfig.TraceBackend{
			"query":  memoryBackend,
			"remote": memoryBackend,
		})
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"team-a"}}, "query"))
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"team-b"}}, "remote"))
	})
}

func TestStorageExtensionTenancyBlock(t *testing.T) {
	newHost := func(t *testing.T, options tenancy.Options) component.Host {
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
		return host
	}
	writeAs := func(t *testing.T, host component.Host, tenant string) error {
		factory, err := GetTraceStoreFactory("memory", host)
		require.NoError(t, err)
		writer, err := factory.CreateTraceWriter()
		require.NoError(t, err)
		traces := ptrace.NewTraces()
		traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		return writer.WriteTraces(tenancy.WithTenant(t.Context(), tenant), traces)
	}

	t.Run("GetTenancyOptions returns the block", func(t *testing.T) {
		options := tenancy.Options{
			Enabled: true,
			Header:  "x-scope",
			Tenants: []string{"acme", "globex"},
		}
		got, err := GetTenancyOptions(newHost(t, options))
		require.NoError(t, err)
		require.Equal(t, options, got)
	})

	t.Run("GetTenancyOptions fails without the extension", func(t *testing.T) {
		_, err := GetTenancyOptions(componenttest.NewNopHost())
		require.ErrorContains(t, err, "cannot find extension")
	})

	t.Run("memory backend rejects an unknown non-empty tenant", func(t *testing.T) {
		host := newHost(t, tenancy.Options{Enabled: true, Tenants: []string{"acme"}})
		require.NoError(t, writeAs(t, host, "acme"))
		require.ErrorContains(t, writeAs(t, host, "globex"), "tenant is not in the configured tenant list")
	})

	t.Run("memory backend fails to initialize with an empty tenant list", func(t *testing.T) {
		host := newHost(t, tenancy.Options{Enabled: true})
		_, err := GetTraceStoreFactory("memory", host)
		require.ErrorContains(t, err, "multi-tenancy is enabled with an empty tenant list")
	})

	t.Run("block of a server does not replace the block of the extension", func(t *testing.T) {
		host := newHost(t, tenancy.Options{Enabled: true, Tenants: []string{"acme"}})
		require.NoError(t, writeAs(t, host, "acme"))
		require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Tenants: []string{"globex"}}, "memory"))
		require.NoError(t, writeAs(t, host, "acme"))
		require.ErrorContains(t, writeAs(t, host, "globex"), "tenant is not in the configured tenant list")
	})
}

func TestServerBlockReachesOnlyMemoryBackend(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	telset := noopTelemetrySettings()
	telset.Logger = zap.New(core)
	ext, err := NewFactory().Create(
		t.Context(),
		extension.Settings{
			ID:                ID,
			TelemetrySettings: telset,
			BuildInfo:         component.NewDefaultBuildInfo(),
		},
		&Config{
			Config: storageconfig.Config{
				TraceBackends: map[string]storageconfig.TraceBackend{
					"remote": {
						GRPC: &grpc.Config{
							ClientConfig: configgrpc.ClientConfig{
								Endpoint: "localhost:12345",
							},
							TenancyLegacy: tenancy.Options{Enabled: true},
						},
					},
				},
			},
		},
	)
	require.NoError(t, err)
	host := storagetest.NewStorageHost().WithExtension(ID, ext)
	require.NoError(t, ext.Start(t.Context(), host))
	t.Cleanup(func() {
		require.NoError(t, ext.Shutdown(context.Background()))
	})

	require.NoError(t, ConfigureTenancy(host, tenancy.Options{Enabled: true, Header: "x-query"}, "remote"))
	_, err = GetTraceStoreFactory("remote", host)
	require.NoError(t, err)

	// The gRPC backend falls back to its own legacy block, which it would
	// ignore if it had received the block of the server.
	warnings := logs.FilterMessage("multi_tenancy under the gRPC storage backend is deprecated").All()
	require.Len(t, warnings, 1)
	require.Equal(t, "remote", warnings[0].ContextMap()["storage"])
	require.Zero(t, logs.FilterMessage("multi_tenancy under the gRPC storage backend is deprecated and is ignored").Len())
}

func TestGetTenancyOptionsWithFallback(t *testing.T) {
	extensionBlock := tenancy.Options{
		Enabled: true,
		Tenants: []string{"acme"},
	}
	legacy := tenancy.Options{
		Enabled: true,
		Tenants: []string{"globex"},
	}
	tests := []struct {
		name            string
		extensionBlock  tenancy.Options
		expected        tenancy.Options
		expectedWarning string
	}{
		{
			name:            "block of the extension is enabled",
			extensionBlock:  extensionBlock,
			expected:        extensionBlock,
			expectedWarning: "multi_tenancy under jaeger_query is deprecated and is ignored",
		},
		{
			name:            "block of the extension is not enabled",
			extensionBlock:  tenancy.Options{},
			expected:        legacy,
			expectedWarning: "multi_tenancy under jaeger_query is deprecated",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extensionCore, extensionLogs := observer.New(zapcore.WarnLevel)
			telset := noopTelemetrySettings()
			telset.Logger = zap.New(extensionCore)
			ext := newStorageExt(
				&Config{
					Tenancy: test.extensionBlock,
				},
				telset,
			)
			host := storagetest.NewStorageHost().WithExtension(ID, ext)

			callerCore, callerLogs := observer.New(zapcore.WarnLevel)
			got, err := GetTenancyOptionsWithFallback(host, legacy, "jaeger_query", zap.New(callerCore))
			require.NoError(t, err)
			require.Equal(t, test.expected, got)
			require.Len(t, callerLogs.All(), 1)
			require.Equal(t, test.expectedWarning, callerLogs.All()[0].Message)
			require.Empty(t, extensionLogs.All())
		})
	}

	t.Run("fails without the extension", func(t *testing.T) {
		_, err := GetTenancyOptionsWithFallback(componenttest.NewNopHost(), legacy, "jaeger_query", zap.NewNop())
		require.ErrorContains(t, err, "cannot find extension")
	})
}

func TestStorageExtensionRejectsMultipleInstances(t *testing.T) {
	host := storagetest.NewStorageHost().
		WithExtension(ID, startStorageExtension(t, "foo", "")).
		WithExtension(component.NewIDWithName(componentType, "secondary"), startStorageExtension(t, "foo", ""))

	_, err := GetTraceStoreFactory("foo", host)
	require.ErrorContains(t, err, "multiple 'jaeger_storage' extensions are configured")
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

func TestGetFactoryV2Error(t *testing.T) {
	host := componenttest.NewNopHost()
	_, err := GetTraceStoreFactory("something", host)
	require.ErrorContains(t, err, "cannot find extension")
}

func TestGetFactory(t *testing.T) {
	const name = "foo"
	const metricname = "bar"
	host := storagetest.NewStorageHost().WithExtension(ID, startStorageExtension(t, name, metricname))
	f, err := getStorageFactory(name, host)
	require.NoError(t, err)
	require.NotNil(t, f)

	f2, err := GetTraceStoreFactory(name, host)
	require.NoError(t, err)
	require.NotNil(t, f2)

	f3, err := GetMetricStorageFactory(metricname, host)
	require.NoError(t, err)
	require.NotNil(t, f3)
}

func TestGetSamplingStoreFactory(t *testing.T) {
	tests := []struct {
		name          string
		storageName   string
		expectedError string
		setupFunc     func(t *testing.T) component.Component
	}{
		{
			name:        "Supported",
			storageName: "foo",
			setupFunc: func(t *testing.T) component.Component {
				traceStoreFactory := "foo"
				return startStorageExtension(t, traceStoreFactory, "bar")
			},
		},
		{
			name:          "NotFound",
			storageName:   "nonexistingstorage",
			expectedError: "not declared",
			setupFunc: func(t *testing.T) component.Component {
				traceStoreFactory := "foo"
				return startStorageExtension(t, traceStoreFactory, "bar")
			},
		},
		{
			name:          "NotSupported",
			storageName:   "foo",
			expectedError: "storage 'foo' does not support sampling store",
			setupFunc: func(t *testing.T) component.Component {
				versionResponse, err := json.Marshal(map[string]any{
					"version": map[string]any{
						"number": "7",
					},
				})
				require.NoError(t, err)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Write(versionResponse)
				}))
				t.Cleanup(func() { server.Close() })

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
				require.NoError(t, ext.Start(t.Context(), componenttest.NewNopHost()))
				t.Cleanup(func() {
					require.NoError(t, ext.Shutdown(context.Background()))
				})
				return ext
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ext := test.setupFunc(t)
			host := storagetest.NewStorageHost().WithExtension(ID, ext)

			ssf, err := GetSamplingStoreFactory(test.storageName, host)
			if test.expectedError != "" {
				require.ErrorContains(t, err, test.expectedError)
				require.Nil(t, ssf)
			} else {
				require.NotNil(t, ssf)
			}
		})
	}
}

func TestGetPurger(t *testing.T) {
	tests := []struct {
		name          string
		storageName   string
		expectedError string
		setupFunc     func(t *testing.T) component.Component
	}{
		{
			name:        "Supported",
			storageName: "foo",
			setupFunc: func(t *testing.T) component.Component {
				traceStoreFactory := "foo"
				return startStorageExtension(t, traceStoreFactory, "bar")
			},
		},
		{
			name:          "NotFound",
			storageName:   "nonexistingstorage",
			expectedError: "not declared",
			setupFunc: func(t *testing.T) component.Component {
				traceStoreFactory := "foo"
				return startStorageExtension(t, traceStoreFactory, "bar")
			},
		},
		{
			name:          "NotSupported",
			storageName:   "foo",
			expectedError: "storage 'foo' does not support purging",
			setupFunc: func(t *testing.T) component.Component {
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
				require.NoError(t, ext.Start(t.Context(), componenttest.NewNopHost()))
				t.Cleanup(func() {
					require.NoError(t, ext.Shutdown(context.Background()))
				})
				return ext
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ext := test.setupFunc(t)
			host := storagetest.NewStorageHost().WithExtension(ID, ext)

			purger, err := GetPurger(test.storageName, host)
			if test.expectedError != "" {
				require.ErrorContains(t, err, test.expectedError)
				require.Nil(t, purger)
			} else {
				require.NotNil(t, purger)
			}
		})
	}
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
						Elasticsearch: &escfg.Configuration{
							Servers:  []string{mockServer.URL},
							LogLevel: "info",
						},
					},
				},
			},
		},
		{
			name: "OpenSearch",
			config: storageconfig.Config{
				MetricBackends: map[string]storageconfig.MetricBackend{
					"foo": {
						Opensearch: &escfg.Configuration{
							Servers:  []string{mockServer.URL},
							LogLevel: "info",
						},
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
						Elasticsearch: &escfg.Configuration{},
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
						Opensearch: &escfg.Configuration{},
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
			ext := newStorageExt(&Config{}, noopTelemetrySettings())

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
	ext := newStorageExt(cfg, noopTelemetrySettings())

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
	ext := newStorageExt(cfg, noopTelemetrySettings())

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

	ext := newStorageExt(&Config{}, noopTelemetrySettings())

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
			ext := newStorageExt(&Config{}, noopTelemetrySettings())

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

	factory, err := GetMetricStorageFactory("prometheus", host)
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
	ext := newStorageExt(cfg, noopTelemetrySettings())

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
