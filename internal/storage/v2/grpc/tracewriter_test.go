// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/otlp/traceguard"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

type testWriterServer struct {
	ptraceotlp.UnimplementedGRPCServer

	err error
}

func (s *testWriterServer) Export(
	context.Context,
	ptraceotlp.ExportRequest,
) (ptraceotlp.ExportResponse, error) {
	return ptraceotlp.NewExportResponse(), s.err
}

func startWriterServer(t *testing.T, testServer ptraceotlp.GRPCServer) *grpc.ClientConn {
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)

	server := grpc.NewServer()
	ptraceotlp.RegisterGRPCServer(server, testServer)

	go func() {
		server.Serve(listener)
	}()

	conn, err := grpc.NewClient(
		listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)

	t.Cleanup(
		func() {
			conn.Close()
			server.Stop()
			listener.Close()
		},
	)

	return conn
}

func TestTraceWriter_WriteTraces(t *testing.T) {
	resourceExhaustedWithRetryInfo, err := status.New(codes.ResourceExhausted, "test").WithDetails(&errdetails.RetryInfo{})
	require.NoError(t, err)

	// One row per gRPC code, so that changing the classification of any code fails a test.
	tests := []struct {
		name              string
		serverErr         error
		expectedCode      codes.Code
		expectedPermanent bool
	}{
		{
			// status.Error returns nil for OK, so the export succeeds.
			name:      "OK",
			serverErr: status.Error(codes.OK, "test"),
		},
		{
			name:         "Canceled",
			serverErr:    status.Error(codes.Canceled, "test"),
			expectedCode: codes.Canceled,
		},
		{
			name:         "Unknown",
			serverErr:    status.Error(codes.Unknown, "test"),
			expectedCode: codes.Unknown,
		},
		{
			name:              "InvalidArgument",
			serverErr:         status.Error(codes.InvalidArgument, "test"),
			expectedCode:      codes.InvalidArgument,
			expectedPermanent: true,
		},
		{
			name:         "DeadlineExceeded",
			serverErr:    status.Error(codes.DeadlineExceeded, "test"),
			expectedCode: codes.DeadlineExceeded,
		},
		{
			name:         "NotFound",
			serverErr:    status.Error(codes.NotFound, "test"),
			expectedCode: codes.NotFound,
		},
		{
			name:         "AlreadyExists",
			serverErr:    status.Error(codes.AlreadyExists, "test"),
			expectedCode: codes.AlreadyExists,
		},
		{
			name:         "PermissionDenied",
			serverErr:    status.Error(codes.PermissionDenied, "test"),
			expectedCode: codes.PermissionDenied,
		},
		{
			name:              "ResourceExhausted without retry info",
			serverErr:         status.Error(codes.ResourceExhausted, "test"),
			expectedCode:      codes.ResourceExhausted,
			expectedPermanent: true,
		},
		{
			name:         "ResourceExhausted with retry info",
			serverErr:    resourceExhaustedWithRetryInfo.Err(),
			expectedCode: codes.ResourceExhausted,
		},
		{
			name:         "FailedPrecondition",
			serverErr:    status.Error(codes.FailedPrecondition, "test"),
			expectedCode: codes.FailedPrecondition,
		},
		{
			name:         "Aborted",
			serverErr:    status.Error(codes.Aborted, "test"),
			expectedCode: codes.Aborted,
		},
		{
			name:         "OutOfRange",
			serverErr:    status.Error(codes.OutOfRange, "test"),
			expectedCode: codes.OutOfRange,
		},
		{
			name:         "Unimplemented",
			serverErr:    status.Error(codes.Unimplemented, "test"),
			expectedCode: codes.Unimplemented,
		},
		{
			name:         "Internal",
			serverErr:    status.Error(codes.Internal, "test"),
			expectedCode: codes.Internal,
		},
		{
			name:         "Unavailable",
			serverErr:    status.Error(codes.Unavailable, "test"),
			expectedCode: codes.Unavailable,
		},
		{
			name:         "DataLoss",
			serverErr:    status.Error(codes.DataLoss, "test"),
			expectedCode: codes.DataLoss,
		},
		{
			name:         "Unauthenticated",
			serverErr:    status.Error(codes.Unauthenticated, "test"),
			expectedCode: codes.Unauthenticated,
		},
		{
			// grpc-go reports a handler error without a gRPC status as Unknown.
			name:         "error without status",
			serverErr:    assert.AnError,
			expectedCode: codes.Unknown,
		},
	}

	for _, gateEnabled := range []bool{true, false} {
		for _, test := range tests {
			t.Run(fmt.Sprintf("%s/gate=%t", test.name, gateEnabled), func(t *testing.T) {
				testutils.SetFeatureGate(t, permanentWriteErrorsGate, gateEnabled)
				conn := startWriterServer(t, &testWriterServer{err: test.serverErr})

				err := NewTraceWriter(conn).WriteTraces(context.Background(), ptrace.NewTraces())
				if test.serverErr == nil {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, "failed to export traces")
				assert.Equal(t, test.expectedCode, status.Code(err))
				assert.Equal(t, test.expectedPermanent && gateEnabled, consumererror.IsPermanent(err))
			})
		}
	}
}

func TestClassifyTraceWriterError_ErrorWithoutStatusIsRetryable(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)
	err := classifyTraceWriterError(assert.AnError)
	require.ErrorContains(t, err, "failed to export traces")
	assert.False(t, consumererror.IsPermanent(err))
}

// A server built on Handler returns the backend error unchanged, so a backend error without a
// gRPC status arrives as Unknown and one with a status keeps its code.
func TestTraceWriter_BackendErrorThroughHandler(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)
	tests := []struct {
		name              string
		backendErr        error
		expectedCode      codes.Code
		expectedPermanent bool
	}{
		{
			name:         "plain error is retryable",
			backendErr:   errors.New("backend failure"),
			expectedCode: codes.Unknown,
		},
		{
			name:         "internal status is retryable",
			backendErr:   status.Error(codes.Internal, "backend failure"),
			expectedCode: codes.Internal,
		},
		{
			name:         "wrapped unavailable status is retryable",
			backendErr:   fmt.Errorf("write failed: %w", status.Error(codes.Unavailable, "backend failure")),
			expectedCode: codes.Unavailable,
		},
		{
			name:              "resource exhausted status without retry info is permanent",
			backendErr:        status.Error(codes.ResourceExhausted, "backend failure"),
			expectedCode:      codes.ResourceExhausted,
			expectedPermanent: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			backend := tracestoremocks.NewWriter(t)
			backend.On("WriteTraces", mock.Anything, mock.Anything).Return(test.backendErr).Once()
			conn := startWriterServer(t, NewHandler(new(tracestoremocks.Reader), backend, nil))

			err := NewTraceWriter(conn).WriteTraces(context.Background(), ptrace.NewTraces())
			require.ErrorContains(t, err, "backend failure")
			assert.Equal(t, test.expectedCode, status.Code(err))
			assert.Equal(t, test.expectedPermanent, consumererror.IsPermanent(err))
		})
	}
}

// A retry sends the same request again, so TraceWriter must not have its caller retry a request
// that the server rejects for its structure.
func TestTraceWriter_RequestOverStructuralLimitIsPermanent(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)
	testutils.SetFeatureGate(t, traceguard.FeatureGate, true)
	backend := tracestoremocks.NewWriter(t)
	backend.On("WriteTraces", mock.Anything, mock.Anything).Return(nil).Maybe()
	listener, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	NewHandler(new(tracestoremocks.Reader), backend, nil).Register(server, health.NewServer())
	writer := NewTraceWriter(startServer(t, server, listener))

	traces := ptrace.NewTraces()
	for range traceguard.DefaultMaxResourceSpans + 1 {
		traces.ResourceSpans().AppendEmpty()
	}
	err = writer.WriteTraces(t.Context(), traces)
	require.ErrorContains(t, err, "OTLP trace request exceeds the resource spans budget")
	assert.True(t, consumererror.IsPermanent(err))
	backend.AssertNotCalled(t, "WriteTraces", mock.Anything, mock.Anything)
}

// rawCodec passes []byte messages through unchanged, so a test can send or reply with a body
// that the other side cannot decode.
type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("unexpected type %T", v)
	}
	return b, nil
}

func (rawCodec) Unmarshal([]byte, any) error { return nil }

func (rawCodec) Name() string { return "raw" }

const traceExportMethod = "/opentelemetry.proto.collector.trace.v1.TraceService/Export"

// startRawResponseServer starts a server whose Export replies with a body the client cannot decode.
func startRawResponseServer(t *testing.T) *grpc.ClientConn {
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)

	server := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}))
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "opentelemetry.proto.collector.trace.v1.TraceService",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Export",
			Handler: func(_ any, _ context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
				if err := dec(new([]byte)); err != nil {
					return nil, err
				}
				return []byte{0xff}, nil
			},
		}},
	}, nil)
	go func() {
		server.Serve(listener)
	}()

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		conn.Close()
		server.Stop()
		listener.Close()
	})
	return conn
}

// grpc-go returns Internal both when the server cannot decode the request and when the client
// cannot decode the response, so neither may be treated as a rejection of the payload.
func TestTraceWriter_DecodingFailuresAreRetryable(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)

	t.Run("undecodable request", func(t *testing.T) {
		conn := startWriterServer(t, &testWriterServer{})
		err := conn.Invoke(context.Background(), traceExportMethod, []byte{0xff}, new([]byte), grpc.ForceCodec(rawCodec{}))
		require.Equal(t, codes.Internal, status.Code(err))
		assert.False(t, consumererror.IsPermanent(classifyTraceWriterError(err)))
	})

	t.Run("undecodable response", func(t *testing.T) {
		conn := startRawResponseServer(t)
		err := NewTraceWriter(conn).WriteTraces(context.Background(), ptrace.NewTraces())
		require.ErrorContains(t, err, "failed to export traces")
		require.Equal(t, codes.Internal, status.Code(err))
		assert.False(t, consumererror.IsPermanent(err))
	})
}
