// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"context"
	"iter"
	"time"

	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

var _ QueryService = (*querysvc.QueryService)(nil)

// QueryService lists the calls that the API v3 handlers make to the query service, directly or
// through the querysvc.FindTraces function. The handlers hold it in place of
// *querysvc.QueryService so that their tests can stub the result of a call and do not depend on
// how the query service computes it.
type QueryService interface {
	GetTraces(ctx context.Context, params querysvc.GetTraceParams) iter.Seq2[[]jptrace.AggregatedTrace, error]
	FindTraceIDs(ctx context.Context, query querysvc.TraceQueryParams) iter.Seq2[querysvc.PageChunk[[]tracestore.FoundTraceID], error]
	FindTraceSummaries(ctx context.Context, query querysvc.TraceQueryParams) iter.Seq2[querysvc.PageChunk[[]tracestore.TraceSummary], error]
	FindSpans(ctx context.Context, query querysvc.SpanQueryParams) iter.Seq2[tracestore.PageChunk[ptrace.Traces], error]
	GetServices(ctx context.Context) ([]string, error)
	GetOperations(ctx context.Context, query tracestore.OperationQueryParams) ([]tracestore.Operation, error)
	GetDependencies(ctx context.Context, endTs time.Time, lookback time.Duration) ([]model.DependencyLink, error)
	SearchCapabilities(ctx context.Context) (tracestore.SearchCapabilities, error)
}
