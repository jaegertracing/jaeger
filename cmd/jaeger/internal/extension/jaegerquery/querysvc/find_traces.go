// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"iter"

	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// DisableFindTracesGate retires FindTraces, which returns whole traces for a search and cannot
// page them. It is on by default, so that a client that still calls FindTraces fails before its
// code is deleted, while the operator can still restore the call by disabling the gate.
var DisableFindTracesGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.query.disableFindTraces",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled (the default), the jaeger_query extension refuses the FindTraces call of "+
			"its gRPC query services with the status Unimplemented, and the HTTP endpoint "+
			"GET /api/v3/traces with the status 501; search for trace summaries or spans "+
			"instead, and then request the traces by ID. Disable the gate with "+
			"--feature-gates=-jaeger.query.disableFindTraces to serve FindTraces again. The "+
			"option to disable this gate is planned for removal in v2.26.0.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10618"),
)

// traceQuerier is the part of the query service that FindTraces calls.
type traceQuerier interface {
	FindTraceIDs(ctx context.Context, query TraceQueryParams) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error]
	GetTraces(ctx context.Context, params GetTraceParams) iter.Seq2[[]tracestore.TraceChunk, error]
}

// queryContextHolder exists because the interceptor contract requires that the result hooks
// receive the context returned by the query hooks, and a search for trace IDs does not return
// that context. FindTraces attaches a holder to the context of the search, FindTraceIDs
// stores the context of the query hooks in it, and FindTraces loads that context.
// TODO: remove the holder when FindTraces is removed.
type queryContextHolder struct {
	ctx context.Context
}

type queryContextHolderKey struct{}

func (k queryContextHolderKey) withHolder(ctx context.Context) context.Context {
	return context.WithValue(ctx, k, &queryContextHolder{})
}

func (k queryContextHolderKey) store(ctx, queryCtx context.Context) {
	if holder, ok := ctx.Value(k).(*queryContextHolder); ok {
		holder.ctx = queryCtx
	}
}

// load returns ctx when the search stored no context.
func (k queryContextHolderKey) load(ctx context.Context) context.Context {
	if holder, ok := ctx.Value(k).(*queryContextHolder); ok && holder.ctx != nil {
		return holder.ctx
	}
	return ctx
}

// skipArchiveLookupKey exists because a search returns only what the primary storage holds,
// so GetTraces must not look in the archive storage for a found trace that a result hook dropped.
// TODO: remove the key when FindTraces is removed.
type skipArchiveLookupKey struct{}

func (k skipArchiveLookupKey) withMarker(ctx context.Context) context.Context {
	return context.WithValue(ctx, k, true)
}

func (k skipArchiveLookupKey) isSet(ctx context.Context) bool {
	return ctx.Value(k) != nil
}

// FindTraces serves the FindTraces call that api_v3 and api_v2 keep for their existing
// clients. It is a function over an interface and not a method of the query service, so that
// a handler can call it through an interface of the query service that has no FindTraces method.
//
// An error ends the stream, also for a consumer that keeps ranging after it.
//
// The traces are loaded after the search for their IDs ends, so the IDs of one search are
// held in memory at once.
//
// Returned iterator behavior:
//   - A trace may be split across several consecutive ptrace.Traces objects, whether or not
//     RawTraces is set. An object without spans is never returned.
//   - The traces are adjusted unless RawTraces is true.
//   - A trace above MaxSpansPerTrace is truncated and has a warning, as GetTraces describes.
func FindTraces(
	ctx context.Context,
	qs traceQuerier,
	query TraceQueryParams,
) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		if DisableFindTracesGate.IsEnabled() {
			yield(nil, ErrFindTracesDisabled)
			return
		}
		// The FindTraces response has no field for a continuation token.
		if query.Pagination != nil {
			yield(nil, tracestore.ErrPaginationUnsupportedByFindTraces)
			return
		}
		searchCtx := queryContextHolderKey{}.withHolder(ctx)
		var traceIDs []tracestore.GetTraceParams
		uniqueTraceIDs := make(map[pcommon.TraceID]struct{})
		for chunk, err := range qs.FindTraceIDs(searchCtx, query) {
			if err != nil {
				yield(nil, err)
				return
			}
			for _, params := range getTraceParamsFromIDs(chunk.Results) {
				// A storage may return a trace ID twice, and GetTraces refuses a repeated ID.
				if _, isRepeated := uniqueTraceIDs[params.TraceID]; isRepeated {
					continue
				}
				uniqueTraceIDs[params.TraceID] = struct{}{}
				traceIDs = append(traceIDs, params)
			}
		}
		if len(traceIDs) == 0 {
			return
		}
		loadCtx := skipArchiveLookupKey{}.withMarker(queryContextHolderKey{}.load(searchCtx))
		params := GetTraceParams{
			TraceIDs:  traceIDs,
			RawTraces: query.RawTraces,
		}
		for traces, err := range UnwrapChunksForLegacyEndpoints(qs.GetTraces(loadCtx, params)) {
			if !yield(traces, err) || err != nil {
				return
			}
		}
	}
}
