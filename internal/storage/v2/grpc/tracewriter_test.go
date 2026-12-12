// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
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
	"google.golang.org/grpc/status"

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
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)
	resourceExhaustedWithRetryInfo, err := status.New(codes.ResourceExhausted, "try later").WithDetails(&errdetails.RetryInfo{})
	require.NoError(t, err)

	tests := []struct {
		name              string
		serverErr         error
		expectedErr       string
		expectedPermanent bool
	}{
		{
			name: "no error",
		},
		{
			name:              "internal error is permanent",
			serverErr:         status.Error(codes.Internal, "grpc: failed to unmarshal the received message: string field contains invalid UTF-8"),
			expectedErr:       "failed to export traces",
			expectedPermanent: true,
		},
		{
			name:              "invalid argument is permanent",
			serverErr:         status.Error(codes.InvalidArgument, "invalid request"),
			expectedErr:       "failed to export traces",
			expectedPermanent: true,
		},
		{
			name:        "unknown server error is retryable",
			serverErr:   assert.AnError,
			expectedErr: "failed to export traces",
		},
		{
			name:        "unavailable is retryable",
			serverErr:   status.Error(codes.Unavailable, "try later"),
			expectedErr: "failed to export traces",
		},
		{
			name:              "resource exhausted without retry info is permanent",
			serverErr:         status.Error(codes.ResourceExhausted, "overloaded"),
			expectedErr:       "failed to export traces",
			expectedPermanent: true,
		},
		{
			name:        "resource exhausted with retry info is retryable",
			serverErr:   resourceExhaustedWithRetryInfo.Err(),
			expectedErr: "failed to export traces",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := &testWriterServer{err: test.serverErr}
			conn := startWriterServer(t, server)

			writer := NewTraceWriter(conn)
			err := writer.WriteTraces(context.Background(), ptrace.NewTraces())
			if test.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.expectedErr)
				assert.Equal(t, test.expectedPermanent, consumererror.IsPermanent(err))
			}
		})
	}
}

func TestClassifyTraceWriterError_GenericErrorIsRetryable(t *testing.T) {
	err := classifyTraceWriterError(assert.AnError)
	require.ErrorContains(t, err, "failed to export traces")
	assert.False(t, consumererror.IsPermanent(err))
}

func TestTraceWriter_PermanentWriteErrorsGateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, false)
	conn := startWriterServer(t, &testWriterServer{err: status.Error(codes.InvalidArgument, "invalid request")})

	err := NewTraceWriter(conn).WriteTraces(context.Background(), ptrace.NewTraces())
	require.ErrorContains(t, err, "failed to export traces")
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.False(t, consumererror.IsPermanent(err))
}

func TestTraceWriter_BackendErrorThroughHandlerIsRetryable(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)
	backend := tracestoremocks.NewWriter(t)
	backend.On("WriteTraces", mock.Anything, mock.Anything).Return(errors.New("connection refused")).Once()
	conn := startWriterServer(t, NewHandler(new(tracestoremocks.Reader), backend, nil))

	err := NewTraceWriter(conn).WriteTraces(context.Background(), ptrace.NewTraces())
	require.ErrorContains(t, err, "connection refused")
	assert.False(t, consumererror.IsPermanent(err))
}
