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
	featuregate.WithRegisterDescription("Marks remote-storage trace export errors that reject the request itself (InvalidArgument, or ResourceExhausted without RetryInfo such as an oversized request) as permanent, so the exporter drops the batch instead of retrying it."),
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
	wrapped := fmt.Errorf("failed to export traces: %w", err)
	if !permanentWriteErrorsGate.IsEnabled() {
		return wrapped
	}
	if grpcStatus, ok := status.FromError(err); ok && isPermanentGRPCStatus(grpcStatus) {
		return consumererror.NewPermanent(wrapped)
	}
	return wrapped
}

// isPermanentGRPCStatus reports whether the server rejected this particular request in a way
// that resending the same payload cannot fix. Everything else stays retryable, because a
// permanent error drops the batch and only a payload-specific rejection benefits from that:
//   - InvalidArgument: the request content was rejected (permanent in the OTLP exporter too).
//   - ResourceExhausted without RetryInfo: as in the OTLP exporter. grpc-go uses it for a message
//     over the size limit; a server that is only overloaded signals recovery with RetryInfo.
//
// Internal stays retryable, unlike in the OTLP exporter: a backend or proxy can return it for
// transient faults, and grpc-go also returns it when the client cannot decode the response, so it
// does not show that the request was at fault. Codes that fail every request equally (e.g.
// Unauthenticated, PermissionDenied, Unimplemented) and Unknown, which Handler returns for backend
// errors without a gRPC status, also stay retryable, so data queued while the cause is being
// fixed is not dropped.
func isPermanentGRPCStatus(grpcStatus *status.Status) bool {
	switch grpcStatus.Code() {
	case codes.InvalidArgument:
		return true
	case codes.ResourceExhausted:
		for _, detail := range grpcStatus.Details() {
			if _, ok := detail.(*errdetails.RetryInfo); ok {
				return false
			}
		}
		return true
	default:
		return false
	}
}
