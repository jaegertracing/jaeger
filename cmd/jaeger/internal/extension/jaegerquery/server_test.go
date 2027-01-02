// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"testing"
	"time"

	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/storagetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/configauth"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	app "github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/grpctest"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	metricstoremocks "github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

type fakeFactory struct {
	name string
	// searchWithoutServiceName is what the reader this factory builds declares, and
	// capabilitiesErr makes that reader unable to answer, so a test can drive both inputs
	// server.Start takes from storage.
	searchWithoutServiceName bool
	capabilitiesErr          error
}

func (ff fakeFactory) CreateDependencyReader() (depstore.Reader, error) {
	if ff.name == "need-dependency-reader-error" {
		return nil, errors.New("test-error")
	}
	return &depstoremocks.Reader{}, nil
}

func (ff fakeFactory) CreateTraceReader() (tracestore.Reader, error) {
	if ff.name == "need-span-reader-error" {
		return nil, errors.New("test-error")
	}
	reader := &tracestoremocks.Reader{}
	reader.On("SearchCapabilities", mock.Anything).
		Return(
			tracestore.SearchCapabilities{WithoutServiceName: ff.searchWithoutServiceName},
			ff.capabilitiesErr,
		).
		Maybe()
	reader.On("FindTraceIDs", mock.Anything, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {})).
		Maybe()
	return reader, nil
}

func (ff fakeFactory) CreateTraceWriter() (tracestore.Writer, error) {
	if ff.name == "need-span-writer-error" {
		return nil, errors.New("test-error")
	}
	return &tracestoremocks.Writer{}, nil
}

// fakeTraceOnlyFactory implements tracestore.Factory but not depstore.Factory.
type fakeTraceOnlyFactory struct{}

func (fakeTraceOnlyFactory) CreateTraceReader() (tracestore.Reader, error) {
	return &tracestoremocks.Reader{}, nil
}

func (fakeTraceOnlyFactory) CreateTraceWriter() (tracestore.Writer, error) {
	return &tracestoremocks.Writer{}, nil
}

type fakeMetricsFactory struct {
	name string
}

// Initialize implements storage.MetricsFactory.
func (fmf fakeMetricsFactory) Initialize(telemetry.Settings) error {
	if fmf.name == "need-initialize-error" {
		return errors.New("test-error")
	}
	return nil
}

func (fmf fakeMetricsFactory) CreateMetricsReader() (metricstore.Reader, error) {
	if fmf.name == "need-metrics-reader-error" {
		return nil, errors.New("test-error")
	}
	return &metricstoremocks.Reader{}, nil
}

type fakeStorageExt struct{}

func (fakeStorageExt) TenancyOptions() tenancy.Options { return tenancy.Options{} }

// tenancyStorageExt is a storage extension with a multi_tenancy block. A
// non-empty traceStorage is the only trace storage that the extension declares.
type tenancyStorageExt struct {
	fakeStorageExt
	options      tenancy.Options
	traceStorage string
}

func (s tenancyStorageExt) TenancyOptions() tenancy.Options { return s.options }

func (s tenancyStorageExt) TraceStorageFactory(name string) (tracestore.Factory, error) {
	if s.traceStorage != "" && name != s.traceStorage {
		return nil, errors.New("storage not declared")
	}
	return s.fakeStorageExt.TraceStorageFactory(name)
}

func TestServerTenancyOptions(t *testing.T) {
	legacy := tenancy.Options{
		Enabled: true,
		Header:  "x-legacy",
		Tenants: []string{"globex"},
	}
	tests := []struct {
		name            string
		storage         tenancy.Options
		expectedHeader  string
		expectedTenant  string
		expectedWarning string
		rejectedTenant  string
	}{
		{
			name: "block of the storage extension is enabled",
			storage: tenancy.Options{
				Enabled: true,
				Header:  "x-storage",
				Tenants: []string{"acme"},
			},
			expectedHeader:  "x-storage",
			expectedTenant:  "acme",
			rejectedTenant:  "globex",
			expectedWarning: "multi_tenancy under jaeger_query is deprecated and is ignored",
		},
		{
			name:            "block of the storage extension is not enabled",
			storage:         tenancy.Options{},
			expectedHeader:  "x-legacy",
			expectedTenant:  "globex",
			rejectedTenant:  "acme",
			expectedWarning: "multi_tenancy under jaeger_query is deprecated",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
			cfg := createDefaultConfig().(*Config)
			cfg.TenancyLegacy = legacy
			cfg.Storage.TracesPrimary = "jaeger_storage"
			cfg.HTTP.NetAddr.Endpoint = "localhost:0"
			cfg.GRPC.NetAddr.Endpoint = "localhost:0"
			host := storagetest.NewStorageHost().
				WithExtension(jaegerstorage.ID, tenancyStorageExt{options: test.storage})
			core, logs := observer.New(zapcore.WarnLevel)
			s := newServer(cfg, component.TelemetrySettings{
				Logger:         zap.New(core),
				MeterProvider:  noopmetric.NewMeterProvider(),
				TracerProvider: nooptrace.NewTracerProvider(),
			})
			require.NoError(t, s.Start(t.Context(), host))
			require.Equal(t, 1, logs.FilterMessage(test.expectedWarning).Len())
			t.Cleanup(func() {
				require.NoError(t, s.Shutdown(context.Background()))
			})

			tm := s.TenancyManager()
			assert.Equal(t, test.expectedHeader, tm.Header)
			assert.True(t, tm.Valid(test.expectedTenant))
			assert.False(t, tm.Valid(test.rejectedTenant))
		})
	}
}

func TestServerStartFailsWithoutStorageExtension(t *testing.T) {
	s := newServer(createDefaultConfig().(*Config), component.TelemetrySettings{
		Logger:         zap.NewNop(),
		MeterProvider:  noopmetric.NewMeterProvider(),
		TracerProvider: nooptrace.NewTracerProvider(),
	})
	err := s.Start(t.Context(), componenttest.NewNopHost())
	require.ErrorContains(t, err, "cannot find extension 'jaeger_storage'")
}

// The server takes its storage and its tenancy options from the extension
// that storage_extension names, in a host that has two jaeger_storage extensions.
func TestServerUsesNamedStorageExtension(t *testing.T) {
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	idA := component.MustNewIDWithName("jaeger_storage", "a")
	idB := component.MustNewIDWithName("jaeger_storage", "b")
	host := storagetest.NewStorageHost().
		WithExtension(idA, tenancyStorageExt{
			options:      tenancy.Options{Enabled: true, Tenants: []string{"tenant-a"}},
			traceStorage: "storage-a",
		}).
		WithExtension(idB, tenancyStorageExt{
			options:      tenancy.Options{Enabled: true, Tenants: []string{"tenant-b"}},
			traceStorage: "storage-b",
		})
	newTestServer := func(storageID component.ID) *server {
		cfg := createDefaultConfig().(*Config)
		cfg.Storage.TracesPrimary = "storage-b"
		cfg.StorageExtensionID = storageID
		cfg.HTTP.NetAddr.Endpoint = "localhost:0"
		cfg.GRPC.NetAddr.Endpoint = "localhost:0"
		return newServer(cfg, component.TelemetrySettings{
			Logger:         zap.NewNop(),
			MeterProvider:  noopmetric.NewMeterProvider(),
			TracerProvider: nooptrace.NewTracerProvider(),
		})
	}

	s := newTestServer(idB)
	require.NoError(t, s.Start(t.Context(), host))
	t.Cleanup(func() {
		require.NoError(t, s.Shutdown(context.Background()))
	})
	assert.True(t, s.TenancyManager().Valid("tenant-b"))
	assert.False(t, s.TenancyManager().Valid("tenant-a"))

	err := newTestServer(idA).Start(t.Context(), host)
	require.EqualError(t, err, "cannot find factory for trace storage storage-b: storage not declared")

	err = newTestServer(component.ID{}).Start(t.Context(), host)
	require.ErrorContains(t, err, "set storage_extension on each component that uses storage")
}

var _ jaegerstorage.Extension = (*fakeStorageExt)(nil)

func (fakeStorageExt) TraceStorageFactory(name string) (tracestore.Factory, error) {
	switch name {
	case "need-factory-error":
		return nil, errors.New("test-error")
	case "serviceless-search-store":
		return fakeFactory{name: name, searchWithoutServiceName: true}, nil
	case "unknowable-capabilities-store":
		return fakeFactory{name: name, capabilitiesErr: errors.New("cannot ask the backend")}, nil
	}
	if name == "need-no-dep-factory" {
		return fakeTraceOnlyFactory{}, nil
	}

	return fakeFactory{name: name}, nil
}

func (fakeStorageExt) MetricStorageFactory(name string) (storage.MetricStoreFactory, error) {
	if name == "need-factory-error" {
		return nil, errors.New("test-error")
	}
	return fakeMetricsFactory{name: name}, nil
}

func (fakeStorageExt) Start(context.Context, component.Host) error {
	return nil
}

func (fakeStorageExt) Shutdown(context.Context) error {
	return nil
}

// stubQueryInterceptor is an extension that also implements
// queryinterceptor.Interceptor, used to exercise the server's interceptor wiring.
type stubQueryInterceptor struct {
	queryinterceptor.UnsupportedSpanSearch
}

func (stubQueryInterceptor) Start(context.Context, component.Host) error { return nil }
func (stubQueryInterceptor) Shutdown(context.Context) error              { return nil }
func (stubQueryInterceptor) OnTraceQuery(ctx context.Context, q queryinterceptor.TraceQuery) (context.Context, queryinterceptor.TraceQuery, error) {
	return ctx, q, nil
}

func (stubQueryInterceptor) OnTraceResult(ctx context.Context, t []ptrace.Traces) (context.Context, []ptrace.Traces, error) {
	return ctx, t, nil
}

var (
	_                 queryinterceptor.Interceptor = stubQueryInterceptor{}
	testInterceptorID                              = component.MustNewID("query_interceptor_example")
)

func TestServerDependencies(t *testing.T) {
	telemetrySettings := component.TelemetrySettings{
		Logger: zaptest.NewLogger(t, zaptest.WrapOptions(zap.AddCaller())),
	}

	t.Run("storage only by default", func(t *testing.T) {
		server := newServer(createDefaultConfig().(*Config), telemetrySettings)
		assert.Equal(t, []component.ID{jaegerstorage.ID}, server.Dependencies())
	})

	t.Run("names the configured storage extension", func(t *testing.T) {
		storageID := component.MustNewIDWithName("jaeger_storage", "a")
		cfg := createDefaultConfig().(*Config)
		cfg.StorageExtensionID = storageID
		server := newServer(cfg, telemetrySettings)
		assert.Equal(t, []component.ID{storageID}, server.Dependencies())
	})

	t.Run("includes configured query interceptors", func(t *testing.T) {
		cfg := createDefaultConfig().(*Config)
		cfg.QueryInterceptors = []component.ID{testInterceptorID}
		server := newServer(cfg, telemetrySettings)
		assert.Equal(t, []component.ID{jaegerstorage.ID, testInterceptorID}, server.Dependencies())
	})

	t.Run("includes the AI authenticator", func(t *testing.T) {
		authID := component.MustNewID("ai_authenticator")
		cfg := createDefaultConfig().(*Config)
		ai := jaegerai.Config{}
		ai.Auth = configoptional.Some(confighttp.AuthConfig{Config: configauth.Config{AuthenticatorID: authID}})
		cfg.AI = configoptional.Some(ai)
		server := newServer(cfg, telemetrySettings)
		assert.Equal(t, []component.ID{jaegerstorage.ID, authID}, server.Dependencies())
	})

	t.Run("lists no authenticator when ai has no auth block", func(t *testing.T) {
		cfg := createDefaultConfig().(*Config)
		cfg.AI = configoptional.Some(jaegerai.Config{})
		server := newServer(cfg, telemetrySettings)
		assert.Equal(t, []component.ID{jaegerstorage.ID}, server.Dependencies())
	})
}

func TestServerStart(t *testing.T) {
	host := storagetest.NewStorageHost().
		WithExtension(jaegerstorage.ID, fakeStorageExt{}).
		WithExtension(testInterceptorID, stubQueryInterceptor{})
	tests := []struct {
		name        string
		config      *Config
		expectedErr string
	}{
		{
			name: "Real server with non-empty config",
			config: &Config{
				Storage: Storage{
					TracesArchive: "jaeger_storage",
					TracesPrimary: "jaeger_storage",
					Metrics:       "jaeger_metrics_storage",
				},
			},
		},
		{
			name: "with query interceptor",
			config: &Config{
				Storage:           Storage{TracesPrimary: "jaeger_storage"},
				QueryInterceptors: []component.ID{testInterceptorID},
			},
		},
		{
			name: "query interceptor not found",
			config: &Config{
				Storage:           Storage{TracesPrimary: "jaeger_storage"},
				QueryInterceptors: []component.ID{component.MustNewID("missing_interceptor")},
			},
			expectedErr: "cannot resolve query interceptors",
		},
		{
			name: "factory error",
			config: &Config{
				Storage: Storage{
					TracesPrimary: "need-factory-error",
				},
			},
			expectedErr: "cannot find factory for trace storage",
		},
		{
			name: "span reader error",
			config: &Config{
				Storage: Storage{
					TracesPrimary: "need-span-reader-error",
				},
			},
			expectedErr: "cannot create trace reader",
		},
		{
			name: "depstore not implemented",
			config: &Config{
				Storage: Storage{
					TracesPrimary: "need-no-dep-factory",
				},
			},
			expectedErr: "cannot find factory for dependency storage",
		},
		{
			name: "dependency error",
			config: &Config{
				Storage: Storage{
					TracesPrimary: "need-dependency-reader-error",
				},
			},
			expectedErr: "cannot create dependencies reader",
		},
		{
			name: "storage archive error",
			config: &Config{
				Storage: Storage{
					TracesArchive: "need-factory-error",
					TracesPrimary: "jaeger_storage",
				},
			},
			expectedErr: "cannot find traces archive storage factory",
		},
		{
			name: "metrics storage error",
			config: &Config{
				Storage: Storage{
					Metrics:       "need-factory-error",
					TracesPrimary: "jaeger_storage",
				},
			},
			expectedErr: "cannot find metrics storage factory",
		},
		{
			name: " metrics reader error",
			config: &Config{
				Storage: Storage{
					Metrics:       "need-metrics-reader-error",
					TracesPrimary: "jaeger_storage",
				},
			},
			expectedErr: "cannot create metrics reader",
		},
		{
			name: "start with Tracing",
			config: &Config{
				QueryOptions: app.QueryOptions{
					RequestTimeout: app.DefaultRequestTimeout,
					EnableTracing:  true,
				},
			},
		},
		{
			// Exercises the AI health checker Start/Stop branches in
			// server.Start and server.Shutdown. The agent URL points at a
			// closed port so the periodic check just fails — what we care
			// about here is that the lifecycle wires up and tears down
			// without leaking goroutines.
			name: "start with AI health checker",
			config: &Config{
				Storage: Storage{TracesPrimary: "jaeger_storage"},
				QueryOptions: app.QueryOptions{
					RequestTimeout: app.DefaultRequestTimeout,
					AI: configoptional.Some(jaegerai.Config{
						AgentURL:            "ws://127.0.0.1:1",
						MaxRequestBodySize:  jaegerai.DefaultMaxRequestBodySize,
						HealthCheckInterval: time.Hour, // long enough that no check actually fires in this test
						HealthCheckTimeout:  jaegerai.DefaultHealthCheckTimeout,
					}),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Despite using Noop Tracer below, query service also creates jtracer.
			// We want to prevent that tracer from sampling anything in this test.
			t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
			telemetrySettings := component.TelemetrySettings{
				Logger:         zaptest.NewLogger(t, zaptest.WrapOptions(zap.AddCaller())),
				MeterProvider:  noopmetric.NewMeterProvider(),
				TracerProvider: nooptrace.NewTracerProvider(),
			}
			tt.config.HTTP.NetAddr.Endpoint = "localhost:0"
			tt.config.HTTP.NetAddr.Transport = confignet.TransportTypeTCP
			tt.config.GRPC.NetAddr.Endpoint = "localhost:0"
			tt.config.GRPC.NetAddr.Transport = confignet.TransportTypeTCP
			server := newServer(tt.config, telemetrySettings)
			err := server.Start(t.Context(), host)
			if tt.expectedErr == "" {
				require.NoError(t, err)
				defer server.Shutdown(t.Context())
				// We need to wait for servers to become available.
				// Otherwise, we could call shutdown before the servers are even started,
				// which could cause flaky code coverage by going through error cases.
				require.Eventually(t,
					func() bool {
						resp, err := http.Get(fmt.Sprintf("http://%s/", server.server.HTTPAddr()))
						if err != nil {
							return false
						}
						defer resp.Body.Close()
						return resp.StatusCode == http.StatusOK
					},
					10*time.Second,
					100*time.Millisecond,
					"server not started")
				grpctest.ReflectionServiceValidator{
					HostPort: server.server.GRPCAddr(),
					ExpectedServices: []string{
						"jaeger.api_v3.QueryService",
						"grpc.health.v1.Health",
					},
				}.Execute(t)
			} else {
				require.ErrorContains(t, err, tt.expectedErr)
				if tt.name == "depstore not implemented" {
					assert.NotContains(t, err.Error(), "%!w")
					assert.NotContains(t, err.Error(), "<nil>")
				}
			}
		})
	}
}

func TestServerAddArchiveStorage(t *testing.T) {
	tests := []struct {
		name           string
		qSvcOpts       *querysvc.QueryServiceOptions
		config         *Config
		expectedOutput string
		expectedErr    string
	}{
		{
			name:           "Archive storage unset",
			config:         &Config{},
			qSvcOpts:       &querysvc.QueryServiceOptions{},
			expectedOutput: `{"level":"info","msg":"Archive storage not configured"}` + "\n",
			expectedErr:    "",
		},
		{
			name: "Archive storage that the extension cannot build",
			config: &Config{
				Storage: Storage{
					TracesArchive: "need-factory-error",
				},
			},
			qSvcOpts:       &querysvc.QueryServiceOptions{},
			expectedOutput: "",
			expectedErr:    "cannot find traces archive storage factory: test-error",
		},
		{
			name: "Error in trace reader",
			config: &Config{
				Storage: Storage{
					TracesArchive: "need-span-reader-error",
				},
			},
			qSvcOpts:       &querysvc.QueryServiceOptions{},
			expectedOutput: "Cannot init traces archive storage reader",
			expectedErr:    "",
		},
		{
			name: "Error in trace writer",
			config: &Config{
				Storage: Storage{
					TracesArchive: "need-span-writer-error",
				},
			},
			qSvcOpts:       &querysvc.QueryServiceOptions{},
			expectedOutput: "Cannot init traces archive storage writer",
			expectedErr:    "",
		},
		{
			name: "Archive storage supported",
			config: &Config{
				Storage: Storage{
					TracesArchive: "some-archive-storage",
				},
			},
			qSvcOpts:       &querysvc.QueryServiceOptions{},
			expectedOutput: "",
			expectedErr:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger, buf := testutils.NewLogger()
			telemetrySettings := component.TelemetrySettings{
				Logger:         logger,
				MeterProvider:  noopmetric.NewMeterProvider(),
				TracerProvider: nooptrace.NewTracerProvider(),
			}
			server := newServer(tt.config, telemetrySettings)
			err := server.addArchiveStorage(tt.qSvcOpts, fakeStorageExt{})
			if tt.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.expectedErr)
			}

			assert.Contains(t, buf.String(), tt.expectedOutput)
		})
	}
}

func TestServerAddMetricsStorage(t *testing.T) {
	tests := []struct {
		name           string
		config         *Config
		expectedOutput string
		expectedErr    string
	}{
		{
			name:           "Metrics storage unset",
			config:         &Config{},
			expectedOutput: `{"level":"info","msg":"Metric storage not configured"}` + "\n",
			expectedErr:    "",
		},
		{
			name: "Metrics storage that the extension cannot build",
			config: &Config{
				Storage: Storage{
					Metrics: "need-factory-error",
				},
			},
			expectedOutput: "",
			expectedErr:    "cannot find metrics storage factory: test-error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger, buf := testutils.NewLogger()
			telemetrySettings := component.TelemetrySettings{
				Logger:         logger,
				MeterProvider:  noopmetric.NewMeterProvider(),
				TracerProvider: nooptrace.NewTracerProvider(),
			}
			server := newServer(tt.config, telemetrySettings)
			_, err := server.createMetricReader(fakeStorageExt{})
			if tt.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.expectedErr)
			}

			assert.Contains(t, buf.String(), tt.expectedOutput)
		})
	}
}

func TestQueryService(t *testing.T) {
	host := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, fakeStorageExt{})
	config := &Config{
		QueryOptions: app.QueryOptions{
			RequestTimeout: app.DefaultRequestTimeout,
			HTTP: confighttp.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  "localhost:0",
					Transport: confignet.TransportTypeTCP,
				},
			},
			GRPC: configgrpc.ServerConfig{
				NetAddr: confignet.AddrConfig{
					Endpoint:  "localhost:0",
					Transport: confignet.TransportTypeTCP,
				},
			},
		},
		Storage: Storage{
			TracesPrimary: "jaeger_storage",
		},
	}

	telemetrySettings := component.TelemetrySettings{
		Logger:         zaptest.NewLogger(t),
		MeterProvider:  noopmetric.NewMeterProvider(),
		TracerProvider: nooptrace.NewTracerProvider(),
	}

	server := newServer(config, telemetrySettings)
	err := server.Start(t.Context(), host)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, server.Shutdown(t.Context()))
	}()

	qs := server.QueryService()
	require.NotNil(t, qs, "QueryService should not be nil")

	tm := server.TenancyManager()
	require.NotNil(t, tm, "TenancyManager should not be nil")
}

func TestBuildAIHealthChecker(t *testing.T) {
	tests := []struct {
		name    string
		ai      configoptional.Optional[jaegerai.Config]
		wantNil bool
	}{
		{
			name:    "no AI block (HasValue=false) returns nil",
			ai:      configoptional.None[jaegerai.Config](),
			wantNil: true,
		},
		{
			name: "MCP-only mode (no agent_url) disables the checker",
			ai: configoptional.Some(jaegerai.Config{
				MCP:                 configoptional.Some(jaegerai.MCPConfig{}),
				MaxRequestBodySize:  jaegerai.DefaultMaxRequestBodySize,
				HealthCheckInterval: 5 * time.Second,
				HealthCheckTimeout:  2 * time.Second,
			}),
			wantNil: true,
		},
		{
			name: "HealthCheckInterval=0 disables the checker",
			ai: configoptional.Some(jaegerai.Config{
				AgentURL:            "ws://localhost:16688",
				MaxRequestBodySize:  jaegerai.DefaultMaxRequestBodySize,
				HealthCheckInterval: 0,
				HealthCheckTimeout:  jaegerai.DefaultHealthCheckTimeout,
			}),
			wantNil: true,
		},
		{
			name: "valid config returns a configured Checker",
			ai: configoptional.Some(jaegerai.Config{
				AgentURL:            "ws://localhost:16688",
				MaxRequestBodySize:  jaegerai.DefaultMaxRequestBodySize,
				HealthCheckInterval: 5 * time.Second,
				HealthCheckTimeout:  2 * time.Second,
			}),
			wantNil: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := &app.QueryOptions{AI: tt.ai}
			got := buildAIHealthChecker(opts, zaptest.NewLogger(t))
			if tt.wantNil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, 5*time.Second, got.Interval)
			require.Equal(t, 2*time.Second, got.Timeout)
			require.NotNil(t, got.Check)
			require.NotNil(t, got.Logger)
		})
	}
}

// TestServerReportsSearchCapabilityToUI covers the other half of the wiring: what the SPA is
// told. A backend that declares the capability has it injected; one that cannot be asked is
// reported as the least capable, and says why in the log, which is the only place an operator
// can find out that the missing "All Services" option is a reachability problem rather than a
// backend limitation.
func TestServerReportsSearchCapabilityToUI(t *testing.T) {
	tests := []struct {
		name        string
		store       string
		expected    string
		expectedLog string
	}{
		{
			name:     "declared capability reaches the UI",
			store:    "serviceless-search-store",
			expected: `"searchWithoutServiceName":true`,
		},
		{
			name:     "declared absence reaches the UI",
			store:    "some_store",
			expected: `"searchWithoutServiceName":false`,
		},
		{
			name:        "a backend that cannot be asked is reported as the least capable",
			store:       "unknowable-capabilities-store",
			expected:    `"searchWithoutServiceName":false`,
			expectedLog: "Storage did not report its search capabilities",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			logger, logBuf := testutils.NewLogger()
			host := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, fakeStorageExt{})
			srv := newServer(&Config{
				QueryOptions: app.QueryOptions{
					RequestTimeout: app.DefaultRequestTimeout,
					HTTP: confighttp.ServerConfig{
						NetAddr: confignet.AddrConfig{Endpoint: "localhost:0", Transport: confignet.TransportTypeTCP},
					},
					GRPC: configgrpc.ServerConfig{
						NetAddr: confignet.AddrConfig{Endpoint: "localhost:0", Transport: confignet.TransportTypeTCP},
					},
				},
				Storage: Storage{TracesPrimary: test.store},
			}, component.TelemetrySettings{
				Logger:         logger,
				MeterProvider:  noopmetric.NewMeterProvider(),
				TracerProvider: nooptrace.NewTracerProvider(),
			})
			require.NoError(t, srv.Start(t.Context(), host))
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(t.Context())) })

			var body string
			require.Eventually(t, func() bool {
				resp, err := http.Get(fmt.Sprintf("http://%s/", srv.server.HTTPAddr()))
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != http.StatusOK {
					return false
				}
				body = string(b)
				return true
			}, 10*time.Second, 100*time.Millisecond, "server not started")

			assert.Contains(t, body, test.expected)
			if test.expectedLog != "" {
				assert.Contains(t, logBuf.String(), test.expectedLog)
				assert.Contains(t, logBuf.String(), "cannot ask the backend", "the reader's reason must survive")
			} else {
				assert.NotContains(t, logBuf.String(), "Storage did not report")
			}
		})
	}
}

// TestServerStartWiresSearchCapability follows the capability from storage through Start
// into the query service, where it decides whether a search may omit the service name.
// The three cases are the three answers a reader can give.
func TestServerStartWiresSearchCapability(t *testing.T) {
	testutils.SetFeatureGate(t, querysvc.DisableFindTracesGate, false)
	tests := []struct {
		name        string
		store       string
		expectError error
	}{
		{name: "capable backend forwards the query", store: "serviceless-search-store"},
		{
			name:        "backend requiring a service name rejects it",
			store:       "some_store",
			expectError: querysvc.ErrServiceNameRequired,
		},
		{
			name:        "backend that cannot answer is treated as requiring one",
			store:       "unknowable-capabilities-store",
			expectError: querysvc.ErrServiceNameRequired,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			host := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, fakeStorageExt{})
			srv := newServer(&Config{
				QueryOptions: app.QueryOptions{
					RequestTimeout: app.DefaultRequestTimeout,
					HTTP: confighttp.ServerConfig{
						NetAddr: confignet.AddrConfig{Endpoint: "localhost:0", Transport: confignet.TransportTypeTCP},
					},
					GRPC: configgrpc.ServerConfig{
						NetAddr: confignet.AddrConfig{Endpoint: "localhost:0", Transport: confignet.TransportTypeTCP},
					},
				},
				Storage: Storage{TracesPrimary: test.store},
			}, component.TelemetrySettings{
				Logger:         zaptest.NewLogger(t),
				MeterProvider:  noopmetric.NewMeterProvider(),
				TracerProvider: nooptrace.NewTracerProvider(),
			})
			require.NoError(t, srv.Start(t.Context(), host))
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(t.Context())) })

			_, err := jiter.FlattenWithErrors(querysvc.FindTraces(t.Context(), srv.QueryService(), querysvc.TraceQueryParams{
				Attributes:   pcommon.NewMap(),
				StartTimeMin: time.Now().Add(-time.Hour),
				StartTimeMax: time.Now(),
			}))
			if test.expectError != nil {
				require.ErrorIs(t, err, test.expectError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// memoryStorageExt is a storage extension whose trace storage is the memory storage.
type memoryStorageExt struct {
	fakeStorageExt
	factory *memory.Factory
}

func (s memoryStorageExt) TraceStorageFactory(string) (tracestore.Factory, error) {
	return s.factory, nil
}

func TestServerStartWiresPageLimits(t *testing.T) {
	testutils.SetFeatureGate(t, querysvc.PaginationGate, true)
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	factory, err := memory.NewFactory(memory.Configuration{MaxTraces: 10}, telemetry.NoopSettings(), tenancy.Options{})
	require.NoError(t, err)
	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	now := time.Now()
	traces := ptrace.NewTraces()
	spans := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for i := range 3 {
		span := spans.AppendEmpty()
		span.SetTraceID(pcommon.TraceID{1})
		span.SetSpanID(pcommon.SpanID{byte(i + 1)})
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
	}
	require.NoError(t, writer.WriteTraces(t.Context(), traces))

	cfg := createDefaultConfig().(*Config)
	cfg.MaxSpansPerPage = 2
	cfg.MaxTracesPerPage = 5
	cfg.Storage.TracesPrimary = "memory"
	cfg.HTTP.NetAddr.Endpoint = "localhost:0"
	cfg.GRPC.NetAddr.Endpoint = "localhost:0"
	srv := newServer(cfg, component.TelemetrySettings{
		Logger:         zaptest.NewLogger(t),
		MeterProvider:  noopmetric.NewMeterProvider(),
		TracerProvider: nooptrace.NewTracerProvider(),
	})
	host := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, memoryStorageExt{factory: factory})
	require.NoError(t, srv.Start(t.Context(), host))
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.Background())) })

	chunks, err := jiter.CollectWithErrors(srv.QueryService().FindSpans(t.Context(), querysvc.SpanQueryParams{
		StartTimeMin: now.Add(-time.Hour),
		StartTimeMax: now.Add(time.Hour),
		Pagination:   querysvc.Pagination{PageSize: 3},
	}))
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.Equal(t, 2, chunks[0].Results.SpanCount())
	assert.NotEmpty(t, chunks[0].NextPageToken)

	_, err = jiter.CollectWithErrors(srv.QueryService().FindTraceSummaries(t.Context(), querysvc.TraceQueryParams{
		Attributes:   pcommon.NewMap(),
		StartTimeMin: now.Add(-time.Hour),
		StartTimeMax: now.Add(time.Hour),
		SearchDepth:  6,
	}))
	require.ErrorContains(t, err, "search depth must be in [0, 5]")
}
