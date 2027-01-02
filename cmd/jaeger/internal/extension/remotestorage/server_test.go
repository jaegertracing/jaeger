// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package remotestorage

import (
	"context"
	"errors"
	"testing"

	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/storagetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/confignet"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/internal/grpctest"
	storagev2 "github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

type fakeTraceStorageFactory struct {
	name string
}

func (ff fakeTraceStorageFactory) CreateTraceReader() (tracestore.Reader, error) {
	if ff.name == "need-trace-reader-error" {
		return nil, assert.AnError
	}
	reader := &tracestoremocks.Reader{}
	reader.On("GetServices", mock.Anything).Return([]string{}, nil)
	return reader, nil
}

func (ff fakeTraceStorageFactory) CreateTraceWriter() (tracestore.Writer, error) {
	if ff.name == "need-span-writer-error" {
		return nil, assert.AnError
	}
	return &tracestoremocks.Writer{}, nil
}

type fakeDependenciesStorageFactory struct {
	name string
}

func (ff fakeDependenciesStorageFactory) CreateDependencyReader() (depstore.Reader, error) {
	if ff.name == "need-dependency-reader-error" {
		return nil, assert.AnError
	}
	return &depstoremocks.Reader{}, nil
}

type fakeFactory struct {
	fakeTraceStorageFactory
	fakeDependenciesStorageFactory
}

func newFakeFactory(name string) *fakeFactory {
	return &fakeFactory{
		fakeTraceStorageFactory:        fakeTraceStorageFactory{name: name},
		fakeDependenciesStorageFactory: fakeDependenciesStorageFactory{name: name},
	}
}

type fakeStorageExt struct{}

func (fakeStorageExt) TenancyOptions() tenancy.Options { return tenancy.Options{} }

// tenancyStorageExt is a storage extension with a multi_tenancy block.
type tenancyStorageExt struct {
	fakeStorageExt
	options tenancy.Options
}

func (s tenancyStorageExt) TenancyOptions() tenancy.Options { return s.options }

func TestServerTenancyOptions(t *testing.T) {
	legacy := tenancy.Options{
		Enabled: true,
		Tenants: []string{"globex"},
	}
	tests := []struct {
		name            string
		storage         tenancy.Options
		expectedTenant  string
		expectedWarning string
		rejectedTenant  string
	}{
		{
			name: "block of the storage extension is enabled",
			storage: tenancy.Options{
				Enabled: true,
				Tenants: []string{"acme"},
			},
			expectedTenant:  "acme",
			rejectedTenant:  "globex",
			expectedWarning: "multi_tenancy under remote_storage is deprecated and is ignored",
		},
		{
			name:            "block of the storage extension is not enabled",
			storage:         tenancy.Options{},
			expectedTenant:  "globex",
			rejectedTenant:  "acme",
			expectedWarning: "multi_tenancy under remote_storage is deprecated",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := createDefaultConfig().(*Config)
			cfg.TenancyLegacy = legacy
			cfg.Storage = "storage"
			cfg.NetAddr.Endpoint = "localhost:0"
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

			conn, err := grpc.NewClient(
				s.server.GRPCAddr(),
				grpc.WithTransportCredentials(insecure.NewCredentials()),
			)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, conn.Close())
			})
			getServicesAs := func(tenant string) error {
				ctx := metadata.AppendToOutgoingContext(t.Context(), "x-tenant", tenant)
				_, err := storagev2.NewTraceReaderClient(conn).GetServices(ctx, &storagev2.GetServicesRequest{})
				return err
			}
			require.NoError(t, getServicesAs(test.expectedTenant))
			require.Equal(t, codes.PermissionDenied, status.Code(getServicesAs(test.rejectedTenant)))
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

func TestServerStartFailsWithUnknownStorageExtension(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	cfg.Storage = "storage"
	cfg.StorageExtensionID = component.MustNewIDWithName("jaeger_storage", "b")
	s := newServer(cfg, component.TelemetrySettings{
		Logger:         zap.NewNop(),
		MeterProvider:  noopmetric.NewMeterProvider(),
		TracerProvider: nooptrace.NewTracerProvider(),
	})
	host := storagetest.NewStorageHost().
		WithExtension(component.MustNewIDWithName("jaeger_storage", "a"), fakeStorageExt{})
	err := s.Start(t.Context(), host)
	require.ErrorContains(t, err, "cannot find extension 'jaeger_storage/b' named by storage_extension")
}

var _ jaegerstorage.Extension = (*fakeStorageExt)(nil)

func (fakeStorageExt) TraceStorageFactory(name string) (tracestore.Factory, error) {
	switch name {
	case "need-factory-error":
		return nil, assert.AnError
	case "without-dependency-storage":
		return fakeTraceStorageFactory{name: name}, nil
	default:
		return newFakeFactory(name), nil
	}
}

func (fakeStorageExt) MetricStorageFactory(string) (storage.MetricStoreFactory, error) {
	return nil, assert.AnError
}

func (fakeStorageExt) Start(context.Context, component.Host) error {
	return nil
}

func (fakeStorageExt) Shutdown(context.Context) error {
	return nil
}

func TestServer_Dependencies(t *testing.T) {
	telemetrySettings := component.TelemetrySettings{
		Logger: zaptest.NewLogger(t, zaptest.WrapOptions(zap.AddCaller())),
	}

	t.Run("unnamed storage extension by default", func(t *testing.T) {
		server := newServer(createDefaultConfig().(*Config), telemetrySettings)
		require.Equal(t, []component.ID{jaegerstorage.ID}, server.Dependencies())
	})

	t.Run("names the configured storage extension", func(t *testing.T) {
		storageID := component.MustNewIDWithName("jaeger_storage", "a")
		cfg := createDefaultConfig().(*Config)
		cfg.StorageExtensionID = storageID
		server := newServer(cfg, telemetrySettings)
		require.Equal(t, []component.ID{storageID}, server.Dependencies())
	})
}

func TestServer_Start(t *testing.T) {
	host := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, fakeStorageExt{})
	tests := []struct {
		name        string
		config      *Config
		expectedErr string
	}{
		{
			name: "Real server with non-empty config",
			config: &Config{
				Storage: "jaeger_storage",
			},
		},
		{
			name: "no trace storage factory",
			config: &Config{
				Storage: "need-factory-error",
			},
			expectedErr: "cannot find factory for trace storage",
		},
		{
			name: "no dependency storage factory",
			config: &Config{
				Storage: "without-dependency-storage",
			},
			expectedErr: "cannot find factory for dependency storage",
		},
		{
			name: "error creating server",
			config: &Config{
				Storage: "need-trace-reader-error",
			},
			expectedErr: "could not create remote storage server",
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
			tt.config.NetAddr.Endpoint = "localhost:0"
			tt.config.NetAddr.Transport = confignet.TransportTypeTCP
			server := newServer(tt.config, telemetrySettings)
			err := server.Start(context.Background(), host)
			if tt.expectedErr == "" {
				require.NoError(t, err)
				defer server.Shutdown(context.Background())
				grpctest.ReflectionServiceValidator{
					HostPort: server.server.GRPCAddr(),
					ExpectedServices: []string{
						"jaeger.storage.v2.TraceReader",
						"jaeger.storage.v2.DependencyReader",
						"grpc.health.v1.Health",
					},
				}.Execute(t)
			} else {
				require.ErrorContains(t, err, tt.expectedErr)
			}
		})
	}
}

// TestServer_Start_DepStorageNotImplemented is a regression test for the nil
// error wrap bug: when the trace factory does not implement depstore.Factory
// the returned error must not contain "%!w" or "<nil>" artefacts, must carry
// the expected message, and must have no wrapped cause.
func TestServer_Start_DepStorageNotImplemented(t *testing.T) {
	t.Run("nil error wrap regression", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
		host := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, fakeStorageExt{})
		telemetrySettings := component.TelemetrySettings{
			Logger:         zaptest.NewLogger(t, zaptest.WrapOptions(zap.AddCaller())),
			MeterProvider:  noopmetric.NewMeterProvider(),
			TracerProvider: nooptrace.NewTracerProvider(),
		}
		config := createDefaultConfig().(*Config)
		config.Storage = "without-dependency-storage"
		config.NetAddr.Endpoint = "localhost:0"
		config.NetAddr.Transport = confignet.TransportTypeTCP
		s := newServer(config, telemetrySettings)
		err := s.Start(context.Background(), host)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot find factory for dependency storage")
		assert.NotContains(t, err.Error(), "%!w")
		assert.NotContains(t, err.Error(), "<nil>")
		assert.NoError(t, errors.Unwrap(err))
	})
}

func TestTraceStorageFactory_DefaultCase(t *testing.T) {
	fakeExt := fakeStorageExt{}

	factory, err := fakeExt.TraceStorageFactory("unknown-factory-name")

	require.NoError(t, err)
	require.NotNil(t, factory)

	_, ok := factory.(*fakeFactory)
	require.True(t, ok)

	factory2, err2 := fakeExt.TraceStorageFactory("another-unknown-name")
	require.NoError(t, err2)
	require.NotNil(t, factory2)
	require.NotEqual(t, factory, factory2)
}
