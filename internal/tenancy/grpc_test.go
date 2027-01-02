// Copyright (c) 2022 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tenancy

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/grpcserverstream"
)

func TestTenancyInterceptors(t *testing.T) {
	tests := []struct {
		name       string
		tenancyMgr *Manager
		ctx        context.Context
		errMsg     string
	}{
		{
			name:       "missing tenant context",
			tenancyMgr: NewManager(&Options{Enabled: true}),
			ctx:        context.Background(),
			errMsg:     "rpc error: code = PermissionDenied desc = missing tenant header",
		},
		{
			name:       "invalid tenant context",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"megacorp"}}),
			ctx:        WithTenant(context.Background(), "acme"),
			errMsg:     "rpc error: code = PermissionDenied desc = unknown tenant",
		},
		{
			name:       "valid tenant context",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"acme"}}),
			ctx:        WithTenant(context.Background(), "acme"),
			errMsg:     "",
		},
		{
			name:       "invalid tenant header",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"megacorp"}}),
			ctx:        metadata.NewIncomingContext(context.Background(), map[string][]string{"x-tenant": {"acme"}}),
			errMsg:     "rpc error: code = PermissionDenied desc = unknown tenant",
		},
		{
			name:       "missing tenant header",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"megacorp"}}),
			ctx:        metadata.NewIncomingContext(context.Background(), map[string][]string{}),
			errMsg:     "rpc error: code = Unauthenticated desc = missing tenant header",
		},
		{
			name:       "empty tenant header",
			tenancyMgr: NewManager(&Options{Enabled: true}),
			ctx:        metadata.NewIncomingContext(context.Background(), map[string][]string{"x-tenant": {""}}),
			errMsg:     "rpc error: code = PermissionDenied desc = unknown tenant",
		},
		{
			name:       "valid tenant header",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"acme"}}),
			ctx:        metadata.NewIncomingContext(context.Background(), map[string][]string{"x-tenant": {"acme"}}),
			errMsg:     "",
		},
		{
			name:       "extra tenant header",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"acme"}}),
			ctx:        metadata.NewIncomingContext(context.Background(), map[string][]string{"x-tenant": {"acme", "megacorp"}}),
			errMsg:     "rpc error: code = PermissionDenied desc = extra tenant header",
		},
		{
			name:       "missing tenant context",
			tenancyMgr: NewManager(&Options{Enabled: true}),
			ctx: client.NewContext(context.Background(), client.Info{
				Metadata: client.NewMetadata(map[string][]string{}),
			}),
			errMsg: "rpc error: code = PermissionDenied desc = missing tenant header",
		},
		{
			name:       "invalid tenant context",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"megacorp"}}),
			ctx: client.NewContext(context.Background(), client.Info{
				Metadata: client.NewMetadata(map[string][]string{"x-tenant": {"acme"}}),
			}),
			errMsg: "rpc error: code = PermissionDenied desc = unknown tenant",
		},
		{
			name:       "valid tenant context",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"acme"}}),
			ctx: client.NewContext(context.Background(), client.Info{
				Metadata: client.NewMetadata(map[string][]string{"x-tenant": {"acme"}}),
			}),
			errMsg: "",
		},
		{
			name:       "extra tenant context",
			tenancyMgr: NewManager(&Options{Enabled: true, Tenants: []string{"acme"}}),
			ctx: client.NewContext(context.Background(), client.Info{
				Metadata: client.NewMetadata(map[string][]string{"x-tenant": {"acme", "megacorp"}}),
			}),
			errMsg: "rpc error: code = PermissionDenied desc = extra tenant header",
		},
		{
			name:       "empty tenant context",
			tenancyMgr: NewManager(&Options{Enabled: true}),
			ctx: client.NewContext(context.Background(), client.Info{
				Metadata: client.NewMetadata(map[string][]string{"x-tenant": {""}}),
			}),
			errMsg: "rpc error: code = PermissionDenied desc = unknown tenant",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			interceptor := NewGuardingStreamInterceptor(test.tenancyMgr)
			ss := grpcserverstream.WithContext(test.ctx, nil)
			ssi := grpc.StreamServerInfo{}
			handler := func(any, grpc.ServerStream) error {
				// do nothing
				return nil
			}
			err := interceptor(0, ss, &ssi, handler)
			if test.errMsg == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Equal(t, test.errMsg, err.Error())
			}

			uinterceptor := NewGuardingUnaryInterceptor(test.tenancyMgr)
			usi := &grpc.UnaryServerInfo{}
			iface := 0
			uhandler := func(_ context.Context, req any) (any, error) {
				// do nothing
				return req, nil
			}
			_, err = uinterceptor(test.ctx, iface, usi, uhandler)
			if test.errMsg == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Equal(t, test.errMsg, err.Error())
			}
		})
	}
}

// TestGuardingInterceptorsSkipHealthAndReflection verifies that the health and reflection
// services answer without a tenant, which a health checker cannot send, while any other
// service still requires one.
func TestGuardingInterceptorsSkipHealthAndReflection(t *testing.T) {
	tm := NewManager(&Options{Enabled: true})
	tests := []struct {
		name    string
		server  any
		guarded bool
	}{
		{name: "health", server: health.NewServer()},
		{name: "reflection v1", server: grpc_reflection_v1.UnimplementedServerReflectionServer{}},
		{name: "reflection v1alpha", server: grpc_reflection_v1alpha.UnimplementedServerReflectionServer{}},
		{name: "other service", server: 0, guarded: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var called bool
			handler := func(any, grpc.ServerStream) error {
				called = true
				return nil
			}
			err := NewGuardingStreamInterceptor(tm)(test.server, grpcserverstream.WithContext(context.Background(), nil), &grpc.StreamServerInfo{}, handler)
			assertGuarded(t, test.guarded, called, err)

			called = false
			uhandler := func(_ context.Context, req any) (any, error) {
				called = true
				return req, nil
			}
			_, err = NewGuardingUnaryInterceptor(tm)(context.Background(), nil, &grpc.UnaryServerInfo{Server: test.server}, uhandler)
			assertGuarded(t, test.guarded, called, err)
		})
	}
}

func assertGuarded(t *testing.T, guarded, called bool, err error) {
	t.Helper()
	if guarded {
		require.ErrorIs(t, err, ErrMissingTenantHeader)
		assert.False(t, called)
		return
	}
	require.NoError(t, err)
	assert.True(t, called)
}

func TestGetValidTenantMarksMissingHeader(t *testing.T) {
	tm := NewManager(&Options{Enabled: true, Tenants: []string{"acme"}})
	contextWithHeader := func(tenants ...string) context.Context {
		return metadata.NewIncomingContext(context.Background(), map[string][]string{"x-tenant": tenants})
	}
	tests := []struct {
		name            string
		ctx             context.Context
		expectedCode    codes.Code
		isMissingHeader bool
	}{
		{
			name:            "no metadata",
			ctx:             context.Background(),
			expectedCode:    codes.PermissionDenied,
			isMissingHeader: true,
		},
		{
			name:            "metadata without the header",
			ctx:             contextWithHeader(),
			expectedCode:    codes.Unauthenticated,
			isMissingHeader: true,
		},
		{
			name:         "unknown tenant",
			ctx:          contextWithHeader("megacorp"),
			expectedCode: codes.PermissionDenied,
		},
		{
			name:         "extra tenant header",
			ctx:          contextWithHeader("acme", "megacorp"),
			expectedCode: codes.PermissionDenied,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := GetValidTenant(test.ctx, tm)
			assert.Equal(t, test.expectedCode, status.Code(err))
			assert.Equal(t, test.isMissingHeader, errors.Is(err, ErrMissingTenantHeader))
		})
	}
}

func TestClientUnaryInterceptor(t *testing.T) {
	tm := NewManager(&Options{Enabled: true, Tenants: []string{"acme"}})
	interceptor := NewClientUnaryInterceptor(tm)
	var tenant string
	fakeErr := errors.New("foo")
	invoker := func(ctx context.Context, _ /* method */ string, _ /* req */, _ /* reply */ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		md, ok := metadata.FromOutgoingContext(ctx)
		assert.True(t, ok)
		ten, err := tenantFromMetadata(md, tm.Header)
		require.NoError(t, err)
		tenant = ten
		return fakeErr
	}
	ctx := WithTenant(context.Background(), "acme")
	err := interceptor(ctx, "method", "request", "response", nil, invoker)
	assert.Equal(t, "acme", tenant)
	assert.Same(t, fakeErr, err)
}

func TestClientStreamInterceptor(t *testing.T) {
	tm := NewManager(&Options{Enabled: true, Tenants: []string{"acme"}})
	interceptor := NewClientStreamInterceptor(tm)
	var tenant string
	fakeErr := errors.New("foo")
	ctx := WithTenant(context.Background(), "acme")
	streamer := func(ctx context.Context, _ *grpc.StreamDesc, _ *grpc.ClientConn, _ /* method */ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		md, ok := metadata.FromOutgoingContext(ctx)
		assert.True(t, ok)
		ten, err := tenantFromMetadata(md, tm.Header)
		require.NoError(t, err)
		tenant = ten
		return nil, fakeErr
	}
	stream, err := interceptor(ctx, &grpc.StreamDesc{}, nil, "", streamer)
	assert.Same(t, fakeErr, err)
	require.Nil(t, stream)
	assert.Equal(t, "acme", tenant)
}
