// Copyright (c) 2027 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/confignet"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/grpctest"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	depsmocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

func startServerWithTenancy(t *testing.T) (*Server, *grpcClient) {
	traceReader := &tracestoremocks.Reader{}
	traceReader.On("GetServices", mock.Anything).Return([]string{"svc"}, nil)
	qs := querysvc.NewQueryService(traceReader, &depsmocks.Reader{}, querysvc.QueryServiceOptions{})

	opts := &QueryOptions{
		RequestTimeout: DefaultRequestTimeout,
		TenancyLegacy:  tenancy.Options{Enabled: true},
		HTTP:           confighttp.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
		GRPC:           configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0", Transport: confignet.TransportTypeTCP}},
	}
	tenancyMgr := tenancy.NewManager(&opts.TenancyLegacy)
	telset := initTelSet(zaptest.NewLogger(t), nooptrace.NewTracerProvider())
	server, err := NewServer(context.Background(), qs, nil, opts, noBackendCaps, tenancyMgr, telset)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	client := newGRPCClient(t, server.GRPCAddr())
	t.Cleanup(func() { require.NoError(t, client.conn.Close()) })
	return server, client
}

// A gRPC health checker (a Kubernetes grpc probe, an AWS ALB or GCP load balancer
// health check) cannot attach a tenant header to its request. With multi-tenancy
// enabled, the health service of the query gRPC port must still answer it, while the
// query API itself keeps requiring a tenant.
func TestServerGRPCHealthCheckWithTenancy(t *testing.T) {
	server, client := startServerWithTenancy(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The query API is still guarded: a call without a tenant is refused.
	_, err := api_v3.NewQueryServiceClient(client.conn).GetServices(ctx, &api_v3.GetServicesRequest{})
	require.Equal(t, codes.Unauthenticated, status.Code(err), "the query API must require a tenant")

	// The health service is not tenant data, and a probe has no way to send a tenant.
	healthClient := grpc_health_v1.NewHealthClient(client.conn)
	for _, service := range []string{"", "jaeger.api_v3.QueryService"} {
		res, err := healthClient.Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: service})
		require.NoError(t, err, "health check of service %q without a tenant header", service)
		assert.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, res.GetStatus())
	}

	// Neither is the reflection service, which grpcurl and similar tools call without a tenant.
	grpctest.ReflectionServiceValidator{
		HostPort:         server.GRPCAddr(),
		ExpectedServices: []string{"jaeger.api_v3.QueryService", "grpc.health.v1.Health"},
	}.Execute(t)
}
