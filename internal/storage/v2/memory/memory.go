// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

const errorAttribute = "error"

var (
	errInvalidSearchDepth = errors.New("search depth must be greater than 0")
	errUnknownTenant      = errors.New("tenant is not in the configured tenant list")
	// Only a configuration of the jaeger binary can reach this error, so the
	// message names its jaeger_storage extension (RFC 0024 §4.2).
	errTenancyNotEnabled = errors.New(
		"multi_tenancy is not enabled in jaeger_storage; move the multi_tenancy block there",
	)
	errTenantRequired = errors.New(
		"no tenant in the call, but multi_tenancy is enabled; " +
			"the store accepts only the tenants of multi_tenancy.tenants",
	)
)

// Store is an in-memory store of traces
type Store struct {
	// The in-memory store does not compute trace summaries natively; fall back to
	// FindTraces + client-side aggregation.
	tracestore.UnsupportedTraceSummaries

	mu sync.RWMutex
	// Each tenant gets a copy of default config.
	// In the future this can be extended to contain per-tenant configuration.
	cfg       Configuration
	perTenant map[string]*Tenant
	// allowedTenants holds the configured tenant list when multi-tenancy is
	// enabled, and is nil otherwise. A tenant outside it never gets a ring, so
	// memory stays bounded even when no tenancy interceptor runs in front of
	// the store. The empty tenant gets a ring only when the list is nil. The
	// list is set when the store is built and never changes.
	allowedTenants map[string]struct{}
}

// NewStore creates an in-memory store
func NewStore(cfg Configuration, tenancyOpts tenancy.Options) (*Store, error) {
	if cfg.MaxTraces == 0 {
		return nil, errInvalidMaxTraces
	}
	if err := ValidateTenancy(tenancyOpts); err != nil {
		return nil, err
	}
	return &Store{
		cfg:            cfg,
		perTenant:      make(map[string]*Tenant),
		allowedTenants: allowList(tenancyOpts),
	}, nil
}

// ValidateTenancy rejects a tenant list that the memory store cannot hold: an
// unrestricted list, and a list with an empty tenant name.
func ValidateTenancy(opts tenancy.Options) error {
	if !opts.Enabled {
		return nil
	}
	if len(opts.Tenants) == 0 {
		return errors.New("multi-tenancy is enabled with an empty tenant list; the memory store allocates a trace ring per tenant and would grow without a bound; set multi_tenancy.tenants")
	}
	if slices.Contains(opts.Tenants, "") {
		return errors.New("multi_tenancy.tenants holds an empty tenant name; the memory store accepts no call without a tenant when multi-tenancy is enabled; remove the empty entry")
	}
	return nil
}

func allowList(opts tenancy.Options) map[string]struct{} {
	if !opts.Enabled {
		return nil
	}
	allowed := make(map[string]struct{}, len(opts.Tenants))
	for _, tenant := range opts.Tenants {
		allowed[tenant] = struct{}{}
	}
	return allowed
}

func (st *Store) validateTenant(tenantID string) error {
	if st.allowedTenants == nil {
		if tenantID == "" {
			return nil
		}
		return fmt.Errorf("tenant %q received, but %w", tenantID, errTenancyNotEnabled)
	}
	if tenantID == "" {
		return errTenantRequired
	}
	if _, ok := st.allowedTenants[tenantID]; !ok {
		return fmt.Errorf("%w: %q", errUnknownTenant, tenantID)
	}
	return nil
}

// tenantFor returns the storage of the tenant in ctx, refusing a tenant that
// the store does not accept before any ring is allocated for it.
// perTenant only ever holds accepted tenants, because rings are created under
// the check, so an existing ring needs no check.
func (st *Store) tenantFor(ctx context.Context) (*Tenant, error) {
	tenantID := tenancy.GetTenant(ctx)
	st.mu.RLock()
	tenant, ok := st.perTenant[tenantID]
	st.mu.RUnlock()
	if ok {
		return tenant, nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.validateTenant(tenantID); err != nil {
		return nil, err
	}
	return st.getOrCreateLocked(tenantID), nil
}

func (st *Store) getOrCreateLocked(tenantID string) *Tenant {
	tenant, ok := st.perTenant[tenantID]
	if !ok {
		tenant = newTenant(&st.cfg)
		st.perTenant[tenantID] = tenant
	}
	return tenant
}

// WriteTraces write the traces into the tenant by grouping all the spans with same trace id together.
// The traces will not be saved as they are coming, rather they would be reshuffled.
func (st *Store) WriteTraces(ctx context.Context, td ptrace.Traces) error {
	resourceSpansByTraceId := reshuffleResourceSpans(td.ResourceSpans())
	m, err := st.tenantFor(ctx)
	if err != nil {
		return err
	}
	m.storeTraces(resourceSpansByTraceId)
	return nil
}

// GetOperations returns operations based on the service name and span kind
func (st *Store) GetOperations(ctx context.Context, query tracestore.OperationQueryParams) ([]tracestore.Operation, error) {
	m, err := st.tenantFor(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var retMe []tracestore.Operation
	if operations, ok := m.operations[query.ServiceName]; ok {
		for operation := range operations {
			if query.SpanKind == "" || query.SpanKind == operation.SpanKind {
				retMe = append(retMe, operation)
			}
		}
	}
	return retMe, nil
}

// GetServices returns a list of all known services
func (st *Store) GetServices(ctx context.Context) ([]string, error) {
	m, err := st.tenantFor(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var retMe []string
	for k := range m.services {
		retMe = append(retMe, k)
	}
	return retMe, nil
}

func (*Store) SearchCapabilities(context.Context) (tracestore.SearchCapabilities, error) {
	return tracestore.SearchCapabilities{
		// The span matcher treats an empty query service name as "match any", so an
		// omitted name spans every service in the store.
		WithoutServiceName: true,
		// The reference store evaluates every level and operator the filter AST
		// defines (see filter.go), so it declares the full vocabulary rather than a
		// subset the way a real backend limited by its indexing would, less the
		// operators it has not learned yet.
		Filter: &tracestore.FilterCapabilities{
			Levels:    expression.Levels(),
			Operators: supportedOperators(),
		},
		// FindSpans below evaluates the same filter engine as FindTraces, over
		// every span in the store rather than per matched trace (RFC 0016).
		SpanSearch:  true,
		SpanSorting: true,
		// FindTraceIDs and FindSpans sort their results and page through them with a
		// keyset cursor (pagination.go).
		Paginated: true,
	}, nil
}

// FindSpans returns every span in the store matching query, across however
// many traces they belong to (RFC 0016). Unlike FindTraces, which finds
// traces containing at least one matching span, FindSpans's result holds
// exactly the matching spans and nothing else: two matching spans that
// happen to share a trace do not pull in the rest of that trace's spans, and
// a matching span always keeps its own resource and scope, not its trace's
// other spans' resources.
//
// The result is one page, sorted by sortingKey and bounded by
// query.Pagination.PageSize when that is positive. The chunk carries the next
// page's token if more spans match (RFC 0014).
func (st *Store) FindSpans(ctx context.Context, query tracestore.SpanQueryParams) iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	m, tenantErr := st.tenantFor(ctx)
	return func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
		if tenantErr != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, tenantErr)
			return
		}
		// The query service settles the order before calling a reader, but a reader reached
		// directly must still refuse terms it cannot execute, and the settled order is the one
		// the fingerprint and the sort must agree on.
		order, err := tracestore.EffectiveSpanOrder(query.OrderBy)
		if err != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, err)
			return
		}
		query.OrderBy = order
		fingerprint, err := query.Fingerprint()
		if err != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, err)
			return
		}
		after, err := cursorOf(query.Pagination.PageToken, fingerprint, func(raw []byte) (cursor[sortingKey], error) {
			return decodeSpanCursor(raw, len(query.OrderBy))
		})
		if err != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, err)
			return
		}
		matched, last, err := m.findSpans(query, after)
		if err != nil {
			yield(tracestore.PageChunk[ptrace.Traces]{}, err)
			return
		}
		chunk := tracestore.PageChunk[ptrace.Traces]{Results: matched}
		if last != nil {
			if chunk.NextPageToken, err = tracestore.NewPageToken(fingerprint, last.encode()); err != nil {
				yield(tracestore.PageChunk[ptrace.Traces]{}, err)
				return
			}
		}
		yield(chunk, nil)
	}
}

func (st *Store) FindTraces(ctx context.Context, query tracestore.TraceQueryParams) iter.Seq2[[]ptrace.Traces, error] {
	m, tenantErr := st.tenantFor(ctx)
	return func(yield func([]ptrace.Traces, error) bool) {
		if tenantErr != nil {
			yield(nil, tenantErr)
			return
		}
		traceAndIds, err := m.findTraceAndIds(query)
		if err != nil {
			yield(nil, err)
			return
		}

		for i := range traceAndIds {
			trace, err := m.cloneTrace(traceAndIds[i].trace)
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield([]ptrace.Traces{trace}, nil) {
				return
			}
		}
	}
}

// FindTraceIDs without Pagination returns the most recently written matching
// traces up to SearchDepth, as FindTraces does. With Pagination it sorts the
// matching traces by traceKey, returns the page that follows the query's
// token, at most PageSize traces, and carries the next page's token if more
// traces match.
func (st *Store) FindTraceIDs(ctx context.Context, query tracestore.TraceQueryParams) iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	m, tenantErr := st.tenantFor(ctx)
	return func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
		if tenantErr != nil {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, tenantErr)
			return
		}
		var chunk tracestore.PageChunk[[]tracestore.FoundTraceID]
		fail := func(err error) {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, err)
		}
		var traceAndIds []traceAndId
		if query.Pagination == nil {
			var err error
			if traceAndIds, err = m.findTraceAndIds(query); err != nil {
				fail(err)
				return
			}
		} else {
			fingerprint, err := query.Fingerprint()
			if err != nil {
				fail(err)
				return
			}
			after, err := cursorOf(query.Pagination.PageToken, fingerprint, decodeTraceCursor)
			if err != nil {
				fail(err)
				return
			}
			var last *cursor[traceKey]
			if traceAndIds, last, err = m.findTraceAndIdsPage(query, after); err != nil {
				fail(err)
				return
			}
			if last != nil {
				if chunk.NextPageToken, err = tracestore.NewPageToken(fingerprint, last.encode()); err != nil {
					fail(err)
					return
				}
			}
		}
		chunk.Results = make([]tracestore.FoundTraceID, len(traceAndIds))
		for i := range traceAndIds {
			chunk.Results[i] = tracestore.FoundTraceID{TraceID: traceAndIds[i].id}
		}
		yield(chunk, nil)
	}
}

func (st *Store) GetTraces(ctx context.Context, traceIDs ...tracestore.GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
	m, tenantErr := st.tenantFor(ctx)
	return func(yield func([]ptrace.Traces, error) bool) {
		if tenantErr != nil {
			yield(nil, tenantErr)
			return
		}
		traces := m.getTraces(traceIDs...)
		for i := range traces {
			trace, err := m.cloneTrace(traces[i])
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield([]ptrace.Traces{trace}, nil) {
				return
			}
		}
	}
}

// cloneTrace deep-copies a trace before it is handed to a reader. Callers must
// hold the tenant read lock when src references stored trace data.
//
// The Tenant accessors return the ptrace.Traces the store holds, and pdata
// handles are references into shared backing storage, so without this copy a
// reader that modifies what it received would rewrite the stored trace for
// every later reader. Query-time adjusters do exactly that — the adjuster
// interface is documented as modifying a trace in place — as does any
// query-interceptor extension that redacts attributes on the return path.
//
// This restores for the v2 store the guarantee #2720 added to the v1 store,
// which was lost when the v1 implementation was deleted in #7711, and it uses
// the same mechanism. A proto round-trip is the only copy that is deep for every
// field: ptrace.Traces.CopyTo looks like the cheaper equivalent, but it assigns
// bytes-valued attributes by slice (`ov.BytesValue = t.BytesValue` in pdata's
// generated CopyAnyValue), leaving the clone sharing a backing array with the
// store, which a reader can then rewrite through pcommon.ByteSlice.SetAt.
// Nested array and kvlist values are copied properly, so bytes are the only
// gap — but relying on that is how this class of bug survives, and the contract
// this upholds promises callers a trace they may modify however they like.
func cloneTrace(src ptrace.Traces) (ptrace.Traces, error) {
	buf, err := marshalTraces(src)
	if err != nil {
		return ptrace.Traces{}, fmt.Errorf("cannot copy stored trace: %w", err)
	}
	return unmarshalTrace(buf)
}

func unmarshalTrace(buf []byte) (ptrace.Traces, error) {
	dst, err := unmarshalTraces(buf)
	if err != nil {
		return ptrace.Traces{}, fmt.Errorf("cannot copy stored trace: %w", err)
	}
	return dst, nil
}

// Indirected so that tests can exercise cloneTrace's error paths, which pdata
// does not produce for a well-formed trace held by the store.
var (
	marshalTraces   = new(ptrace.ProtoMarshaler).MarshalTraces
	unmarshalTraces = new(ptrace.ProtoUnmarshaler).UnmarshalTraces
)

func (st *Store) GetDependencies(ctx context.Context, query depstore.QueryParameters) ([]model.DependencyLink, error) {
	m, err := st.tenantFor(ctx)
	if err != nil {
		return nil, err
	}
	return m.getDependencies(query)
}

func (st *Store) Purge() error {
	st.mu.Lock()
	st.perTenant = make(map[string]*Tenant)
	st.mu.Unlock()
	return nil
}

// reshuffleResourceSpans reshuffles the resource spans so as to group the spans from same traces together. To understand this reshuffling
// take an example of 2 resource spans, then these two resource spans have 2 scope spans each.
// Every scope span consists of 2 spans with trace ids: 1 and 2. Now the final structure should look like:
// For TraceID1: [ResourceSpan1:[ScopeSpan1:[Span(TraceID1)],ScopeSpan2:[Span(TraceID1)], ResourceSpan2:[ScopeSpan1:[Span(TraceID1)],ScopeSpan2:[Span(TraceID1)]
// A similar structure will be there for TraceID2
func reshuffleResourceSpans(resourceSpanSlice ptrace.ResourceSpansSlice) map[pcommon.TraceID]ptrace.ResourceSpansSlice {
	resourceSpansByTraceId := make(map[pcommon.TraceID]ptrace.ResourceSpansSlice)
	for _, resourceSpan := range resourceSpanSlice.All() {
		scopeSpansByTraceId := reshuffleScopeSpans(resourceSpan.ScopeSpans())
		// All the  scope spans here will have the same resource as of resourceSpan. Therefore:
		// Copy the resource to an empty resourceSpan. After this, append the scope spans with same
		// trace id to this empty resource span. Finally move this resource span to the resourceSpanSlice
		// containing other resource spans and having same trace id.
		for traceId, scopeSpansSlice := range scopeSpansByTraceId {
			resourceSpanByTraceId := ptrace.NewResourceSpans()
			resourceSpan.Resource().CopyTo(resourceSpanByTraceId.Resource())
			resourceSpanByTraceId.SetSchemaUrl(resourceSpan.SchemaUrl())
			scopeSpansSlice.MoveAndAppendTo(resourceSpanByTraceId.ScopeSpans())
			resourceSpansSlice, ok := resourceSpansByTraceId[traceId]
			if !ok {
				resourceSpansSlice = ptrace.NewResourceSpansSlice()
				resourceSpansByTraceId[traceId] = resourceSpansSlice
			}
			resourceSpanByTraceId.MoveTo(resourceSpansSlice.AppendEmpty())
		}
	}
	return resourceSpansByTraceId
}

// reshuffleScopeSpans reshuffles all the scope spans of a resource span to group
// spans of same trace ids together. The first step is to iterate the scope spans and then.
// copy the scope to an empty scopeSpan. After this, append the spans with same
// trace id to this empty scope span. Finally move this scope span to the scope span
// slice containing other scope spans and having same trace id.
func reshuffleScopeSpans(scopeSpanSlice ptrace.ScopeSpansSlice) map[pcommon.TraceID]ptrace.ScopeSpansSlice {
	scopeSpansByTraceId := make(map[pcommon.TraceID]ptrace.ScopeSpansSlice)
	for _, scopeSpan := range scopeSpanSlice.All() {
		spansByTraceId := reshuffleSpans(scopeSpan.Spans())
		for traceId, spansSlice := range spansByTraceId {
			scopeSpanByTraceId := ptrace.NewScopeSpans()
			scopeSpan.Scope().CopyTo(scopeSpanByTraceId.Scope())
			scopeSpanByTraceId.SetSchemaUrl(scopeSpan.SchemaUrl())
			spansSlice.MoveAndAppendTo(scopeSpanByTraceId.Spans())
			scopeSpansSlice, ok := scopeSpansByTraceId[traceId]
			if !ok {
				scopeSpansSlice = ptrace.NewScopeSpansSlice()
				scopeSpansByTraceId[traceId] = scopeSpansSlice
			}
			scopeSpanByTraceId.MoveTo(scopeSpansSlice.AppendEmpty())
		}
	}
	return scopeSpansByTraceId
}

func reshuffleSpans(spanSlice ptrace.SpanSlice) map[pcommon.TraceID]ptrace.SpanSlice {
	spansByTraceId := make(map[pcommon.TraceID]ptrace.SpanSlice)
	for _, span := range spanSlice.All() {
		traceID := span.TraceID()
		// Empty trace IDs are reserved for unused slots in the ring buffer.
		if traceID.IsEmpty() {
			continue
		}
		spansSlice, ok := spansByTraceId[traceID]
		if !ok {
			spansSlice = ptrace.NewSpanSlice()
			spansByTraceId[traceID] = spansSlice
		}
		span.CopyTo(spansSlice.AppendEmpty())
	}
	return spansByTraceId
}

func getServiceNameFromResource(resource pcommon.Resource) string {
	val, ok := resource.Attributes().Get(conventions.ServiceNameKey)
	if !ok {
		return ""
	}
	return val.Str()
}

// unsupportedOperators lists the operators that the vocabulary defines and that filter.go does
// not evaluate yet. A new operator reaches this store through a jaeger-idl release before the
// store learns it, and the store must not declare one it would refuse (RFC 0005 §9, M8).
var unsupportedOperators = []expression.Operator{}

// supportedOperators returns the vocabulary minus the unsupportedOperators list.
func supportedOperators() []expression.Operator {
	return slices.DeleteFunc(expression.Operators(), func(op expression.Operator) bool {
		return slices.Contains(unsupportedOperators, op)
	})
}
