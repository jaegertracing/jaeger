// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
)

var _ httpRouter = (*timeoutRouteRegistrar)(nil)

// timeoutRouteRegistrar limits the duration of the requests to the routes registered through it.
// The limit is set per route and not around the whole mux, because the mux also serves
// long-lived streams and routes that are not part of the query API.
type timeoutRouteRegistrar struct {
	mux     *http.ServeMux
	timeout time.Duration
}

func (t *timeoutRouteRegistrar) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	t.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), t.timeout)
		defer cancel()
		handler(w, r.WithContext(ctx))
	})
}

// backendFailureStatus decides from the context and not from the error of the storage, because
// a storage client can time out by itself while the request still has time.
func backendFailureStatus(ctx context.Context) int {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	return http.StatusInternalServerError
}

func newTimeoutUnaryInterceptor(timeout time.Duration) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !isQueryAPIServer(info.Server) {
			return handler(ctx, req)
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		resp, err := handler(ctx, req)
		return resp, deadlineStatus(ctx, err)
	}
}

func newTimeoutStreamInterceptor(timeout time.Duration) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !isQueryAPIServer(srv) {
			return handler(srv, ss)
		}
		ctx, cancel := context.WithTimeout(ss.Context(), timeout)
		defer cancel()
		return deadlineStatus(ctx, handler(srv, &timeoutServerStream{ServerStream: ss, ctx: ctx}))
	}
}

type timeoutServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *timeoutServerStream) Context() context.Context {
	return s.ctx
}

// isQueryAPIServer reports whether srv implements a service of the query API. The health and
// reflection services share the gRPC server with the query API and are excluded from the
// limit, because a client may keep their streams open for as long as it wants.
func isQueryAPIServer(srv any) bool {
	switch srv.(type) {
	case api_v3.QueryServiceServer, api_v3.CapabilitiesServer, api_v2.QueryServiceServer:
		return true
	default:
		return false
	}
}

// deadlineStatus converts the error of a call whose deadline has passed to DEADLINE_EXCEEDED.
// The context decides and not the error, because a storage client can time out by itself
// while the request still has time. An error that tells the client what is wrong with its request is kept.
func deadlineStatus(ctx context.Context, err error) error {
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	switch status.Code(err) {
	case codes.InvalidArgument, codes.NotFound, codes.Unimplemented, codes.PermissionDenied, codes.Unauthenticated:
		return err
	default:
		return status.Error(codes.DeadlineExceeded, status.Convert(err).Message())
	}
}
