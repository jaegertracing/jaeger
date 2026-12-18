// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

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
	delegate := &recordingCodec{name: "proto"}
	limits := defaultLimits
	limits.maxSpans = 1
	codec := &guardCodec{
		delegate:    func() encoding.CodecV2 { return delegate },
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

func TestGRPCServerOptionAPIs(t *testing.T) {
	option, err := NewGRPCServerOption()
	require.NoError(t, err)
	require.NotNil(t, option)

	options, err := mustNewGuard(t, HTTPConfig{}, defaultLimits).GetGRPCServerOptions(context.Background())
	require.NoError(t, err)
	require.Len(t, options, 1)

	invalid := defaultLimits
	invalid.maxNodes = 0
	_, err = buildGRPCServerOption(invalid)
	require.Error(t, err)
	_, err = newGRPCServerOptionWithCodec(defaultLimits, func() encoding.CodecV2 { return nil })
	require.ErrorContains(t, err, "not registered")

	guard := &Guard{limits: invalid}
	_, err = guard.GetGRPCServerOptions(context.Background())
	require.Error(t, err)
}

func TestGRPCServerOptionGuardsPdataRequest(t *testing.T) {
	limits := defaultLimits
	limits.maxSpans = 1
	option, err := buildGRPCServerOption(limits)
	require.NoError(t, err)

	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(option)
	service := &recordingTraceServer{}
	ptraceotlp.RegisterGRPCServer(server, service)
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
	client := ptraceotlp.NewGRPCClient(connection)

	validRequest := ptraceotlp.NewExportRequest()
	validRequest.Traces().ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	_, err = client.Export(context.Background(), validRequest)
	require.NoError(t, err)
	require.True(t, service.called.Swap(false))

	rejectedRequest := ptraceotlp.NewExportRequest()
	spans := rejectedRequest.Traces().ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	spans.AppendEmpty()
	spans.AppendEmpty()
	_, err = client.Export(context.Background(), rejectedRequest)
	require.Equal(t, codes.Internal, status.Code(err))
	require.ErrorContains(t, err, "span budget")
	require.False(t, service.called.Load())
}

func TestIsTraceExportRequestRejectsOtherTypes(t *testing.T) {
	require.False(t, isTraceExportRequest(nil))
	require.False(t, isTraceExportRequest(1))
	require.False(t, isTraceExportRequest(new(any)))
}

type recordingCodec struct {
	name            string
	unmarshalCalled atomic.Bool
	unmarshalErr    error
}

var _ encoding.CodecV2 = (*recordingCodec)(nil)

func (c *recordingCodec) Name() string {
	return c.name
}

func (*recordingCodec) Marshal(any) (mem.BufferSlice, error) {
	return mem.BufferSlice{mem.SliceBuffer([]byte("marshaled"))}, nil
}

func (c *recordingCodec) Unmarshal(mem.BufferSlice, any) error {
	c.unmarshalCalled.Store(true)
	return c.unmarshalErr
}

type recordingTraceServer struct {
	ptraceotlp.UnimplementedGRPCServer
	called atomic.Bool
}

func (s *recordingTraceServer) Export(context.Context, ptraceotlp.ExportRequest) (ptraceotlp.ExportResponse, error) {
	s.called.Store(true)
	return ptraceotlp.NewExportResponse(), nil
}

func TestGuardCodecDelegateErrors(t *testing.T) {
	delegateErr := errors.New("delegate failure")
	delegate := &recordingCodec{name: "proto", unmarshalErr: delegateErr}
	codec := &guardCodec{
		delegate:    func() encoding.CodecV2 { return delegate },
		limits:      defaultLimits,
		shouldGuard: func(any) bool { return false },
	}
	require.ErrorIs(t, codec.Unmarshal(nil, nil), delegateErr)
}

// The guard resolves the registered proto codec on each call, as the server's
// default codec selection does, instead of keeping the one present when the
// option was built.
func TestGuardCodecUsesCurrentlyRegisteredProtoCodec(t *testing.T) {
	original := encoding.GetCodecV2(grpcproto.Name)
	t.Cleanup(func() { encoding.RegisterCodecV2(original) })

	codec := &guardCodec{delegate: registeredProtoCodec, limits: defaultLimits, shouldGuard: isTraceExportRequest}
	replacement := &recordingCodec{name: grpcproto.Name}
	encoding.RegisterCodecV2(replacement)

	require.Equal(t, grpcproto.Name, codec.Name())
	require.NoError(t, codec.Unmarshal(mem.BufferSlice{}, new(any)))
	require.True(t, replacement.unmarshalCalled.Load())
}
