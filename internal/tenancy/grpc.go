// Copyright (c) 2022 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tenancy

import (
	"context"
	"errors"

	"go.opentelemetry.io/collector/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/grpcserverstream"
)

// ErrMissingTenantHeader is the cause of the error that GetValidTenant returns
// for a request without the tenancy header. GetValidTenant returns it as
// PermissionDenied or Unauthenticated, and an unknown tenant is
// PermissionDenied too, so the code alone does not identify a missing header.
var ErrMissingTenantHeader = errors.New("missing tenant header")

// missingTenantHeaderError is a gRPC status error with the given code that
// errors.Is matches to ErrMissingTenantHeader.
type missingTenantHeaderError struct {
	code codes.Code
}

func (e missingTenantHeaderError) GRPCStatus() *status.Status {
	return status.New(e.code, ErrMissingTenantHeader.Error())
}

func (e missingTenantHeaderError) Error() string {
	return e.GRPCStatus().Err().Error()
}

func (missingTenantHeaderError) Unwrap() error {
	return ErrMissingTenantHeader
}

func GetValidTenant(ctx context.Context, tm *Manager) (string, error) {
	tenant, err := extractTenantFromSources(ctx, tm.Header)
	if err != nil {
		return "", err
	}

	if !tm.Valid(tenant) {
		return "", status.Errorf(codes.PermissionDenied, "unknown tenant")
	}

	return tenant, nil
}

// helper function to extract tenant from different sources
func extractTenantFromSources(ctx context.Context, header string) (string, error) {
	if tenant := GetTenant(ctx); tenant != "" {
		return tenant, nil
	}

	if cli := client.FromContext(ctx); cli.Metadata.Get(header) != nil {
		if tenants := cli.Metadata.Get(header); len(tenants) > 0 {
			return extractSingleTenant(tenants)
		}
	}

	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", missingTenantHeaderError{code: codes.PermissionDenied}
	}

	return extractSingleTenant(md.Get(header))
}

// Helper function for metadata extraction
func tenantFromMetadata(md metadata.MD, header string) (string, error) {
	tenants := md.Get(header)
	return extractSingleTenant(tenants)
}

// Ensures single tenant value exists
func extractSingleTenant(tenants []string) (string, error) {
	switch len(tenants) {
	case 0:
		return "", missingTenantHeaderError{code: codes.Unauthenticated}
	case 1:
		return tenants[0], nil
	default:
		return "", status.Errorf(codes.PermissionDenied, "extra tenant header")
	}
}

func directlyAttachedTenant(ctx context.Context) bool {
	return GetTenant(ctx) != ""
}

// isHealthOrReflectionServer reports whether srv implements the health or the reflection service.
// The guarding interceptors let their calls through without a tenant: they hold no tenant data,
// and a health checker, such as a Kubernetes probe or a load balancer, cannot send a tenant.
// Every other service stays guarded, including one added to a server later.
func isHealthOrReflectionServer(srv any) bool {
	switch srv.(type) {
	case grpc_health_v1.HealthServer, grpc_reflection_v1.ServerReflectionServer, grpc_reflection_v1alpha.ServerReflectionServer:
		return true
	default:
		return false
	}
}

// NewGuardingStreamInterceptor blocks handling of streams whose tenancy header doesn't meet tenancy requirements.
// It also ensures the tenant is directly in the context, rather than context metadata.
// Streams of the health and reflection services are not guarded.
func NewGuardingStreamInterceptor(tc *Manager) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if isHealthOrReflectionServer(srv) {
			return handler(srv, ss)
		}
		tenant, err := GetValidTenant(ss.Context(), tc)
		if err != nil {
			return err
		}

		if directlyAttachedTenant(ss.Context()) {
			return handler(srv, ss)
		}

		// "upgrade" the tenant to be part of the context, rather than just incoming metadata
		return handler(srv, grpcserverstream.WithContext(WithTenant(ss.Context(), tenant), ss))
	}
}

// NewGuardingUnaryInterceptor blocks handling of RPCs whose tenancy header doesn't meet tenancy requirements.
// It also ensures the tenant is directly in the context, rather than context metadata.
// Calls of the health and reflection services are not guarded.
func NewGuardingUnaryInterceptor(tc *Manager) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if isHealthOrReflectionServer(info.Server) {
			return handler(ctx, req)
		}
		tenant, err := GetValidTenant(ctx, tc)
		if err != nil {
			return nil, err
		}

		if directlyAttachedTenant(ctx) {
			return handler(ctx, req)
		}

		return handler(WithTenant(ctx, tenant), req)
	}
}

// NewClientUnaryInterceptor injects tenant header into gRPC request metadata.
func NewClientUnaryInterceptor(tc *Manager) grpc.UnaryClientInterceptor {
	return grpc.UnaryClientInterceptor(func(
		ctx context.Context,
		method string,
		req, reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		if tenant := GetTenant(ctx); tenant != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, tc.Header, tenant)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})
}

// NewClientStreamInterceptor injects tenant header into gRPC request metadata.
func NewClientStreamInterceptor(tc *Manager) grpc.StreamClientInterceptor {
	return grpc.StreamClientInterceptor(func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		opts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		if tenant := GetTenant(ctx); tenant != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, tc.Header, tenant)
		}
		return streamer(ctx, desc, cc, method, opts...)
	})
}
