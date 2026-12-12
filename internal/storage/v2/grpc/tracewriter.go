// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"fmt"

	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

var _ tracestore.Writer = (*TraceWriter)(nil)

var permanentWriteErrorsGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.storage.grpc.permanentWriteErrors",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription("Marks remote-storage trace export errors with non-retryable gRPC status codes as permanent, so the exporter drops the batch instead of retrying it."),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10450"),
)

type TraceWriter struct {
	client ptraceotlp.GRPCClient
}

// NewTraceWriter creates a TraceWriter that exports traces to a remote gRPC storage server.
//
// The provided gRPC connection is used exclusively for sending trace data to the backend.
// To prevent recursive trace generation, this connection should not have instrumentation enabled.
func NewTraceWriter(conn *grpc.ClientConn) *TraceWriter {
	return &TraceWriter{
		client: ptraceotlp.NewGRPCClient(conn),
	}
}

func (tw *TraceWriter) WriteTraces(ctx context.Context, td ptrace.Traces) error {
	req := ptraceotlp.NewExportRequestFromTraces(td)
	_, err := tw.client.Export(ctx, req)
	if err != nil {
		return classifyTraceWriterError(err)
	}
	return nil
}

func classifyTraceWriterError(err error) error {
	err = fmt.Errorf("failed to export traces: %w", err)
	if !permanentWriteErrorsGate.IsEnabled() {
		return err
	}
	grpcStatus, ok := status.FromError(err)
	if !ok || isRetryableGRPCStatus(grpcStatus) {
		return err
	}
	return consumererror.NewPermanent(err)
}

func isRetryableGRPCStatus(grpcStatus *status.Status) bool {
	switch grpcStatus.Code() {
	// Unknown is what a remote storage server built on Handler returns for every backend error,
	// including transient ones such as a lost database connection.
	case codes.Unknown,
		codes.Canceled,
		codes.DeadlineExceeded,
		codes.Aborted,
		codes.OutOfRange,
		codes.Unavailable,
		codes.DataLoss:
		return true
	case codes.ResourceExhausted:
		for _, detail := range grpcStatus.Details() {
			if _, ok := detail.(*errdetails.RetryInfo); ok {
				return true
			}
		}
		return false
	default:
		return false
	}
}
