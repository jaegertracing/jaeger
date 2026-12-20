// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// pagedSpan is what the test keeps of a returned span.
type pagedSpan struct {
	traceID  string
	spanID   string
	startNs  int64
	duration int64
}

func (p pagedSpan) key() string { return p.traceID + "/" + p.spanID }

// pagingCorpusSize is the number of spans in the paging corpus.
const pagingCorpusSize = 60

// buildPagingCorpus builds spans meant to expose what the ordering corpus in span_ordering.go
// cannot, because that corpus uses whole-second timestamps and tiny durations:
//   - start times with nanosecond resolution that are not multiples of 256 ns, so a cursor that
//     lost precision (for example through a float64) would mis-page;
//   - groups of spans with exactly equal start times, so the trace ID / span ID tie-breakers
//     decide the order;
//   - durations above 2^32 ns, and many exactly equal durations;
//   - start times on both sides of a UTC midnight, since the spans table is partitioned by day.
//
// Every (trace ID, span ID) pair is unique, so the known "span stored twice" limitation of
// RFC 0016 §6.4 does not apply here.
func buildPagingCorpus() (ptrace.Traces, time.Time) {
	midnight := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	base := midnight.Add(-5*time.Minute + 123456789*time.Nanosecond)

	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "paging-stress")
	spans := rs.ScopeSpans().AppendEmpty().Spans()

	for i := 0; i < pagingCorpusSize; i++ {
		group := i / 6
		pos := i % 6
		start := base.Add(time.Duration(group) * time.Minute)
		if pos >= 3 {
			// Neighbours a few nanoseconds apart; the offsets are odd and small on purpose.
			start = start.Add(time.Duration(2*pos+1) * time.Nanosecond)
		}
		var duration time.Duration
		switch {
		case i%4 == 0:
			duration = 1000 * time.Nanosecond // many exact ties on duration
		case i%3 == 0:
			duration = 3*time.Hour + time.Duration(i) // > 2^32 ns
		default:
			duration = time.Duration(13*i+1) * time.Nanosecond
		}

		span := spans.AppendEmpty()
		span.SetName(fmt.Sprintf("paging-%02d", i))
		span.SetTraceID(pcommon.TraceID{0xC4, byte(i % 5)})
		span.SetSpanID(pcommon.SpanID{0xC4, byte(i)})
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(duration)))
		span.Attributes().PutStr("paging-corpus", "yes")
	}
	return td, base
}

// walkPages follows next-page tokens until the search ends and returns every span in the order
// it was served.
func walkPages(t *testing.T, s *StorageIntegration, query tracestore.SpanQueryParams, pageSize uint32) []pagedSpan {
	t.Helper()
	query.Pagination = tracestore.Pagination{PageSize: pageSize}
	var all []pagedSpan
	for pages := 0; ; pages++ {
		require.Less(t, pages, pagingCorpusSize+5, "paging did not terminate with page size %d", pageSize)
		var token tracestore.PageToken
		for chunk, err := range s.TraceReader.FindSpans(t.Context(), query) {
			require.NoError(t, err)
			for _, span := range jptrace.SpanIter(chunk.Results) {
				all = append(all, pagedSpan{
					traceID:  span.TraceID().String(),
					spanID:   span.SpanID().String(),
					startNs:  int64(span.StartTimestamp()),
					duration: int64(span.EndTimestamp()) - int64(span.StartTimestamp()),
				})
			}
			token = chunk.NextPageToken
		}
		if token == "" {
			return all
		}
		query.Pagination.PageToken = token
	}
}

type pagingOrderTerm struct {
	field string
	dir   tracestore.SortDirection
}

// compareOnTerm returns <0, 0 or >0 as a sorts before, with or after b on the term, before
// the direction is applied.
func compareOnTerm(field string, a, b pagedSpan) int {
	cmpInt := func(x, y int64) int {
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	}
	cmpStr := func(x, y string) int {
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	}
	switch field {
	case "startTime":
		return cmpInt(a.startNs, b.startNs)
	case "duration":
		return cmpInt(a.duration, b.duration)
	case "traceID":
		return cmpStr(a.traceID, b.traceID)
	default:
		return cmpStr(a.spanID, b.spanID)
	}
}

// requireOrdered fails unless every span sorts at or after the one before it under terms.
func requireOrdered(t *testing.T, spans []pagedSpan, terms []pagingOrderTerm) {
	t.Helper()
	for i := 1; i < len(spans); i++ {
		c := 0
		for _, term := range terms {
			c = compareOnTerm(term.field, spans[i-1], spans[i])
			if term.dir == tracestore.SortDescending {
				c = -c
			}
			if c != 0 {
				break
			}
		}
		require.LessOrEqual(t, c, 0,
			"span %d (%s) is out of order after span %d (%s)", i, spans[i].key(), i-1, spans[i-1].key())
	}
}

// TestClickHouseStorage_SpanPagingStress pages through the paging corpus with every combination
// of sort order and page size. Whatever the tie-breakers are, three things must hold: the walk
// returns every span exactly once, the spans arrive in the requested order, and the sequence
// does not depend on the page size.
func TestClickHouseStorage_SpanPagingStress(t *testing.T) {
	SkipUnlessEnv(t, StorageClickHouse)
	s := &ClickHouseStorageIntegration{
		StorageIntegration: StorageIntegration{Capabilities: capabilities.ClickHouse()},
	}
	s.CleanUp = s.cleanUp
	s.initialize(t, "jaeger", "nested", nil)
	s.cleanUp(t)
	t.Cleanup(func() { s.cleanUp(t) })

	corpus, base := buildPagingCorpus()
	s.writeTrace(t, corpus)

	filter, err := tracestore.FinalizeFilter(builder.Predicate{}.Span().Attr("paging-corpus").Eq("yes"))
	require.NoError(t, err)
	query := tracestore.SpanQueryParams{
		StartTimeMin: base.Add(-time.Minute),
		StartTimeMax: base.Add(30 * time.Minute),
		Filter:       filter,
	}

	require.True(t, s.waitForCondition(t, func(t *testing.T) bool {
		return len(walkPages(t, &s.StorageIntegration, query, 100)) == pagingCorpusSize
	}), "the paging corpus must be searchable before paging")

	asc, desc := tracestore.SortAscending, tracestore.SortDescending
	orders := []struct {
		name  string
		terms []pagingOrderTerm
	}{
		{"StartAsc", []pagingOrderTerm{{"startTime", asc}}},
		{"StartDesc", []pagingOrderTerm{{"startTime", desc}}},
		{"DurationAsc", []pagingOrderTerm{{"duration", asc}}},
		{"DurationDesc", []pagingOrderTerm{{"duration", desc}}},
		{"DurationDescStartAsc", []pagingOrderTerm{{"duration", desc}, {"startTime", asc}}},
		{"StartAscDurationDesc", []pagingOrderTerm{{"startTime", asc}, {"duration", desc}}},
		{"TraceAscSpanDesc", []pagingOrderTerm{{"traceID", asc}, {"spanID", desc}}},
	}
	pageSizes := []uint32{1, 2, 3, 7, 16, 59, 60, 100}

	for _, oc := range orders {
		t.Run(oc.name, func(t *testing.T) {
			var order []tracestore.SpanSortOrder
			for _, term := range oc.terms {
				order = append(order, tracestore.OrderBySpanField(term.field, term.dir))
			}
			q := query
			q.OrderBy = order

			reference := walkPages(t, &s.StorageIntegration, q, 100)
			require.Len(t, reference, pagingCorpusSize)
			seen := map[string]bool{}
			for _, sp := range reference {
				require.False(t, seen[sp.key()], "reference page repeats span %s", sp.key())
				seen[sp.key()] = true
			}
			requireOrdered(t, reference, oc.terms)

			for _, size := range pageSizes {
				t.Run(fmt.Sprintf("PageSize%d", size), func(t *testing.T) {
					got := walkPages(t, &s.StorageIntegration, q, size)
					// Equal is the strongest check: it fails on a duplicate, a missing span and
					// a changed order alike, and its diff names the first span that differs.
					assert.Equal(t, reference, got)
				})
			}
		})
	}
}
