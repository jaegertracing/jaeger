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
	// MaxTraceSize is the maximum number of spans allowed per trace. A value of 0 (default) means unlimited.
	// If a trace has more spans than this limit, it will be truncated and a warning will be added.
	MaxTraceSize int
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
	getTracesIter := qs.interceptTraceResults(ctx, qs.traceReader.GetTraces(ctx, params.TraceIDs...))
	return func(yield func([]ptrace.Traces, error) bool) {
		foundTraceIDs, proceed := qs.receiveTraces(
			getTracesIter, yield, params.RawTraces,
			canStopReaderAtMaxTraceSize(params.TraceIDs),
		)
		if proceed && qs.options.ArchiveTraceReader != nil {
			var missingTraceIDs []tracestore.GetTraceParams
			for _, id := range params.TraceIDs {
				if _, found := foundTraceIDs[id.TraceID]; !found {
					missingTraceIDs = append(missingTraceIDs, id)
				}
			}
			if len(missingTraceIDs) > 0 {
				getArchiveTracesIter := qs.interceptTraceResults(
					ctx, qs.options.ArchiveTraceReader.GetTraces(ctx, missingTraceIDs...),
				)
				qs.receiveTraces(
					getArchiveTracesIter, yield, params.RawTraces,
					canStopReaderAtMaxTraceSize(missingTraceIDs),
				)
			}
		}
	}
}

// canStopReaderAtMaxTraceSize reports whether a reader that was asked for traceIDs can be
// stopped as soon as a trace exceeds MaxTraceSize. A reader that was asked for several
// trace IDs cannot, because stopping it drops the traces after the truncated one.
func canStopReaderAtMaxTraceSize(traceIDs []tracestore.GetTraceParams) bool {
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
		spans := qs.traceReader.FindSpans(ctx, readerQuery)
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

// FindTraces searches for traces matching the query parameters.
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
func (qs QueryService) FindTraces(
	ctx context.Context,
	query TraceQueryParams,
) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		// The FindTraces response has no field for a continuation token (RFC 0014 §4).
		if query.Pagination != nil {
			yield(nil, tracestore.ErrPaginationUnsupportedByFindTraces)
			return
		}
		ctx, readerQuery, err := qs.prepareSearchQuery(ctx, query)
		if err != nil {
			yield(nil, err)
			return
		}
		tracesIter := qs.interceptTraceResults(ctx, qs.traceReader.FindTraces(ctx, readerQuery))
		qs.receiveTraces(tracesIter, yield, query.RawTraces, false)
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

// SearchWithoutServiceName reports whether the trace reader accepts a search that omits the
// service name and reads it as "any service" (RFC 0013 §3.3).
func (qs QueryService) SearchWithoutServiceName(ctx context.Context) (bool, error) {
	caps, err := qs.SearchCapabilities(ctx)
	if err != nil {
		return false, err
	}
	return caps.WithoutServiceName, nil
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
	caps := qs.readerSearchCapabilitiesOrDefault(ctx)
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
	caps := qs.readerSearchCapabilitiesOrDefault(ctx)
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
// and no span search.
func (qs QueryService) readerSearchCapabilitiesOrDefault(ctx context.Context) tracestore.SearchCapabilities {
	caps, err := qs.SearchCapabilities(ctx)
	if err != nil {
		caps = tracestore.SearchCapabilities{}
	}
	return caps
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
	if withoutServiceName, err := qs.SearchWithoutServiceName(ctx); err != nil || !withoutServiceName {
		return ErrServiceNameRequired
	}
	return nil
}

// FindTraceSummaries searches for traces matching the query and returns an iterator
// of lightweight summary information. It calls the trace reader's FindTraceSummaries;
// readers that cannot compute summaries natively yield errors.ErrUnsupported (wrapped
// with %w) as the first error, in which case FindTraceSummaries transparently falls
// back to FindTraces and computes summaries from the full trace data. A refusal that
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
		for chunk, err := range qs.traceReader.FindTraceSummaries(ctx, readerQuery) {
			if err != nil {
				if errors.Is(err, errors.ErrUnsupported) && tracestore.ErrorReason(err) == "" {
					if readerQuery.Pagination != nil {
						qs.summarizeTraceIDPages(ctx, readerQuery, yield)
						return
					}
					// Fall back to FindTraces + aggregation. The fallback loads whole traces, so
					// the interceptors get the same say over them as on a FindTraces search; the
					// summaries computed from them carry no spans and have no hook of their own.
					traces := qs.interceptTraceResults(ctx, qs.traceReader.FindTraces(ctx, readerQuery))
					for b, e := range computeSummaries(traces, qs.adjuster) {
						// FindTraces does not return pagination metadata, so fallback results cannot
						// supply a next-page token.
						result := PageChunk[[]tracestore.TraceSummary]{
							Results:       b,
							NextPageToken: "",
						}
						if !yield(result, e) {
							return
						}
					}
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

// summarizeTraceIDPages is the FindTraceSummaries fallback for a paginated query. A reader's
// FindTraces has no field for a page token and the query service refuses to paginate it, so the
// fallback pages through FindTraceIDs instead, loads each page's traces with GetTraces, and
// passes the page token through unchanged. The loaded traces go through the interceptors as
// they do on the unpaginated fallback, with one interceptor chain for the whole stream so that
// the context OnTraceResult returns carries from one chunk of trace IDs to the next.
func (qs QueryService) summarizeTraceIDPages(
	ctx context.Context,
	query tracestore.TraceQueryParams,
	yield func(PageChunk[[]tracestore.TraceSummary], error) bool,
) {
	var intercept func([]ptrace.Traces) ([]ptrace.Traces, error)
	if len(qs.options.Interceptors) > 0 {
		intercept = qs.traceResultInterceptor(ctx)
	}
	for ids, err := range qs.traceReader.FindTraceIDs(ctx, query) {
		if err != nil {
			yield(PageChunk[[]tracestore.TraceSummary]{}, err)
			return
		}
		// Each batch computeSummaries yields is its own chunk, as on the unpaginated fallback,
		// so a page of summaries never travels as one message; the token rides on the last.
		page := PageChunk[[]tracestore.TraceSummary]{NextPageToken: string(ids.NextPageToken)}
		if len(ids.Results) > 0 {
			params := make([]tracestore.GetTraceParams, len(ids.Results))
			for i, id := range ids.Results {
				params[i] = tracestore.GetTraceParams(id)
			}
			traces := qs.traceReader.GetTraces(ctx, params...)
			if intercept != nil {
				traces = interceptBatches(traces, intercept)
			}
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
		}
		if !yield(page, nil) {
			return
		}
	}
}

// ArchiveTrace archives a trace specified by the given query parameters.
// If the ArchiveTraceWriter is not configured, it returns
// an error indicating that there is no archive span storage available.
func (qs QueryService) ArchiveTrace(ctx context.Context, query tracestore.GetTraceParams) error {
	if qs.options.ArchiveTraceWriter == nil {
		return errNoArchiveSpanStorage
	}
	// Use the primary reader only, to avoid a readArchive->archive cycle.
	//
	// Archiving must store the trace as it is, so the result interceptors do not shape what is
	// written: a hook that redacts would otherwise redact the archived copy. They still decide
	// whether this caller may archive it at all, because archiving is a read of the trace on the
	// caller's behalf. Each hook is shown a copy of every chunk, in the same chain GetTraces would
	// run, and the trace is refused if any hook returns an error or withholds any part of it. The
	// whole trace is read before anything is written, so that a refusal on a later chunk leaves
	// nothing in the archive.
	var intercept func([]ptrace.Traces) ([]ptrace.Traces, error)
	if len(qs.options.Interceptors) > 0 {
		intercept = qs.traceResultInterceptor(ctx)
	}
	var toArchive []ptrace.Traces
	for traces, err := range qs.traceReader.GetTraces(ctx, query) {
		if err != nil {
			return err
		}
		if len(traces) == 0 {
			continue
		}
		toArchive = append(toArchive, traces...)
		if intercept == nil {
			continue
		}
		shown := make([]ptrace.Traces, len(traces))
		for i, trace := range traces {
			shown[i] = ptrace.NewTraces()
			trace.CopyTo(shown[i])
		}
		allowed, err := intercept(shown)
		if err != nil {
			return err
		}
		if withholdsSpans(traces, allowed) {
			// A hook withheld the trace, or part of it, from this caller. Answer as GetTraces
			// would for a trace the caller cannot see, so the outcome does not reveal it exists.
			return spanstore.ErrTraceNotFound
		}
	}
	if len(toArchive) == 0 {
		return spanstore.ErrTraceNotFound
	}
	var archiveErr error
	for _, trace := range toArchive {
		if err := qs.options.ArchiveTraceWriter.WriteTraces(ctx, trace); err != nil {
			archiveErr = errors.Join(archiveErr, err)
		}
	}
	return archiveErr
}

// withholdsSpans reports whether allowed is missing any span of original. A span is identified by
// its trace and span ID, so a hook may still change what a span carries, as redaction does, but not
// drop it, whether by returning fewer traces or by emptying or trimming the ones it returns. The
// spans are counted rather than collected into a set, so a span ID that several spans share, as
// Zipkin-style shared client and server spans do, cannot hide the loss of one of them. original is
// never shown to the hooks, so their in-place changes cannot move this baseline.
func withholdsSpans(original, allowed []ptrace.Traces) bool {
	type spanKey struct {
		traceID pcommon.TraceID
		spanID  pcommon.SpanID
	}
	missing := make(map[spanKey]int)
	for _, trace := range original {
		for _, span := range jptrace.SpanIter(trace) {
			missing[spanKey{span.TraceID(), span.SpanID()}]++
		}
	}
	for _, trace := range allowed {
		for _, span := range jptrace.SpanIter(trace) {
			key := spanKey{span.TraceID(), span.SpanID()}
			if missing[key] > 0 {
				missing[key]--
			}
		}
	}
	for _, n := range missing {
		if n > 0 {
			return true
		}
	}
	return false
}

func (qs QueryService) GetDependencies(ctx context.Context, endTs time.Time, lookback time.Duration) ([]model.DependencyLink, error) {
	return qs.dependencyReader.GetDependencies(ctx, depstore.QueryParameters{
		StartTime: endTs.Add(-lookback),
		EndTime:   endTs,
	})
}

func (qs QueryService) receiveTraces(
	seq iter.Seq2[[]ptrace.Traces, error],
	yield func([]ptrace.Traces, error) bool,
	rawTraces bool,
	stopWhenTruncated bool,
) (map[pcommon.TraceID]struct{}, bool) {
	foundTraceIDs := make(map[pcommon.TraceID]struct{})
	proceed := true

	processTraces := func(traces []ptrace.Traces, err error) bool {
		if err != nil {
			proceed = yield(nil, err)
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
		proceed = yield(traces, nil)
		return proceed
	}

	if rawTraces {
		seq(processTraces)
	} else {
		aggregate := jptrace.AggregateTracesWithLimit
		if stopWhenTruncated {
			aggregate = jptrace.AggregateSingleTraceWithLimit
		}
		aggregate(seq, qs.options.MaxTraceSize)(func(trace ptrace.Traces, err error) bool {
			return processTraces([]ptrace.Traces{trace}, err)
		})
	}

	return foundTraceIDs, proceed
}
