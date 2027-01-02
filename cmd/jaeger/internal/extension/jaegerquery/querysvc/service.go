// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/adjuster"
	"github.com/jaegertracing/jaeger/components/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// DefaultSearchDepth bounds a trace search whose caller left SearchDepth unset. It is applied
// here rather than in each API handler, so a gRPC and an HTTP client get the same bound.
const DefaultSearchDepth uint32 = 100

// DefaultPageSize bounds a span search whose caller left the page size unset. A span query has
// no SearchDepth, so the page size is its only bound (RFC 0016 §6), and a Reader never receives
// a query without one. It is applied here for the same reason as DefaultSearchDepth.
const DefaultPageSize uint32 = DefaultSearchDepth

// QueryServiceOptions holds the configuration options for the query service.
type QueryServiceOptions struct {
	// ArchiveTraceReader is used to read archived traces from the storage.
	ArchiveTraceReader tracestore.Reader
	// ArchiveTraceWriter is used to write traces to the archive storage.
	ArchiveTraceWriter tracestore.Writer
	// MaxClockSkewAdjust is the maximum duration by which to adjust a span.
	MaxClockSkewAdjust time.Duration
	// MaxSpansPerTrace is the maximum number of spans allowed per trace. A value of 0 (default) means unlimited.
	// If a trace has more spans than this limit, it will be truncated and a warning will be added.
	MaxSpansPerTrace int
	// Interceptors are the query-interceptor extensions this deployment configured, in the order
	// it named them. The query service invokes their OnTraceQuery around every trace search and their
	// OnTraceResult around every batch of loaded traces. Most deployments configure none.
	Interceptors []queryinterceptor.Interceptor
}

// QueryService provides methods to query data from the storage.
type QueryService struct {
	traceReader      tracestore.Reader
	dependencyReader depstore.Reader
	adjuster         adjuster.Adjuster
	options          QueryServiceOptions
}

// GetTraceParams defines the parameters for retrieving traces using the GetTraces function.
type GetTraceParams struct {
	// TraceIDs is a slice of trace identifiers to fetch.
	TraceIDs []tracestore.GetTraceParams
	// RawTraces indicates whether to retrieve raw traces.
	// If set to false, the traces will be adjusted using QueryServiceOptions.Adjuster.
	RawTraces bool
}

// Pagination asks for one page of a search result and, on continuation, says where the previous
// page stopped (RFC 0014 §4). It is the request as the caller sent it: the query service decides
// what a zero PageSize means, clamps an oversized one, and refuses a PageToken this deployment or
// its backend cannot honor.
type Pagination struct {
	// PageSize bounds the number of results in one page.
	PageSize uint32
	// PageToken continues a previous search. Empty starts a new one.
	PageToken string
}

// SpanQueryParams is a span search as the caller sent it (RFC 0016). toReaderQuery turns it into
// the tracestore.SpanQueryParams the reader receives, so a request and the query storage receives
// are different types and cannot be confused.
type SpanQueryParams struct {
	StartTimeMin time.Time
	StartTimeMax time.Time
	// Filter is the structured query filter (RFC 0005), the only predicate a span search takes.
	Filter  *expression.Call
	OrderBy []tracestore.SpanSortOrder
	// Pagination is the only bound on the result (RFC 0016 §6): a zero PageSize means the default.
	Pagination Pagination
	// Projection lists the columns the caller selected, as references (RFC 0016 §5.2). Sparse
	// spans, the result a reference-only projection shapes, are not implemented yet (RFC 0016
	// §13), so the service refuses a non-empty one rather than serve the statement as if it were
	// not there.
	Projection []expression.Expression
}

// TraceQueryParams is a trace search as the caller sent it. prepareSearchQuery turns it into the
// tracestore.TraceQueryParams the reader is dispatched: it fills in the defaults, finalizes the
// filter, runs the interceptors, and rewrites the query into the shape the reader declared it can
// serve. Keeping the two as separate types is what makes that conversion the one place where the
// request and the dispatched query may differ.
type TraceQueryParams struct {
	ServiceName   string
	OperationName string
	// Attributes must be initialized with pcommon.NewMap() before use.
	Attributes   pcommon.Map
	StartTimeMin time.Time
	StartTimeMax time.Time
	DurationMin  time.Duration
	DurationMax  time.Duration
	// SearchDepth bounds an unpaginated search; zero means DefaultSearchDepth.
	SearchDepth uint32
	// Filter is the structured query filter (RFC 0005). It is mutually exclusive with the
	// predicate fields above; the query service refuses a request that carries both.
	Filter *expression.Call
	// Pagination requests a paginated search (RFC 0014); nil is not a paginated request. It
	// replaces SearchDepth rather than falling back to it.
	Pagination *Pagination
	// RawTraces indicates whether to retrieve raw traces.
	// If set to false, the traces will be adjusted using QueryServiceOptions.Adjuster.
	RawTraces bool
}

// PageChunk carries one streamed chunk of a page without exposing the storage
// API's result container to query-service consumers. NextPageToken is set only on
// the final chunk; an empty token there means no later page, while an empty token
// on an earlier chunk says nothing about pagination.
type PageChunk[T any] struct {
	Results       T
	NextPageToken string
}

func NewQueryService(
	traceReader tracestore.Reader,
	dependencyReader depstore.Reader,
	options QueryServiceOptions,
) *QueryService {
	qsvc := &QueryService{
		traceReader:      traceReader,
		dependencyReader: dependencyReader,
		adjuster: adjuster.Sequence(
			adjuster.StandardAdjusters(options.MaxClockSkewAdjust)...,
		),
		options: options,
	}

	return qsvc
}

// GetTraces retrieves traces with given trace IDs from the primary reader,
// and if any of them are not found it then queries the archive reader.
// The iterator is single-use: once consumed, it cannot be used again.
//
// Returned iterator behavior:
//   - When RawTraces is false (default), each returned ptrace.Traces object contains
//     a complete, aggregated trace. If the underlying storage returns a trace split
//     across multiple consecutive ptrace.Traces chunks (per tracestore.Reader contract),
//     they will be aggregated into a single ptrace.Traces object.
//   - When RawTraces is true, ptrace.Traces chunks are returned as-is from storage
//     without aggregation or adjustment. A single trace may be split across multiple
//     consecutive ptrace.Traces objects.
//   - Archive reader traces (if any) are processed the same way and yielded after
//     all primary reader traces.
func (qs QueryService) GetTraces(
	ctx context.Context,
	params GetTraceParams,
) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		qs.loadTraces(ctx, params, func(traces []ptrace.Traces, _ bool, err error) bool {
			return yield(traces, err)
		})
	}
}

// TraceResult is one aggregated trace returned by GetAggregatedTraces.
type TraceResult struct {
	Trace ptrace.Traces
	// Truncated is true if the trace had more than MaxSpansPerTrace spans and only the first
	// MaxSpansPerTrace spans were returned. The trace also carries the truncation warning
	// on its first span, as it does when returned by GetTraces.
	Truncated bool
}

// GetAggregatedTraces is GetTraces with RawTraces set to false, for a caller that needs to
// know whether MaxSpansPerTrace truncated a trace without searching its spans for the warning.
// Each result holds one complete, adjusted trace.
// The iterator is single-use: once consumed, it cannot be used again.
func (qs QueryService) GetAggregatedTraces(
	ctx context.Context,
	traceIDs ...tracestore.GetTraceParams,
) iter.Seq2[TraceResult, error] {
	return func(yield func(TraceResult, error) bool) {
		params := GetTraceParams{TraceIDs: traceIDs}
		qs.loadTraces(ctx, params, func(traces []ptrace.Traces, truncated bool, err error) bool {
			if err != nil {
				return yield(TraceResult{}, err)
			}
			// Without RawTraces, receiveTraces yields one aggregated trace at a time.
			return yield(TraceResult{Trace: traces[0], Truncated: truncated}, nil)
		})
	}
}

// loadTraces implements GetTraces and GetAggregatedTraces. The truncated argument of yield
// is meaningful only when params.RawTraces is false.
func (qs QueryService) loadTraces(
	ctx context.Context,
	params GetTraceParams,
	yield func(traces []ptrace.Traces, truncated bool, err error) bool,
) {
	getTracesIter := qs.interceptTraceResults(ctx, stopWhenDone(ctx, qs.traceReader.GetTraces(ctx, params.TraceIDs...)))
	foundTraceIDs, proceed := qs.receiveTraces(
		getTracesIter, yield, params.RawTraces,
		canStopReaderAtMaxSpansPerTrace(params.TraceIDs),
	)
	if proceed && qs.options.ArchiveTraceReader != nil && !(skipArchiveLookupKey{}).isSet(ctx) {
		var missingTraceIDs []tracestore.GetTraceParams
		for _, id := range params.TraceIDs {
			if _, found := foundTraceIDs[id.TraceID]; !found {
				missingTraceIDs = append(missingTraceIDs, id)
			}
		}
		if len(missingTraceIDs) > 0 {
			getArchiveTracesIter := qs.interceptTraceResults(
				ctx, stopWhenDone(ctx, qs.options.ArchiveTraceReader.GetTraces(ctx, missingTraceIDs...)),
			)
			qs.receiveTraces(
				getArchiveTracesIter, yield, params.RawTraces,
				canStopReaderAtMaxSpansPerTrace(missingTraceIDs),
			)
		}
	}
}

// canStopReaderAtMaxSpansPerTrace reports whether a reader that was asked for traceIDs can be
// stopped as soon as a trace exceeds MaxSpansPerTrace. A reader that was asked for several
// trace IDs cannot, because stopping it drops the traces after the truncated one.
func canStopReaderAtMaxSpansPerTrace(traceIDs []tracestore.GetTraceParams) bool {
	return len(traceIDs) == 1
}

func (qs QueryService) GetServices(ctx context.Context) ([]string, error) {
	services, err := qs.traceReader.GetServices(ctx)
	if services == nil {
		services = []string{}
	}
	return services, err
}

func (qs QueryService) GetOperations(
	ctx context.Context,
	query tracestore.OperationQueryParams,
) ([]tracestore.Operation, error) {
	return qs.traceReader.GetOperations(ctx, query)
}

// FindSpans searches for spans matching the query parameters.
// The iterator is single-use: once consumed, it cannot be used again.
func (qs QueryService) FindSpans(
	ctx context.Context,
	query SpanQueryParams,
) iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	return func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
		ctx, readerQuery, err := qs.prepareSpanSearchQuery(ctx, query)
		if err != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, err)
			return
		}
		spans := stopWhenDone(ctx, qs.traceReader.FindSpans(ctx, readerQuery))
		spansIter := qs.interceptSpanResults(ctx, spans)
		if PaginationGate.IsEnabled() {
			spansIter(yield)
			return
		}
		// With the gate disabled, the next request would refuse the token, so none is returned.
		for chunk, err := range spansIter {
			chunk.NextPageToken = ""
			if !yield(chunk, err) {
				return
			}
		}
	}
}

// SearchCapabilities reports what the trace reader declares it can search (ADR-013). The
// reader is asked every time rather than once, because a remote backend answers for itself and
// may not have been reachable when jaeger-query started; a reader for which that costs a round
// trip caches its own answer.
//
// A reader that cannot say returns an error wrapping errors.ErrUnsupported, which callers read
// as the least capable backend.
//
// Paginated is reported as false while PaginationGate is disabled, whatever the reader declares.
// The gate refuses every continuation token, and a client that was told the search pages would
// take a full page without a token for the last one.
func (qs QueryService) SearchCapabilities(ctx context.Context) (tracestore.SearchCapabilities, error) {
	caps, err := qs.traceReader.SearchCapabilities(ctx)
	if !PaginationGate.IsEnabled() {
		caps.Paginated = false
	}
	return caps, err
}

// prepareSearchQuery settles a search before it is dispatched: it refuses a request this
// deployment does not accept, gives the configured query interceptors their say, and returns the
// query to dispatch in the shape the backend understands, along with the context to dispatch it
// with. One place decides, so that every caller gets the same answer instead of each backend's
// own (ADR-013). It is also the one place where the caller's request becomes the reader's query:
// the request is left as sent, and every default, clamp and rewrite lands on the returned value.
//
// The interceptors run after the caller's request is validated and before the backend's
// capabilities are consulted. So an interceptor is never shown a request jaeger-query was going
// to refuse anyway, and a predicate an interceptor adds is held to the same capability check as
// one the caller sent.
func (qs QueryService) prepareSearchQuery(
	ctx context.Context,
	request TraceQueryParams,
) (context.Context, tracestore.TraceQueryParams, error) {
	query, err := request.toReaderQuery()
	if err != nil {
		return ctx, query, err
	}
	if query.Filter != nil {
		// None of these refusals depends on the backend, so they come before the capability call
		// rather than after it.
		if err := query.EnsureFilterStandsAlone(); err != nil {
			return ctx, query, err
		}
		// Decoding a filter validates nothing, so it is finalized — validated and normalized —
		// here, on behalf of every API layer above (RFC 0005 §7).
		finalized, err := tracestore.FinalizeFilter(query.Filter)
		if err != nil {
			return ctx, query, fmt.Errorf("%w: %w", tracestore.ErrFilterInvalid, err)
		}
		query.Filter = finalized
	}
	if len(qs.options.Interceptors) > 0 {
		ctx, query, err = qs.onTraceQuery(ctx, query)
		if err != nil {
			return ctx, query, err
		}
	}
	if query.Filter == nil && query.Pagination == nil {
		return ctx, query, qs.checkServiceName(ctx, query)
	}
	caps, err := qs.readerSearchCapabilitiesOrDefault(ctx)
	if err != nil {
		return ctx, query, err
	}
	// The filter is settled before the service name is checked, because a filter can name the
	// service itself and rewriting it is what moves that into ServiceName.
	query, err = queryToReaderCapabilities(query, caps)
	if err != nil {
		return ctx, query, err
	}
	if query.ServiceName == "" && !caps.WithoutServiceName {
		return ctx, query, ErrServiceNameRequired
	}
	return ctx, query, nil
}

// prepareSpanSearchQuery is prepareSearchQuery for a span search (RFC 0016 §4.6): it refuses a
// request this deployment or its backend does not accept, gives the configured query interceptors
// their say, and returns the query to dispatch along with the context to dispatch it with. A span
// query has one shape, so there is no legacy rewrite and no service-name rule. The API handlers
// only translate their wire shape into the request; what a query must satisfy is decided here,
// once (the same reasoning as toReaderQuery, for the one field a span query's envelope has).
//
// The capabilities are read once. The projection refusal, the caller's filter validation and the
// span-search refusal come before the interceptors, so an interceptor is never shown a request
// this deployment or its backend refuses outright; the filter capability check comes after them, so a predicate an
// interceptor adds is held to the same check as one the caller sent.
func (qs QueryService) prepareSpanSearchQuery(
	ctx context.Context,
	request SpanQueryParams,
) (context.Context, tracestore.SpanQueryParams, error) {
	query, err := request.toReaderQuery()
	if err != nil {
		return ctx, query, err
	}
	if len(request.Projection) > 0 {
		return ctx, query, ErrProjectionUnsupported
	}
	// A search over the time range alone carries no filter and is the base case of a span query
	// (RFC 0016 §5.1), so finalization applies only when the caller sent one. It does not depend
	// on the backend, so it comes before the capability call rather than after it.
	if query.Filter != nil {
		finalized, err := tracestore.FinalizeFilter(query.Filter)
		if err != nil {
			return ctx, query, fmt.Errorf("%w: %w", tracestore.ErrFilterInvalid, err)
		}
		query.Filter = finalized
	}
	caps, err := qs.readerSearchCapabilitiesOrDefault(ctx)
	if err != nil {
		return ctx, query, err
	}
	if !caps.SpanSearch {
		return ctx, query, ErrSpanSearchUnsupported
	}
	if len(qs.options.Interceptors) > 0 {
		var err error
		ctx, query, err = qs.onSpanQuery(ctx, query)
		if err != nil {
			return ctx, query, err
		}
	}
	if err := ensureSpanFilterSupported(caps, query.Filter); err != nil {
		return ctx, query, err
	}
	if err := caps.ValidateSpanSorting(query.OrderBy); err != nil {
		return ctx, query, err
	}
	if err := ensureSpanPaginationSupported(caps, query.Pagination); err != nil {
		return ctx, query, err
	}
	return ctx, query, nil
}

// ensureSpanPaginationSupported is RFC 0014 §6.2 for a span search. A reader that cannot paginate
// still serves one page bounded by PageSize, since a span query has no other bound to fold it
// into, but it cannot have minted a PageToken, so a query carrying one is refused rather than
// restarted as a new search.
func ensureSpanPaginationSupported(caps tracestore.SearchCapabilities, pagination tracestore.Pagination) error {
	if pagination.PageToken != "" && !caps.Paginated {
		return tracestore.ErrPaginationUnsupported
	}
	return nil
}

// readerSearchCapabilitiesOrDefault reads what the reader declares. A reader that cannot report
// its capabilities reads as the least capable one, which serves only the legacy predicate fields
// and no span search. When the request ended before the reader answered, the error of ctx is
// returned instead, because the default would refuse a query that the backend may support.
func (qs QueryService) readerSearchCapabilitiesOrDefault(ctx context.Context) (tracestore.SearchCapabilities, error) {
	caps, err := qs.SearchCapabilities(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tracestore.SearchCapabilities{}, ctxErr
		}
		return tracestore.SearchCapabilities{}, nil
	}
	return caps, nil
}

// ensureSpanFilterSupported refuses a filter the reader did not declare it can evaluate. A span
// query has no legacy shape to rewrite an unsupported filter into, so a reader that declared no
// filter support at all refuses every filter rather than receiving it unchecked.
func ensureSpanFilterSupported(caps tracestore.SearchCapabilities, filter *expression.Call) error {
	if filter == nil {
		return nil
	}
	if caps.Filter.IsEmpty() {
		return fmt.Errorf("%w: this storage backend evaluates no filter", tracestore.ErrFilterUnsupported)
	}
	return caps.Filter.EnsureSupported(filter)
}

func (qs QueryService) checkServiceName(ctx context.Context, query tracestore.TraceQueryParams) error {
	if query.ServiceName != "" {
		return nil
	}
	caps, err := qs.readerSearchCapabilitiesOrDefault(ctx)
	if err != nil {
		return err
	}
	if !caps.WithoutServiceName {
		return ErrServiceNameRequired
	}
	return nil
}

// FindTraceSummaries searches for traces matching the query and returns an iterator
// of lightweight summary information. It calls the trace reader's FindTraceSummaries;
// readers that cannot compute summaries natively yield errors.ErrUnsupported (wrapped
// with %w) as the first error, in which case FindTraceSummaries transparently falls
// back to loading whole traces and computing summaries from them. A refusal that
// carries a tracestore.ErrorReason also matches errors.ErrUnsupported when the backend
// lacks a capability the query needs, but it names a problem with the query, which the
// fallback would only hit again, so it is returned to the caller instead.
//
// The iterator is single-use: once consumed, it cannot be used again.
func (qs QueryService) FindTraceSummaries(
	ctx context.Context,
	query TraceQueryParams,
) iter.Seq2[PageChunk[[]tracestore.TraceSummary], error] {
	return func(yield func(PageChunk[[]tracestore.TraceSummary], error) bool) {
		ctx, readerQuery, err := qs.prepareSearchQuery(ctx, query)
		if err != nil {
			yield(PageChunk[[]tracestore.TraceSummary]{}, err)
			return
		}
		for chunk, err := range stopWhenDone(ctx, qs.traceReader.FindTraceSummaries(ctx, readerQuery)) {
			if err != nil {
				if errors.Is(err, errors.ErrUnsupported) && tracestore.ErrorReason(err) == "" {
					qs.computeSummariesFromFullTraces(ctx, readerQuery, yield)
					return
				}
				yield(PageChunk[[]tracestore.TraceSummary]{}, err)
				return
			}
			result := PageChunk[[]tracestore.TraceSummary]{
				Results:       chunk.Results,
				NextPageToken: string(chunk.NextPageToken),
			}
			if !yield(result, nil) {
				return
			}
		}
	}
}

// FindTraceIDs searches for traces matching the query and returns their IDs.
// The iterator is single-use: once consumed, it cannot be used again.
func (qs QueryService) FindTraceIDs(
	ctx context.Context,
	query TraceQueryParams,
) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
	return func(yield func(PageChunk[[]tracestore.FoundTraceID], error) bool) {
		preparedCtx, readerQuery, err := qs.prepareSearchQuery(ctx, query)
		if err != nil {
			yield(PageChunk[[]tracestore.FoundTraceID]{}, err)
			return
		}
		queryContextHolderKey{}.store(ctx, preparedCtx)
		qs.dispatchTraceIDSearch(preparedCtx, readerQuery)(yield)
	}
}

// dispatchTraceIDSearch is the one place that searches the reader for trace IDs, so that
// FindTraceIDs and the fallback of FindTraceSummaries return the same pages.
func (qs QueryService) dispatchTraceIDSearch(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) iter.Seq2[PageChunk[[]tracestore.FoundTraceID], error] {
	return func(yield func(PageChunk[[]tracestore.FoundTraceID], error) bool) {
		for chunk, err := range stopWhenDone(ctx, qs.traceReader.FindTraceIDs(ctx, query)) {
			result := PageChunk[[]tracestore.FoundTraceID]{
				Results:       chunk.Results,
				NextPageToken: string(chunk.NextPageToken),
			}
			if !yield(result, err) {
				return
			}
		}
	}
}

func (qs QueryService) computeSummariesFromFullTraces(
	ctx context.Context,
	query tracestore.TraceQueryParams,
	yield func(PageChunk[[]tracestore.TraceSummary], error) bool,
) {
	intercept := qs.traceResultInterceptor(ctx)
	for ids, err := range qs.dispatchTraceIDSearch(ctx, query) {
		if err != nil {
			yield(PageChunk[[]tracestore.TraceSummary]{}, err)
			return
		}
		// Each batch of summaries is its own chunk, so that a page of summaries never travels
		// as one message, and the page token goes on the last chunk.
		page := PageChunk[[]tracestore.TraceSummary]{NextPageToken: ids.NextPageToken}
		traces := qs.loadTracesByIDs(ctx, ids.Results, intercept)
		for batch, err := range computeSummaries(traces, qs.adjuster) {
			if err != nil {
				yield(PageChunk[[]tracestore.TraceSummary]{}, err)
				return
			}
			if page.Results != nil && !yield(PageChunk[[]tracestore.TraceSummary]{Results: page.Results}, nil) {
				return
			}
			page.Results = batch
		}
		if !yield(page, nil) {
			return
		}
	}
}

func (qs QueryService) loadTracesByIDs(
	ctx context.Context,
	ids []tracestore.FoundTraceID,
	intercept func([]ptrace.Traces) ([]ptrace.Traces, error),
) iter.Seq2[[]ptrace.Traces, error] {
	if len(ids) == 0 {
		return func(func([]ptrace.Traces, error) bool) {}
	}
	return interceptBatches(stopWhenDone(ctx, qs.traceReader.GetTraces(ctx, getTraceParamsFromIDs(ids)...)), intercept)
}

func getTraceParamsFromIDs(ids []tracestore.FoundTraceID) []tracestore.GetTraceParams {
	params := make([]tracestore.GetTraceParams, len(ids))
	for i, id := range ids {
		params[i] = tracestore.GetTraceParams(id)
	}
	return params
}

// ArchiveTrace archives a trace specified by the given query parameters.
// If the ArchiveTraceWriter is not configured, it returns
// an error indicating that there is no archive span storage available.
func (qs QueryService) ArchiveTrace(ctx context.Context, query tracestore.GetTraceParams) error {
	if qs.options.ArchiveTraceWriter == nil {
		return errNoArchiveSpanStorage
	}
	// use primary reader only to avoid readArchive->archive cycle
	getTracesIter := stopWhenDone(ctx, qs.traceReader.GetTraces(ctx, query))
	var (
		found      bool
		archiveErr error
	)
	getTracesIter(func(traces []ptrace.Traces, err error) bool {
		if err != nil {
			archiveErr = err
			return false
		}
		for _, trace := range traces {
			found = true
			err = qs.options.ArchiveTraceWriter.WriteTraces(ctx, trace)
			if err != nil {
				archiveErr = errors.Join(archiveErr, err)
			}
		}
		return true
	})
	if archiveErr == nil && !found {
		return spanstore.ErrTraceNotFound
	}
	return archiveErr
}

func (qs QueryService) GetDependencies(ctx context.Context, endTs time.Time, lookback time.Duration) ([]model.DependencyLink, error) {
	return qs.dependencyReader.GetDependencies(ctx, depstore.QueryParameters{
		StartTime: endTs.Add(-lookback),
		EndTime:   endTs,
	})
}

func (qs QueryService) receiveTraces(
	seq iter.Seq2[[]ptrace.Traces, error],
	yield func(traces []ptrace.Traces, truncated bool, err error) bool,
	rawTraces bool,
	stopWhenTruncated bool,
) (map[pcommon.TraceID]struct{}, bool) {
	foundTraceIDs := make(map[pcommon.TraceID]struct{})
	proceed := true

	processTraces := func(traces []ptrace.Traces, truncated bool, err error) bool {
		if err != nil {
			proceed = yield(nil, false, err)
			// A context error ends the stream: the archive is not read, and returning false
			// stops the aggregator from flushing the trace it has buffered.
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				proceed = false
			}
			return proceed
		}
		for _, trace := range traces {
			if !rawTraces {
				qs.adjuster.Adjust(trace)
			}
			jptrace.SpanIter(trace)(func(_ jptrace.SpanIterPos, span ptrace.Span) bool {
				foundTraceIDs[span.TraceID()] = struct{}{}
				return true
			})
		}
		proceed = yield(traces, truncated, nil)
		return proceed
	}

	if rawTraces {
		seq(func(traces []ptrace.Traces, err error) bool {
			return processTraces(traces, false, err)
		})
	} else {
		jptrace.AggregateTracesWithTruncation(seq, qs.options.MaxSpansPerTrace, stopWhenTruncated)(
			func(trace jptrace.AggregatedTrace, err error) bool {
				return processTraces([]ptrace.Traces{trace.Trace}, trace.Truncated, err)
			})
	}

	return foundTraceIDs, proceed
}

// stopWhenDone exists so that the query service stops processing the results of a reader
// that ignores the context: once ctx is done, seq is not started or is not asked for more,
// and the returned sequence ends with the context's error. A reader that blocks without
// yielding is not interrupted. A sequence that ends by itself is not checked, because an
// error there would only replace a complete response.
func stopWhenDone[T any](ctx context.Context, seq iter.Seq2[T, error]) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		ctxErr := ctx.Err()
		if ctxErr == nil {
			for v, err := range seq {
				if ctxErr = ctx.Err(); ctxErr != nil {
					break
				}
				if !yield(v, err) {
					return
				}
				if ctxErr = ctx.Err(); ctxErr != nil {
					break
				}
			}
		}
		if ctxErr != nil {
			var zero T
			yield(zero, ctxErr)
		}
	}
}
