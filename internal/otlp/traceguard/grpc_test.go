// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	grpcproto "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestGuardCodec(t *testing.T) {
	delegate := &recordingCodec{name: "proto", marshaled: []byte("marshaled")}
	limits := defaultLimits
	limits.maxSpans = 1
	codec := &guardCodec{
		CodecV2:     delegate,
		limits:      limits,
		shouldGuard: func(any) bool { return true },
	}

	t.Run("name and marshal delegate", func(t *testing.T) {
		require.Equal(t, "proto", codec.Name())
		buffers, err := codec.Marshal("value")
		require.NoError(t, err)
		require.Equal(t, []byte("marshaled"), buffers.Materialize())
	})

	t.Run("valid payload delegates", func(t *testing.T) {
		delegate.unmarshalCalled.Store(false)
		payload := traceRequestWithSpans(1, 2)
		half := len(payload) / 2
		data := mem.BufferSlice{mem.SliceBuffer(payload[:half]), mem.SliceBuffer(payload[half:])}
		require.NoError(t, codec.Unmarshal(data, new(any)))
		require.True(t, delegate.unmarshalCalled.Load())
	})

	t.Run("limit rejects before delegate", func(t *testing.T) {
		delegate.unmarshalCalled.Store(false)
		data := mem.BufferSlice{mem.SliceBuffer(traceRequestWithSpans(2, 2))}
		require.ErrorIs(t, codec.Unmarshal(data, new(any)), errMaxSpans)
		require.False(t, delegate.unmarshalCalled.Load())
	})

	t.Run("malformed rejects before delegate", func(t *testing.T) {
		delegate.unmarshalCalled.Store(false)
		data := mem.BufferSlice{mem.SliceBuffer([]byte{0x80})}
		require.ErrorContains(t, codec.Unmarshal(data, new(any)), "malformed OTLP protobuf")
		require.False(t, delegate.unmarshalCalled.Load())
	})

	t.Run("unmatched type delegates without scanning", func(t *testing.T) {
		delegate.unmarshalCalled.Store(false)
		codec.shouldGuard = func(any) bool { return false }
		data := mem.BufferSlice{mem.SliceBuffer([]byte{0x80})}
		require.NoError(t, codec.Unmarshal(data, new(any)))
		require.True(t, delegate.unmarshalCalled.Load())
		codec.shouldGuard = func(any) bool { return true }
	})
}

func TestGRPCServerOptionGuardsPdataRequest(t *testing.T) {
	limits := defaultLimits
	limits.maxSpans = 1
	options, err := mustNewGuard(t, HTTPConfig{}, limits).GetGRPCServerOptions(context.Background())
	require.NoError(t, err)

	service := &recordingTraceServer{}
	client := ptraceotlp.NewGRPCClient(startTraceServer(t, func(server *grpc.Server) {
		ptraceotlp.RegisterGRPCServer(server, service)
	}, options...))

	_, err = client.Export(context.Background(), exportRequestWithSpans(1))
	require.NoError(t, err)
	require.True(t, service.called.Swap(false))

	_, err = client.Export(context.Background(), exportRequestWithSpans(2))
	require.Equal(t, codes.Internal, status.Code(err))
	require.ErrorContains(t, err, "span budget")
	require.False(t, service.called.Load())
}

func TestRegisterGRPCServiceKeepsServiceDescription(t *testing.T) {
	unguarded, guarded := grpc.NewServer(), grpc.NewServer()
	ptraceotlp.RegisterGRPCService(unguarded, &recordingTraceServer{})
	RegisterGRPCService(guarded, &recordingTraceServer{})
	require.Equal(t, unguarded.GetServiceInfo(), guarded.GetServiceInfo())
}

func TestRegisterGRPCService(t *testing.T) {
	service := &recordingTraceServer{}
	connection := startTraceServer(t, func(server *grpc.Server) {
		RegisterGRPCService(server, service)
	})
	client := ptraceotlp.NewGRPCClient(connection)

	_, err := client.Export(context.Background(), exportRequestWithSpans(DefaultMaxSpans))
	require.NoError(t, err)
	require.True(t, service.called.Swap(false))

	_, err = client.Export(context.Background(), exportRequestWithSpans(DefaultMaxSpans+1))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "span budget")
	require.False(t, service.called.Load())

	send := func(payload []byte) error {
		codec := &recordingCodec{name: grpcproto.Name, marshaled: payload}
		return connection.Invoke(context.Background(), traceExportMethod, new(any), new(any), grpc.ForceCodecV2(codec))
	}
	err = send([]byte{0x80})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "malformed OTLP protobuf payload")
	require.False(t, service.called.Load())

	// The guard does not check the wire type of a scalar. pdata does.
	err = send(requestWithSpan(appendVarintField(nil, 5, 1)))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "wrong wireType")
	require.False(t, service.called.Load())
}

func TestRegisterGRPCServiceRunsInterceptorsFirst(t *testing.T) {
	type contextKey struct{}
	var deny atomic.Bool
	interceptor := func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		assert.Nil(t, request)
		assert.NotNil(t, info.Server)
		assert.Equal(t, traceExportMethod, info.FullMethod)
		if deny.Load() {
			return nil, status.Error(codes.Unauthenticated, "denied")
		}
		return handler(context.WithValue(ctx, contextKey{}, "from interceptor"), request)
	}
	service := &recordingTraceServer{}
	client := ptraceotlp.NewGRPCClient(startTraceServer(t, func(server *grpc.Server) {
		RegisterGRPCService(server, service)
	}, grpc.UnaryInterceptor(interceptor)))

	_, err := client.Export(context.Background(), exportRequestWithSpans(1))
	require.NoError(t, err)
	require.Equal(t, "from interceptor", service.lastContext().Value(contextKey{}))

	tooManySpans := exportRequestWithSpans(DefaultMaxSpans + 1)
	_, err = client.Export(context.Background(), tooManySpans)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	deny.Store(true)
	_, err = client.Export(context.Background(), tooManySpans)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
}

func TestReceiveGuardedReturnsErrorsOfReceive(t *testing.T) {
	failure := errors.New("receive failure")
	var received any
	receive := func(message any) error {
		received = message
		return failure
	}

	require.ErrorIs(t, receiveGuarded(receive, struct{ pdataMessage }{}), failure)
	require.IsType(t, &guardedMessage{}, received)

	otherMessage := new(any)
	require.ErrorIs(t, receiveGuarded(receive, otherMessage), failure)
	require.Same(t, otherMessage, received)
}

const traceExportMethod = "/opentelemetry.proto.collector.trace.v1.TraceService/Export"

func startTraceServer(t *testing.T, register func(*grpc.Server), options ...grpc.ServerOption) *grpc.ClientConn {
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(options...)
	register(server)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, listener.Close())
		<-serveErr
	})

	connection, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	return connection
}

func exportRequestWithSpans(count int) ptraceotlp.ExportRequest {
	request := ptraceotlp.NewExportRequest()
	spans := request.Traces().ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for range count {
		spans.AppendEmpty()
	}
	return request
}

func TestIsTraceExportRequestRejectsOtherTypes(t *testing.T) {
	require.False(t, isTraceExportRequest(nil))
	require.False(t, isTraceExportRequest(1))
	require.False(t, isTraceExportRequest(new(any)))
}

type recordingCodec struct {
	name            string
	marshaled       []byte
	unmarshalCalled atomic.Bool
	unmarshalErr    error
}

var _ encoding.CodecV2 = (*recordingCodec)(nil)

func (c *recordingCodec) Name() string {
	return c.name
}

func (c *recordingCodec) Marshal(any) (mem.BufferSlice, error) {
	return mem.BufferSlice{mem.SliceBuffer(c.marshaled)}, nil
}

func (c *recordingCodec) Unmarshal(mem.BufferSlice, any) error {
	c.unmarshalCalled.Store(true)
	return c.unmarshalErr
}

type recordingTraceServer struct {
	ptraceotlp.UnimplementedGRPCServer
	called  atomic.Bool
	context atomic.Value
}

func (s *recordingTraceServer) Export(ctx context.Context, _ ptraceotlp.ExportRequest) (ptraceotlp.ExportResponse, error) {
	s.called.Store(true)
	s.context.Store(ctx)
	return ptraceotlp.NewExportResponse(), nil
}

func (s *recordingTraceServer) lastContext() context.Context {
	return s.context.Load().(context.Context)
}

func TestGuardCodecDelegateErrors(t *testing.T) {
	delegateErr := errors.New("delegate failure")
	delegate := &recordingCodec{name: "proto", unmarshalErr: delegateErr}
	codec := &guardCodec{
		CodecV2:     delegate,
		limits:      defaultLimits,
		shouldGuard: func(any) bool { return false },
	}
	require.ErrorIs(t, codec.Unmarshal(nil, nil), delegateErr)
}
