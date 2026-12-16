// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"iter"
	"time"

	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
)

// TimeRange is the time in which the caller expects the spans of a trace to start.
// The reader widens it by the maximum trace duration on both sides. In GetTraces a
// Start that is zero stands for now minus the maximum span age, and an End that is
// zero stands for now.
type TimeRange struct {
	Start time.Time
	End   time.Time
}

// TraceLookup is a trace ID with the time ranges that are searched for the spans of
// the trace. GetTraces searches a lookup without a time range as if it had one
// time range whose Start and End are zero.
type TraceLookup struct {
	TraceID    dbmodel.TraceID
	TimeRanges []TimeRange
}

// Reader is a DB-Level abstraction which directly deals with database level operations
type Reader interface {
	// FindSpans retrieves one page of the spans that match the spanQuery (RFC 0016).
	FindSpans(ctx context.Context, spanQuery dbmodel.SpanQueryParameters) (dbmodel.SpanPage, error)
	// FindTraceIDs retrieves traces IDs that match the traceQuery
	FindTraceIDs(ctx context.Context, traceQuery dbmodel.TraceQueryParameters) ([]dbmodel.TraceID, error)
	// FindTraces finds the traces that match the traceQuery and yields their spans in
	// batches, in the same way as GetTraces.
	FindTraces(ctx context.Context, traceQuery dbmodel.TraceQueryParameters) iter.Seq2[[]dbmodel.Span, error]
	// GetOperations returns all operations for a specific service traced by Jaeger
	GetOperations(ctx context.Context, query dbmodel.OperationQueryParameters) ([]dbmodel.Operation, error)
	// GetServices returns all services traced by Jaeger, ordered by frequency
	GetServices(ctx context.Context) ([]string, error)
	// GetTraces loads the traces of the given lookups and yields their spans in batches.
	// A batch holds spans of one trace, all batches of one trace are consecutive, and no
	// batch is empty. Lookups with the same trace ID yield the trace once.
	GetTraces(ctx context.Context, lookups []TraceLookup) iter.Seq2[[]dbmodel.Span, error]
	// FindTraceSummaries natively computes per-trace summaries for traces matching
	// the query. It returns errors.ErrUnsupported when the backend cannot compute
	// them (e.g. Painless scripting is disabled).
	FindTraceSummaries(ctx context.Context, traceQuery dbmodel.TraceQueryParameters) ([]dbmodel.TraceSummary, error)
}
