// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package headerforwarding

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/jaegertracing/jaeger/internal/grpcserverstream"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestHTTPServerMiddleware_GateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, forwardAllValuesGate, false)
	headers := []ForwardedHeader{
		{
			HTTPName: "x-user",
			Role:     RoleUsername,
		},
	}

	tests := []struct {
		name     string
		reqVals  []string
		wantVals []string
	}{
		{
			name:     "repeated header keeps only the first value",
			reqVals:  []string{"mallory", "alice"},
			wantVals: []string{"mallory"},
		},
		{
			name:     "header with an empty value is still captured",
			reqVals:  []string{""},
			wantVals: []string{""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedHeaders []CapturedHeader
			captureHandler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				capturedHeaders = CapturedFromContext(r.Context())
			})
			req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			for _, v := range tt.reqVals {
				req.Header.Add("x-user", v)
			}
			HTTPServerMiddleware(headers, captureHandler).ServeHTTP(httptest.NewRecorder(), req)
			require.Len(t, capturedHeaders, 1)
			assert.Equal(t, tt.wantVals, capturedHeaders[0].Values)
		})
	}
}

func TestUnaryServerInterceptor_GateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, forwardAllValuesGate, false)
	headers := []ForwardedHeader{
		{
			HTTPName: "x-user",
			Role:     RoleUsername,
		},
	}
	md := metadata.Pairs("x-user", "mallory", "x-user", "alice")
	ctx := metadata.NewIncomingContext(context.Background(), md)

	var capturedHeaders []CapturedHeader
	captureHandler := func(ctx context.Context, _ any) (any, error) {
		capturedHeaders = CapturedFromContext(ctx)
		return nil, nil
	}
	_, err := NewUnaryServerInterceptor(headers)(ctx, nil, &grpc.UnaryServerInfo{}, captureHandler)
	require.NoError(t, err)
	require.Len(t, capturedHeaders, 1)
	assert.Equal(t, []string{"mallory"}, capturedHeaders[0].Values)
}

func TestStreamServerInterceptor_GateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, forwardAllValuesGate, false)
	headers := []ForwardedHeader{
		{
			HTTPName: "x-user",
			Role:     RoleUsername,
		},
	}
	md := metadata.Pairs("x-user", "mallory", "x-user", "alice")
	ctx := metadata.NewIncomingContext(context.Background(), md)

	var capturedHeaders []CapturedHeader
	captureHandler := func(_ any, ss grpc.ServerStream) error {
		capturedHeaders = CapturedFromContext(ss.Context())
		return nil
	}
	err := NewStreamServerInterceptor(headers)(nil, grpcserverstream.WithContext(ctx, nil), &grpc.StreamServerInfo{}, captureHandler)
	require.NoError(t, err)
	require.Len(t, capturedHeaders, 1)
	assert.Equal(t, []string{"mallory"}, capturedHeaders[0].Values)
}
