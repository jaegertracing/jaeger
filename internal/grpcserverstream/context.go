// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpcserverstream

import (
	"context"

	"google.golang.org/grpc"
)

// WithContext returns a stream that delegates to ss, except that its Context method returns ctx.
// A stream interceptor needs it to change the context of a call, because grpc.StreamHandler
// takes the context from the stream and not as a parameter.
func WithContext(ctx context.Context, ss grpc.ServerStream) grpc.ServerStream {
	return &contextServerStream{ServerStream: ss, ctx: ctx}
}

type contextServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *contextServerStream) Context() context.Context {
	return s.ctx
}
