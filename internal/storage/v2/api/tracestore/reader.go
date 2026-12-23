// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
)

// Reader finds and loads traces and other data from storage.
//
// Ownership of returned traces: the caller owns every ptrace.Traces a Reader
// yields and may modify it in place — query-time adjusters do, and so does any
// query-interceptor extension that rewrites spans on the return path. An
// implementation that keeps its own copy of the data (an in-memory backend, or
// any backend with a read cache) MUST therefore yield a deep copy rather than a
// reference to what it holds, or a single reader will corrupt the stored trace
// for every later one.
type Reader interface {
	// GetTraces returns an iterator that retrieves all traces with given IDs.
	// The iterator is single-use: once consumed, it cannot be used again.
	//
	// Chunking requirements:
	// - A single ptrace.Traces chunk MUST NOT contain spans from multiple traces.
	// - Large traces MAY be split across multiple, *consecutive* ptrace.Traces chunks.
	// - Each returned ptrace.Traces object MUST NOT be empty.
	//
	// Edge cases:
	// - If no spans are found for any given trace ID, the ID is ignored.
	// - If none of the trace IDs are found in the storage, an empty iterator is returned.
	// - If an error is encountered, the iterator returns the error and stops.
	GetTraces(ctx context.Context, traceIDs ...GetTraceParams) iter.Seq2[[]ptrace.Traces, error]

	// GetServices returns all service names known to the backend from spans
	// within its retention period.
	GetServices(ctx context.Context) ([]string, error)

	// GetOperations returns all operation names for a given service
	// known to the backend from spans within its retention period.
	GetOperations(ctx context.Context, query OperationQueryParams) ([]Operation, error)

	// FindSpans returns an iterator over pages of spans matching the query.
	//
	// Unlike FindTraces, a yielded ptrace.Traces may hold spans from many traces:
	// the result is a set of spans, not a set of traces. Spans are returned as
	// stored, with no query-time adjustment (RFC 0016 §7).
	//
	// A reader that cannot serve span queries yields errors.ErrUnsupported (wrapped
	// with %w) as the first error before any page; such readers embed
	// UnsupportedSpanSearch.
	FindSpans(ctx context.Context, query SpanQueryParams) iter.Seq2[PageChunk[ptrace.Traces], error]

	// FindTraces returns an iterator that retrieves traces matching query parameters.
	// The iterator is single-use: once consumed, it cannot be used again.
	//
	// The chunking rules is the same as for GetTraces.
	//
	// If no matching traces are found, the function returns an empty iterator.
	// If an error is encountered, the iterator returns the error and stops.
	//
	// There's currently an implementation-dependent ambiguity whether all query filters
	// (such as multiple tags) must apply to the same span within a trace, or can be satisfied
	// by different spans.
	FindTraces(ctx context.Context, query TraceQueryParams) iter.Seq2[[]ptrace.Traces, error]

	// FindTraceIDs returns an iterator that retrieves IDs of traces matching query parameters.
	// The iterator is single-use: once consumed, it cannot be used again.
	//
	// If no matching traces are found, the function returns an empty iterator.
	// If an error is encountered, the iterator returns the error and stops.
	//
	// This function behaves identically to FindTraces, except that it returns only the list
	// of matching trace IDs. This is useful in some contexts, such as batch jobs, where a
	// large list of trace IDs may be queried first and then the full traces are loaded
	// in batches.
	FindTraceIDs(ctx context.Context, query TraceQueryParams) iter.Seq2[PageChunk[[]FoundTraceID], error]

	// FindTraceSummaries returns an iterator over lightweight summaries of the traces
	// matching the query parameters (the metadata shown in search-result lists). The
	// iterator is single-use: once consumed, it cannot be used again.
	//
	// Backends that can compute summaries natively (e.g. via a storage-side aggregation)
	// should do so. Backends that cannot must yield errors.ErrUnsupported (wrapped with
	// %w) as the first error, before any batch; the caller then falls back to FindTraces
	// plus client-side aggregation. Such backends can embed UnsupportedTraceSummaries to
	// get this behavior for free.
	//
	// The iterator streams result batches; each yielded batch may contain one or more
	// summaries, and implementations may yield incrementally rather than buffering all
	// results first.
	FindTraceSummaries(ctx context.Context, query TraceQueryParams) iter.Seq2[PageChunk[[]TraceSummary], error]

	// SearchCapabilities reports how this reader's search methods behave; see
	// SearchCapabilities for what it describes.
	//
	// A reader that cannot determine its own — one whose backend sits behind an API that
	// cannot be asked — returns errors.ErrUnsupported (wrapped with %w) rather than a
	// value a caller might trust.
	//
	// A Reader that wraps another must forward the call, or it reports the wrapper's
	// capabilities instead of the backend's.
	SearchCapabilities(ctx context.Context) (SearchCapabilities, error)
}

// GetTraceParams contains single-trace parameters for a GetTraces request.
// Some storage backends (e.g. Tempo) perform GetTraces much more efficiently
// if they know the approximate time range of the trace.
//
// GetTraces returns the whole trace. Start and End are hints and not search conditions:
// the caller states that every span of the trace started at or after Start and at or
// before End, and a Reader may use them to skip the storage that holds no span in that
// interval. An instant that is not set gives no hint on its side (RFC 0027 §3.8).
type GetTraceParams struct {
	// TraceID is the ID of the trace to retrieve. Required.
	TraceID pcommon.TraceID
	// Start of the time interval to search for trace ID. Optional.
	Start time.Time
	// End of the time interval to search for trace ID. Optional.
	End time.Time
}

// MaxSearchDepth is the largest SearchDepth the query API and the gRPC storage
// client accept. It matches ClickHouse's default MaxSearchDepth (10000): a
// search window, not an int32 bound. 0 is valid and means "backend default" on
// several stores.
const MaxSearchDepth uint32 = 10000

// PageChunk carries one streamed chunk of a page. A page may span several chunks
// to satisfy transport message limits without changing the page boundary.
// NextPageToken is set only on the final chunk: an empty token there means
// no later page, while an empty token on an earlier chunk says nothing about pagination.
type PageChunk[T any] struct {
	Results       T
	NextPageToken PageToken
}

// SpanQueryParams contains query parameters to find spans. For a more detailed
// definition of each field in this message, refer to `SpanQueryParameters` in `jaeger.api_v3`
// (https://github.com/jaegertracing/jaeger-idl/blob/main/proto/api_v3/query_service.proto).
type SpanQueryParams struct {
	// A Reader must treat StartTimeMin and StartTimeMax as the half-open time range
	// [StartTimeMin, StartTimeMax) and must compare it with the start timestamp of a span.
	// A Reader that stores the timestamp in a coarser unit rounds StartTimeMax up to that
	// unit (RFC 0027 §3.2, §3.3, §3.6).
	StartTimeMin time.Time
	StartTimeMax time.Time
	Filter       *expression.Call // RFC 0005
	OrderBy      []SpanSortOrder
	// Pagination is the only bound on the result, since a span query has no SearchDepth
	// (RFC 0016 §6), so PageSize is always set: the query service fills in a default when the
	// caller left it unset. A Reader whose SearchCapabilities.Paginated is false still receives
	// PageSize as that bound but never a PageToken, which the query service refuses on its
	// behalf before dispatching (RFC 0014 §6.2).
	Pagination Pagination
}

// UnsupportedSpanSearch provides a Reader.FindSpans implementation for backends that
// cannot serve span queries. It yields errors.ErrUnsupported as its first (and only)
// error, before any page. Embed it in a Reader to opt into that behavior without
// writing the method by hand; pair it with a SearchCapabilities.SpanSearch of false
// so the query service refuses the query before dispatch (RFC 0016 §4.5).
type UnsupportedSpanSearch struct{}

func (UnsupportedSpanSearch) FindSpans(context.Context, SpanQueryParams) iter.Seq2[PageChunk[ptrace.Traces], error] {
	return func(yield func(PageChunk[ptrace.Traces], error) bool) {
		yield(PageChunk[ptrace.Traces]{}, fmt.Errorf("this storage backend does not support span search: %w", errors.ErrUnsupported))
	}
}

// TraceQueryParams contains query parameters to find traces. For a detailed
// definition of each field in this message, refer to `TraceQueryParameters` in `jaeger.api_v3`
// (https://github.com/jaegertracing/jaeger-idl/blob/main/proto/api_v3/query_service.proto).
type TraceQueryParams struct {
	ServiceName   string
	OperationName string
	// Attributes must initialized with pcommon.NewMap() before use.
	Attributes pcommon.Map
	// A Reader must treat StartTimeMin and StartTimeMax as the half-open time range
	// [StartTimeMin, StartTimeMax). A trace matches only through a span whose start timestamp
	// is in the range, and a Reader that tests all conditions on one span must test the range
	// on that span (RFC 0027 §3.2, §3.3).
	StartTimeMin time.Time
	StartTimeMax time.Time
	DurationMin  time.Duration
	DurationMax  time.Duration
	SearchDepth  uint32
	// Filter is the structured query filter (RFC 0005): a boolean-valued Call over
	// level-qualified attributes and built-in fields. It is mutually exclusive with the
	// predicate fields above — ServiceName, OperationName, Attributes and the duration
	// bounds — so a reader sees one filtering model, not a mix of the two. A reader only
	// receives a Filter whose levels and operators its SearchCapabilities declare; for any
	// other reader the query service expresses the filter in the legacy fields instead, or
	// refuses the query.
	Filter *expression.Call
	// Pagination requests a paginated search (RFC 0014). nil means this is not a paginated
	// request, the same as an absent jaeger.api_v3.Pagination on the wire; a pointer keeps
	// that presence, so a present-but-empty message is still seen as a malformed request.
	// When present it replaces SearchDepth rather than falling back to it — the two are
	// mutually exclusive, which the query service enforces before a Reader ever sees the query.
	Pagination *Pagination
}

// MaxPageSize is the largest Pagination.PageSize the query service accepts. A larger request
// is clamped down to this value rather than refused, the treatment AIP-158 prescribes for a
// page-size field (RFC 0014 §4).
const MaxPageSize uint32 = 10000

// Pagination asks for one page of a search result and, on continuation, says where the
// previous page stopped. It mirrors jaeger.api_v3.Pagination and jaeger.storage.v2.Pagination
// (RFC 0014 §4, §6).
type Pagination struct {
	// PageSize bounds the number of results in one page. In a trace search it replaces
	// SearchDepth as the page bound rather than falling back to it, so it is required whenever
	// Pagination is present, and the query service refuses a zero PageSize before a Reader ever
	// sees the query (RFC 0014 §4). A span search has no other bound, so there the query
	// service fills in a default instead (see SpanQueryParams.Pagination).
	PageSize uint32
	// PageToken continues a previous search. Empty starts a new one. It is the token the
	// Reader itself returned in PageChunk.NextPageToken; the PageToken type says what the
	// Reader has to do with it. The query service refuses a PageToken against a Reader whose
	// SearchCapabilities.Paginated is false before dispatching (RFC 0014 §6.2), so such a
	// Reader never sees one.
	PageToken PageToken
}

// ReplacePaginationWithDepth converts a pagination request into a search depth for a trace search that
// does not page. The page size becomes the search depth, and a token is refused, because such a
// search cannot have produced one. A query without Pagination is returned unchanged. The query
// service applies it before dispatch to a reader that declares no Paginated capability; a
// reader that declares the capability for FindSpans while its trace searches do not page
// applies it itself (RFC 0014 §6.2).
func (q TraceQueryParams) ReplacePaginationWithDepth() (TraceQueryParams, error) {
	if q.Pagination == nil {
		return q, nil
	}
	if q.Pagination.PageToken != "" {
		return TraceQueryParams{}, fmt.Errorf("%w: trace searches on this storage backend do not page yet", ErrPaginationUnsupported)
	}
	q.SearchDepth = q.Pagination.PageSize
	q.Pagination = nil
	return q, nil
}

// FoundTraceID is a wrapper around trace ID returned from FindTraceIDs
// with an optional time range that may be used in GetTraces calls.
//
// The time range is provided as an optimization hint for some storage backends
// that can perform more efficient queries when they know the approximate time range.
// The value should not be used for precise time-based filtering or assumptions.
// It is meant as a rough boundary and may not be populated in all cases.
//
// When a Reader sets them, Start is at or before the earliest start timestamp of the spans
// of the trace and End is at or after the latest, so that a GetTraces call with the same
// values returns every span that the Reader held when it set them (RFC 0027 §3.8).
type FoundTraceID struct {
	TraceID pcommon.TraceID
	Start   time.Time
	End     time.Time
}

// OperationQueryParams contains parameters of query operations, empty spanKind means get operations for all kinds of span.
type OperationQueryParams struct {
	ServiceName string
	SpanKind    string
}

// Operation contains operation name and span kind
type Operation struct {
	Name     string
	SpanKind string
}
