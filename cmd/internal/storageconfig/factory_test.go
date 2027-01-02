// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package storageconfig

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/extension/extensionauth"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/grpc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

func getTelemetrySettings() telemetry.Settings {
	return telemetry.NoopSettings()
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

func TestCreateTraceStorageFactory_Memory(t *testing.T) {
	backend := TraceBackend{
		Memory: &memory.Configuration{
			MaxTraces: 10000,
		},
	}

	factory, err := CreateTraceStorageFactory(
		context.Background(),
		"memory-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	require.NoError(t, err)
	require.NotNil(t, factory)
	t.Cleanup(func() {
		if closer, ok := factory.(io.Closer); ok {
			require.NoError(t, closer.Close())
		}
	})
}

func TestCreateTraceStorageFactoryTenancy(t *testing.T) {
	options := tenancy.Options{Enabled: true}
	t.Run("memory rejects an empty tenant list", func(t *testing.T) {
		backend := TraceBackend{Memory: &memory.Configuration{MaxTraces: 10}}
		factory, err := CreateTraceStorageFactory(t.Context(), "memory", backend, getTelemetrySettings(), nil, options)
		require.ErrorContains(t, err, "failed to initialize storage 'memory'")
		require.ErrorContains(t, err, "multi-tenancy is enabled with an empty tenant list")
		require.Nil(t, factory)
	})
	t.Run("other backends keep accepting an empty tenant list", func(t *testing.T) {
		backend := TraceBackend{Badger: &badger.Config{Ephemeral: true, MaintenanceInterval: 5, MetricsUpdateInterval: 10}}
		factory, err := CreateTraceStorageFactory(t.Context(), "badger", backend, getTelemetrySettings(), nil, options)
		require.NoError(t, err)
		require.NotNil(t, factory)
		if closer, ok := factory.(io.Closer); ok {
			t.Cleanup(func() { require.NoError(t, closer.Close()) })
		}
	})
}

func TestCreateTraceStorageFactory_Badger(t *testing.T) {
	backend := TraceBackend{
		Badger: &badger.Config{
			Ephemeral:             true,
			MaintenanceInterval:   5,
			MetricsUpdateInterval: 10,
		},
	}

	factory, err := CreateTraceStorageFactory(
		context.Background(),
		"badger-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	require.NoError(t, err)
	require.NotNil(t, factory)
	t.Cleanup(func() {
		if closer, ok := factory.(io.Closer); ok {
			require.NoError(t, closer.Close())
		}
	})
}

func TestCreateTraceStorageFactory_GRPC(t *testing.T) {
	backend := TraceBackend{
		GRPC: &grpc.Config{
			ClientConfig: configgrpc.ClientConfig{
				Endpoint: "localhost:12345",
			},
		},
	}

	factory, err := CreateTraceStorageFactory(
		context.Background(),
		"grpc-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	require.NoError(t, err)
	require.NotNil(t, factory)
	t.Cleanup(func() {
		if closer, ok := factory.(io.Closer); ok {
			require.NoError(t, closer.Close())
		}
	})
}

// A gRPC backend has no legacy block here, so the client sends the tenant
// only when the factory receives the tenancy options of the caller.
func TestCreateTraceStorageFactory_GRPCSendsTenant(t *testing.T) {
	tenants := make(chan []string, 1)
	server := googlegrpc.NewServer(googlegrpc.UnknownServiceHandler(
		func(_ any, stream googlegrpc.ServerStream) error {
			md, _ := metadata.FromIncomingContext(stream.Context())
			tenants <- md.Get("x-tenant")
			return status.Error(codes.Unimplemented, "test server implements no services")
		},
	))
	listener, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	go func() { server.Serve(listener) }()
	t.Cleanup(server.Stop)

	backend := TraceBackend{
		GRPC: &grpc.Config{
			ClientConfig: configgrpc.ClientConfig{
				Endpoint: listener.Addr().String(),
				TLS:      configtls.ClientConfig{Insecure: true},
			},
		},
	}
	factory, err := CreateTraceStorageFactory(
		t.Context(),
		"grpc-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{Enabled: true},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, factory.(io.Closer).Close())
	})

	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)
	_, err = reader.GetServices(tenancy.WithTenant(t.Context(), "acme"))
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Equal(t, []string{"acme"}, <-tenants)
}

func TestCreateTraceStorageFactory_GRPCLegacyTenancyWarningNamesBackend(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	telset := getTelemetrySettings()
	telset.Logger = zap.New(core)
	backend := TraceBackend{
		GRPC: &grpc.Config{
			ClientConfig: configgrpc.ClientConfig{
				Endpoint: "localhost:12345",
			},
			TenancyLegacy: tenancy.Options{Enabled: true},
		},
	}
	factory, err := CreateTraceStorageFactory(
		t.Context(),
		"grpc-test",
		backend,
		telset,
		nil,
		tenancy.Options{},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, factory.(io.Closer).Close())
	})

	warnings := logs.FilterMessage("multi_tenancy under the gRPC storage backend is deprecated").All()
	require.Len(t, warnings, 1)
	require.Equal(t, "grpc-test", warnings[0].ContextMap()["storage"])
}

func TestCreateTraceStorageFactory_Cassandra(t *testing.T) {
	backend := TraceBackend{
		Cassandra: &cassandra.Options{},
	}

	_, err := CreateTraceStorageFactory(
		context.Background(),
		"cassandra-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	// Cassandra will fail without proper servers config, but we're testing the factory creation path
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to initialize storage 'cassandra-test'")
}

func TestCreateTraceStorageFactory_Elasticsearch(t *testing.T) {
	server := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	backend := TraceBackend{
		Elasticsearch: &escfg.Configuration{
			Servers:  []string{server.URL},
			LogLevel: "error",
		},
	}

	factory, err := CreateTraceStorageFactory(
		context.Background(),
		"es-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	require.NoError(t, err)
	require.NotNil(t, factory)
	t.Cleanup(func() {
		if closer, ok := factory.(io.Closer); ok {
			require.NoError(t, closer.Close())
		}
	})
}

func TestCreateTraceStorageFactory_ElasticsearchWithAuthResolver(t *testing.T) {
	server := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	backend := TraceBackend{
		Elasticsearch: &escfg.Configuration{
			Servers:  []string{server.URL},
			LogLevel: "error",
		},
	}

	authResolver := func(_ escfg.Authentication, _, _ string) (extensionauth.HTTPClient, error) {
		return nil, nil // No auth needed for this test
	}

	factory, err := CreateTraceStorageFactory(
		context.Background(),
		"es-test",
		backend,
		getTelemetrySettings(),
		authResolver,
		tenancy.Options{},
	)

	require.NoError(t, err)
	require.NotNil(t, factory)
	t.Cleanup(func() {
		if closer, ok := factory.(io.Closer); ok {
			require.NoError(t, closer.Close())
		}
	})
}

func TestCreateTraceStorageFactory_ElasticsearchAuthResolverError(t *testing.T) {
	server := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	backend := TraceBackend{
		Elasticsearch: &escfg.Configuration{
			Servers:  []string{server.URL},
			LogLevel: "error",
		},
	}

	authResolver := func(_ escfg.Authentication, _, _ string) (extensionauth.HTTPClient, error) {
		return nil, errors.New("auth error")
	}

	_, err := CreateTraceStorageFactory(
		context.Background(),
		"es-test",
		backend,
		getTelemetrySettings(),
		authResolver,
		tenancy.Options{},
	)

	require.Error(t, err)
	require.Contains(t, err.Error(), "auth error")
}

func TestCreateTraceStorageFactory_Opensearch(t *testing.T) {
	server := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	backend := TraceBackend{
		Opensearch: &escfg.Configuration{
			Servers:  []string{server.URL},
			LogLevel: "error",
		},
	}

	factory, err := CreateTraceStorageFactory(
		context.Background(),
		"os-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	require.NoError(t, err)
	require.NotNil(t, factory)
	t.Cleanup(func() {
		if closer, ok := factory.(io.Closer); ok {
			require.NoError(t, closer.Close())
		}
	})
}

func TestCreateTraceStorageFactory_OpensearchWithAuthResolver(t *testing.T) {
	server := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	backend := TraceBackend{
		Opensearch: &escfg.Configuration{
			Servers:  []string{server.URL},
			LogLevel: "error",
		},
	}

	authResolver := func(_ escfg.Authentication, _, _ string) (extensionauth.HTTPClient, error) {
		return nil, nil // No auth needed for this test
	}

	factory, err := CreateTraceStorageFactory(
		context.Background(),
		"os-test",
		backend,
		getTelemetrySettings(),
		authResolver,
		tenancy.Options{},
	)

	require.NoError(t, err)
	require.NotNil(t, factory)
	t.Cleanup(func() {
		if closer, ok := factory.(io.Closer); ok {
			require.NoError(t, closer.Close())
		}
	})
}

func TestCreateTraceStorageFactory_OpensearchAuthResolverError(t *testing.T) {
	server := setupMockServer(t, getVersionResponse(t), http.StatusOK)
	backend := TraceBackend{
		Opensearch: &escfg.Configuration{
			Servers:  []string{server.URL},
			LogLevel: "error",
		},
	}

	authResolver := func(_ escfg.Authentication, _, _ string) (extensionauth.HTTPClient, error) {
		return nil, errors.New("auth error for opensearch")
	}

	_, err := CreateTraceStorageFactory(
		context.Background(),
		"os-test",
		backend,
		getTelemetrySettings(),
		authResolver,
		tenancy.Options{},
	)

	require.Error(t, err)
	require.Contains(t, err.Error(), "auth error for opensearch")
}

func TestCreateTraceStorageFactory_ClickHouse(t *testing.T) {
	testServer := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(testServer.Close)

	backend := TraceBackend{
		ClickHouse: &clickhouse.Configuration{
			Protocol: "http",
			Addresses: []string{
				testServer.Listener.Addr().String(),
			},
		},
	}

	factory, err := CreateTraceStorageFactory(
		context.Background(),
		"clickhouse-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	require.NoError(t, err)
	require.NotNil(t, factory)
	t.Cleanup(func() {
		if closer, ok := factory.(io.Closer); ok {
			require.NoError(t, closer.Close())
		}
	})
}

func TestCreateTraceStorageFactory_ClickHouseError(t *testing.T) {
	backend := TraceBackend{
		ClickHouse: &clickhouse.Configuration{},
	}

	_, err := CreateTraceStorageFactory(
		context.Background(),
		"clickhouse-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	// ClickHouse will fail without proper config, but we're testing the factory creation path
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to initialize storage 'clickhouse-test'")
}

func TestCreateTraceStorageFactory_EmptyBackend(t *testing.T) {
	backend := TraceBackend{}

	_, err := CreateTraceStorageFactory(
		context.Background(),
		"empty-test",
		backend,
		getTelemetrySettings(),
		nil,
		tenancy.Options{},
	)

	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to initialize storage 'empty-test'")
	require.Contains(t, err.Error(), "empty configuration")
}
