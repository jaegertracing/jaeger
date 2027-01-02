// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/featuregate"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

func enablePagination(t *testing.T) {
	setPagination(t, true)
}

func setPagination(t *testing.T, enabled bool) {
	original := PaginationGate.IsEnabled()
	require.NoError(t, featuregate.GlobalRegistry().Set(PaginationGate.ID(), enabled))
	t.Cleanup(func() {
		require.NoError(t, featuregate.GlobalRegistry().Set(PaginationGate.ID(), original))
	})
}

// TestFindTraces_RejectsPagination pins that FindTraces refuses any query carrying Pagination
// outright, before prepareSearchQuery — which FindTraceSummaries shares and which does admit
// Pagination — ever sees it. FindTraces streams whole traces with no field to carry a
// continuation token.
func TestFindTraces_RejectsPagination(t *testing.T) {
	serveFindTraces(t)
	enablePagination(t)
	next := &fakeReader{batch: tracesWith("k", "v")}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		ServiceName: "svc",
		Pagination:  &Pagination{PageSize: 10},
	})

	_, err := collectTraces(FindTraces(context.Background(), qs, query))
	require.ErrorIs(t, err, tracestore.ErrPaginationUnsupportedByFindTraces)
	require.ErrorIs(t, err, tracestore.ErrInvalidQuery, "the API layers answer 400")
	assert.False(t, next.findCalled, "storage must not be queried")
}

// TestPrepareSearchQuery_PaginationDisabled pins what a deployment that disables the gate does
// with a query carrying Pagination: it is refused before the reader is asked anything, the same
// posture TestPrepareSearchQuery_FilterDisabled pins for the filter gate. Driven through
// FindTraceSummaries, since FindTraces refuses Pagination unconditionally regardless of the
// gate (TestFindTraces_RejectsPagination).
func TestPrepareSearchQuery_PaginationDisabled(t *testing.T) {
	setPagination(t, false)

	next := &fakeReader{}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		ServiceName: "svc",
		Pagination:  &Pagination{PageSize: 10},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.ErrorIs(t, err, ErrPaginationDisabled)
		require.ErrorContains(t, err, "jaeger.query.pagination")
		require.ErrorIs(t, err, errors.ErrUnsupported, "the API layers answer 501")
	}
	assert.False(t, next.summaryCalled, "storage must not be queried")
}

// TestPrepareSearchQuery_PaginationMutuallyExclusiveWithSearchDepth pins RFC 0014 §4:
// page_size replaces search_depth rather than falling back to it, so a query that sets both has
// not said how many results it wants, and is refused rather than letting one silently win.
func TestPrepareSearchQuery_PaginationMutuallyExclusiveWithSearchDepth(t *testing.T) {
	enablePagination(t)
	next := &fakeReader{}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		ServiceName: "svc",
		SearchDepth: 20,
		Pagination:  &Pagination{PageSize: 5},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.ErrorIs(t, err, tracestore.ErrPaginationInvalid)
		require.ErrorContains(t, err, "search depth")
		require.ErrorIs(t, err, tracestore.ErrInvalidQuery, "the API layers answer 400")
	}
	assert.False(t, next.summaryCalled, "storage must not be queried")
}

// TestPrepareSearchQuery_PageSizeRequiredWhenPaginationPresent pins the other half of RFC 0014
// §4: a Pagination that leaves page_size at zero does not describe a page, so it is refused
// rather than silently drawing a bound from anywhere else.
func TestPrepareSearchQuery_PageSizeRequiredWhenPaginationPresent(t *testing.T) {
	enablePagination(t)
	next := &fakeReader{}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		ServiceName: "svc",
		Pagination:  &Pagination{PageToken: "opaque-cursor"},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.ErrorIs(t, err, tracestore.ErrPaginationInvalid)
		require.ErrorContains(t, err, "page size is required")
		require.ErrorIs(t, err, tracestore.ErrInvalidQuery, "the API layers answer 400")
	}
	assert.False(t, next.summaryCalled, "storage must not be queried")
}

// TestPrepareSearchQuery_EmptyPaginationIsRefused pins the presence the pointer keeps: a
// pagination message that was sent with neither field is a malformed request, not an absent one.
func TestPrepareSearchQuery_EmptyPaginationIsRefused(t *testing.T) {
	enablePagination(t)
	next := &fakeReader{}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		ServiceName: "svc",
		Pagination:  &Pagination{},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.ErrorIs(t, err, tracestore.ErrPaginationInvalid)
		require.ErrorContains(t, err, "page size is required")
	}
	assert.False(t, next.summaryCalled, "storage must not be queried")
}

// TestPrepareSearchQuery_PageSizeClampedToMax pins that the page size of a trace search above
// MaxTracesPerPage is clamped down rather than refused, the treatment RFC 0014 §4 (and
// AIP-158) prescribes. The clamp is the query service's, so every API gets it without deciding it
// on the wire.
func TestPrepareSearchQuery_PageSizeClampedToMax(t *testing.T) {
	enablePagination(t)
	next := &fakeReader{summaries: []tracestore.TraceSummary{{RootServiceName: "svc"}}}
	next.capabilities = &tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}
	qs := interceptedService(next, fakeInterceptor{})
	sent := &Pagination{PageSize: DefaultMaxTracesPerPage + 1000, PageToken: "cursor"}
	query := searchQuery(TraceQueryParams{Pagination: sent})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.NoError(t, err)
	}
	assert.True(t, next.summaryCalled)
	assert.Equal(t, &tracestore.Pagination{PageSize: DefaultMaxTracesPerPage, PageToken: "cursor"},
		next.gotSummaryQuery.Pagination)
	assert.Equal(t, DefaultMaxTracesPerPage+1000, sent.PageSize,
		"the caller's request is left as sent; the clamp lands on the reader's query")
}

func TestFindTraceSummaries_MaxTracesPerPage(t *testing.T) {
	enablePagination(t)
	for _, tc := range []struct {
		name              string
		maxTracesPerPage  uint32
		searchDepth       uint32
		requestedPageSize uint32
		wantSearchDepth   uint32
		wantPageSize      uint32
		wantErr           string
	}{
		{
			name:             "search depth above a lowered maximum is refused",
			maxTracesPerPage: 50,
			searchDepth:      51,
			wantErr:          "search depth must be in [0, 50]",
		},
		{
			name:             "search depth at a lowered maximum is kept",
			maxTracesPerPage: 50,
			searchDepth:      50,
			wantSearchDepth:  50,
		},
		{
			name:             "default search depth is reduced to a lowered maximum",
			maxTracesPerPage: 50,
			wantSearchDepth:  50,
		},
		{
			name:             "raised maximum lets a larger search depth through",
			maxTracesPerPage: 50000,
			searchDepth:      40000,
			wantSearchDepth:  40000,
		},
		{
			name:              "page size above a lowered maximum is reduced",
			maxTracesPerPage:  50,
			requestedPageSize: 51,
			wantPageSize:      50,
		},
		{
			name:              "raised maximum lets a larger page size through",
			maxTracesPerPage:  50000,
			requestedPageSize: 40000,
			wantPageSize:      40000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeReader{capabilities: &tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}}
			qs := NewQueryService(reader, nil, QueryServiceOptions{MaxTracesPerPage: tc.maxTracesPerPage})
			query := searchQuery(TraceQueryParams{SearchDepth: tc.searchDepth})
			if tc.requestedPageSize != 0 {
				query.Pagination = &Pagination{PageSize: tc.requestedPageSize}
			}
			_, err := jiter.CollectWithErrors(qs.FindTraceSummaries(context.Background(), query))
			if tc.wantErr != "" {
				require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
				require.ErrorContains(t, err, tc.wantErr)
				assert.False(t, reader.summaryCalled, "storage must not be queried")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantSearchDepth, reader.gotSummaryQuery.SearchDepth)
			if tc.wantPageSize == 0 {
				assert.Nil(t, reader.gotSummaryQuery.Pagination)
				return
			}
			assert.Equal(t, &tracestore.Pagination{PageSize: tc.wantPageSize}, reader.gotSummaryQuery.Pagination)
		})
	}
}

// TestPrepareSearchQuery_PageSizeFoldedIntoSearchDepthWhenUnsupported checks that a page-size-only
// request against a reader that cannot paginate still reaches it bounded: PageSize is folded into
// SearchDepth and Pagination is cleared.
func TestPrepareSearchQuery_PageSizeFoldedIntoSearchDepthWhenUnsupported(t *testing.T) {
	enablePagination(t)
	next := &fakeReader{summaries: []tracestore.TraceSummary{{RootServiceName: "svc"}}}
	next.capabilities = &tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: false}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		Pagination: &Pagination{PageSize: 15},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.NoError(t, err)
	}
	assert.True(t, next.summaryCalled)
	assert.Nil(t, next.gotSummaryQuery.Pagination, "cleared once folded")
	assert.EqualValues(t, 15, next.gotSummaryQuery.SearchDepth)
}

// TestPrepareSearchQuery_PageSizeOnlyKeepsPaginationWhenSupported covers the other side: a
// reader that declares Paginated keeps Pagination as sent, since it has its own field to read
// PageSize from.
func TestPrepareSearchQuery_PageSizeOnlyKeepsPaginationWhenSupported(t *testing.T) {
	enablePagination(t)
	next := &fakeReader{summaries: []tracestore.TraceSummary{{RootServiceName: "svc"}}}
	next.capabilities = &tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		Pagination: &Pagination{PageSize: 15},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.NoError(t, err)
	}
	assert.True(t, next.summaryCalled)
	assert.Equal(t, &tracestore.Pagination{PageSize: 15}, next.gotSummaryQuery.Pagination)
	assert.Zero(t, next.gotSummaryQuery.SearchDepth)
}

// TestPrepareSearchQuery_PageTokenRejectedWhenUnsupported pins RFC 0014 §6.2: a reader whose
// SearchCapabilities.Paginated is false cannot have minted a token, so a query carrying one is
// refused rather than treated as a new search.
func TestPrepareSearchQuery_PageTokenRejectedWhenUnsupported(t *testing.T) {
	enablePagination(t)
	next := &fakeReader{}
	next.capabilities = &tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: false}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		Pagination: &Pagination{PageSize: 20, PageToken: "opaque-cursor"},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.ErrorIs(t, err, tracestore.ErrPaginationUnsupported)
		require.ErrorIs(t, err, errors.ErrUnsupported, "the API layers answer 501")
	}
	assert.False(t, next.summaryCalled, "storage must not be queried")
}

// TestPrepareSearchQuery_PageTokenAcceptedWhenSupported covers the other side of the same
// check: a reader that declares Paginated keeps the token, and the ServiceName check that
// follows reuses the same capability fetch rather than asking the reader again.
func TestPrepareSearchQuery_PageTokenAcceptedWhenSupported(t *testing.T) {
	enablePagination(t)
	next := &fakeReader{summaries: []tracestore.TraceSummary{{RootServiceName: "svc"}}}
	next.capabilities = &tracestore.SearchCapabilities{WithoutServiceName: true, Paginated: true}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		Pagination: &Pagination{PageSize: 20, PageToken: "opaque-cursor"},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.NoError(t, err)
	}
	assert.True(t, next.summaryCalled)
	assert.Equal(t, tracestore.PageToken("opaque-cursor"), next.gotSummaryQuery.Pagination.PageToken)
	assert.EqualValues(t, 20, next.gotSummaryQuery.Pagination.PageSize)
}

// TestPagination_SurvivesInterceptorFilterRewrite checks that Pagination is carried through when
// onQuery rebuilds the query around an interceptor's rewritten filter. The interceptor contract
// does not expose Pagination, so it has to come from the pre-interceptor query.
func TestPagination_SurvivesInterceptorFilterRewrite(t *testing.T) {
	enablePagination(t)
	filter := tag(expression.OpEq, "a", "1")
	next := &fakeReader{summaries: []tracestore.TraceSummary{{RootServiceName: "svc"}}}
	next.capabilities = &tracestore.SearchCapabilities{
		WithoutServiceName: true,
		Paginated:          true,
		Filter: &tracestore.FilterCapabilities{
			Levels:    []expression.Level{expression.LevelSpan},
			Operators: []expression.Operator{expression.OpEq},
		},
	}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{
		Filter:     filter,
		Pagination: &Pagination{PageSize: 10, PageToken: "opaque-cursor"},
	})

	for _, err := range qs.FindTraceSummaries(context.Background(), query) {
		require.NoError(t, err)
	}
	assert.True(t, next.summaryCalled)
	assert.Equal(t, &tracestore.Pagination{PageSize: 10, PageToken: "opaque-cursor"}, next.gotSummaryQuery.Pagination,
		"Pagination must not be dropped by the interceptor round trip")
}

// TestPrepareSearchQuery_PaginationZeroValueSkipsGate pins that a query with no Pagination at
// all takes the same path it always did: the gate is never consulted, so a deployment that has
// disabled it sees exactly today's behavior for an unpaginated search (RFC 0014 G5). Driven
// through FindTraces, which is the RPC a zero Pagination must still work on.
func TestPrepareSearchQuery_PaginationZeroValueSkipsGate(t *testing.T) {
	serveFindTraces(t)
	setPagination(t, false)
	next := &fakeReader{batch: tracesWith("k", "v")}
	qs := interceptedService(next, fakeInterceptor{})
	query := searchQuery(TraceQueryParams{ServiceName: "svc"})

	_, err := jiter.FlattenWithErrors(FindTraces(context.Background(), qs, query))
	require.NoError(t, err)
	assert.True(t, next.findCalled)
}
