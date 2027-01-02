// Copyright (c) 2027 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// A gRPC health checker (a Kubernetes grpc probe, an AWS ALB or GCP load balancer
// health check) cannot attach a tenant header to its request. With multi-tenancy
// enabled, the health and reflection services of remote-storage must still answer it,
// while reading and writing traces keep requiring a tenant.
func TestServerGRPCHealthCheckWithTenancy(t *testing.T) {
	tenancyOptions := tenancy.Options{Enabled: true, Tenants: []string{"acme"}}
	factory, err := memory.NewFactory(memory.Configuration{MaxTraces: 10}, telemetry.NoopSettings(), tenancyOptions)
	require.NoError(t, err)
	tm := tenancy.NewManager(&tenancyOptions)
	server, err := NewServer(
		t.Context(),
		configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0"}},
		factory,
		factory,
		tm,
		telemetry.NoopSettings(),
	)
	require.NoError(t, err)
	require.NoError(t, server.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	client := newGRPCClient(t, server.GRPCAddr(), nil, tm)
	t.Cleanup(func() { require.NoError(t, client.conn.Close()) })

	// The storage API is still guarded: reads and writes without a tenant are refused.
	_, err = client.GetServices(t.Context(), &storage.GetServicesRequest{})
	require.Equal(t, codes.Unauthenticated, status.Code(err), "GetServices without a tenant")
	stream, err := client.FindTraces(t.Context(), &storage.FindTracesRequest{})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Equal(t, codes.Unauthenticated, status.Code(err), "FindTraces without a tenant")
	_, err = ptraceotlp.NewGRPCClient(client.conn).Export(t.Context(), ptraceotlp.NewExportRequest())
	require.Equal(t, codes.Unauthenticated, status.Code(err), "Export without a tenant")

	// The health service is not tenant data, and a probe has no way to send a tenant.
	healthClient := grpc_health_v1.NewHealthClient(client.conn)
	for _, service := range []string{"", "jaeger.storage.v2.TraceReader"} {
		res, err := healthClient.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{Service: service})
		require.NoError(t, err, "health check of service %q without a tenant header", service)
		assert.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, res.GetStatus())
	}

	// Neither is the reflection service, which grpcurl and similar tools call without a tenant.
	validateGRPCServer(t, server.GRPCAddr())
}
