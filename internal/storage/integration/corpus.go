// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"encoding/binary"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// Corpus is every trace RunSpanStoreTests writes. Building it is separate from writing it, and
// writing it is separate from asserting against it, so that one Jaeger process can write the
// corpus and a second one read it back — which is what the backward-compatibility suite does with
// an older binary. Both phases share one Corpus value, so the timestamps the reader compares are
// the ones the writer wrote; loading a fixture moves its dates to a recent day, and a corpus built
// twice would move them twice.
//
// The suite writes the whole corpus once and then only reads, so no test may depend on the
// backend holding nothing else. Every dataset below therefore carries something that tells it
// apart from the rest of the corpus — its own trace ID, its own service name, or a marker
// attribute — and each assertion searches on that.
type Corpus struct {
	// Example is the fixture the service, operation and single-trace assertions read.
	Example ptrace.Traces

	// Large is a trace of over 10k spans, present only when CorpusOptions asked for it.
	Large ptrace.Traces
	// Duplicates is a trace that repeats a span ID, which a backend must return as written.
	Duplicates ptrace.Traces

	// Bounded is a two-span trace whose spans start within the same second, for the GetTraces
	// lookup that carries Start and End.
	Bounded ptrace.Traces

	// SubSecondWindow is two one-span traces of one service that start within the same second,
	// the earlier trace first, for the searches whose time window begins and ends inside that
	// second.
	SubSecondWindow []ptrace.Traces
	// SubSecondWindowBase is the start of that second, which the search windows are offset from.
	SubSecondWindowBase time.Time

	// CrossService is two traces from different services that share a marker attribute, for the
	// RFC 0013 search that carries no service name.
	CrossService []ptrace.Traces

	// NonFinite is a one-span trace whose resource, span and event each carry a NaN and the two
	// infinities as double attributes, present unless the backend has excused itself from the
	// assertion. The fixtures are JSON, which cannot spell those values, so the trace is built
	// in code.
	NonFinite ptrace.Traces

	// Summary is a five-span trace over three services with two parentless spans, two error
	// spans and one orphan, for the assertion that compares every field of a trace summary.
	Summary ptrace.Traces
	// SummaryBase is the instant that the spans of Summary are offset from, which the expected
	// summary states its two timestamps against.
	SummaryBase time.Time

	// Pagination holds the traces of a dedicated service, including a start-time tie and a trace
	// with two spans.
	Pagination map[string]ptrace.Traces

	// SearchTimeRange holds five one-span traces under a dedicated service: one on each bound of
	// a time range, one inside it, and one a millisecond outside each bound.
	SearchTimeRange map[string]ptrace.Traces

	// SpanOrdering holds alternating resources, tied sort fields and duplicate occurrences.
	SpanOrdering []ptrace.Traces

	// Idempotency is a three-span trace that WriteCorpus writes again in split
	// and reordered batches. Two spans share a span ID but differ in kind and
	// start time, as a client and a server span of one request do.
	Idempotency ptrace.Traces

	// Queries are the search cases, and QueryTraces the traces they expect, by fixture name.
	Queries     []*QueryFixtures
	QueryTraces map[string]ptrace.Traces

	// Filter is the RFC 0005 filter corpus by fixture name. Its traces are the only ones under a
	// service named "filter-*", which is how the filter cases tell them apart from the rest.
	Filter map[string]ptrace.Traces

	// hasLarge and hasDuplicates record whether those datasets were built. A backend that has
	// excused itself from the matching assertion does not pay to write them either, which is
	// where the cost of the 10k-span trace actually is.
	hasLarge       bool
	hasDuplicates  bool
	hasNonFinite   bool
	hasIdempotency bool
}

const (
	// crossServiceMarker is the attribute the RFC 0013 search matches on.
	crossServiceMarker = "rfc0013.cross.service"

	// largeTraceTest and duplicateSpansTest name the assertions each synthetic dataset exists
	// for, so that a backend's skip list decides whether the corpus carries it.
	largeTraceTest       = "GetLargeTrace"
	duplicateSpansTest   = "GetTraceWithDuplicateSpans"
	nonFiniteTest        = "GetTraceWithNonFiniteDoubles"
	writeIdempotencyTest = "WriteIdempotency"

	largeTraceService      = "large-trace-service"
	subSecondWindowService = "subsecond-window-service"
	nonFiniteService       = "non-finite-service"
	duplicateSpansService  = "duplicate-spans-service"
	searchTimeRangeService = "search-time-range-service"
	idempotencyService     = "idempotency-service"
	largeTraceSpanCount    = 10008
	duplicateTraceSpans    = 200
	duplicateSpanFrequency = 20
)

var (
	summaryTraceID      = pcommon.TraceID{0x5A, 0x01}
	summaryRootSpanID   = pcommon.SpanID{0x5A, 3}
	summaryAbsentSpanID = pcommon.SpanID{0x5A, 0xFF}
)

// BuildCorpus assembles the corpus without writing anything, and without needing a storage
// backend: a suite that writes the corpus from one process and reads it back from another builds
// it once, outside both. suiteFixtures are the calling suite's own search cases, which are
// searched alongside the shared ones in fixtures/queries.json.
func BuildCorpus(t *testing.T, suiteFixtures []*QueryFixtures, caps capabilities.Capabilities) *Corpus {
	c := &Corpus{
		Example:     getTraceFixture(t, "example_trace"),
		QueryTraces: make(map[string]ptrace.Traces),
		Filter:      make(map[string]ptrace.Traces),
	}

	// Note: all cases include ServiceName + StartTime range.
	c.Queries = append(c.Queries, suiteFixtures...)
	c.Queries = append(c.Queries, LoadAndParseQueryTestCases(t, "fixtures/queries.json")...)

	// Each query case names only the traces it must match, never counterexamples, so every
	// trace any case names is written and each case is then answered out of the whole set.
	for _, queryCase := range c.Queries {
		for _, name := range queryCase.ExpectedFixtures {
			if _, ok := c.QueryTraces[name]; !ok {
				c.QueryTraces[name] = getTraceFixture(t, name)
			}
		}
	}

	// The large and duplicate traces are built from example_trace, so they are retagged onto a
	// service and a trace ID of their own. Sharing example_trace's identity is what made the
	// per-test purge load-bearing: their spans landed under the trace the single-trace
	// assertion reads.
	entries, err := fixtures.ReadDir(filterCorpusDir)
	require.NoError(t, err)
	for _, entry := range entries {
		c.Filter[strings.TrimSuffix(entry.Name(), ".json")] = loadOTLPTrace(t, filterCorpusDir+"/"+entry.Name())
	}
	require.NotEmpty(t, c.Filter, "no trace fixtures in %s", filterCorpusDir)

	c.hasLarge = !skipsTest(caps, largeTraceTest)
	if c.hasLarge {
		c.Large = buildSyntheticTrace(t, largeTraceSpanCount, 0, largeTraceService, 0xA1)
	}
	c.hasDuplicates = !skipsTest(caps, duplicateSpansTest)
	if c.hasDuplicates {
		c.Duplicates = buildSyntheticTrace(t, duplicateTraceSpans, duplicateSpanFrequency, duplicateSpansService, 0xD1)
	}
	c.Bounded = buildBoundedTrace()
	c.SubSecondWindowBase = time.Now().Add(-time.Hour).Truncate(time.Second)
	c.SubSecondWindow = buildSubSecondWindowTraces(c.SubSecondWindowBase)
	c.CrossService = buildCrossServiceTraces()
	c.hasNonFinite = !skipsTest(caps, nonFiniteTest)
	if c.hasNonFinite {
		c.NonFinite = buildNonFiniteTrace()
	}
	c.QueryTraces["complete_search"] = buildCompleteSearchTrace()
	c.SummaryBase = time.Now().Add(-time.Hour).Truncate(time.Second)
	c.Summary = buildSummaryTrace(c.SummaryBase)
	c.Pagination = buildPaginationTraces()
	c.SearchTimeRange = buildSearchTimeRangeTraces()
	c.SpanOrdering = buildSpanOrderingTraces()
	c.hasIdempotency = !skipsTest(caps, writeIdempotencyTest)
	if c.hasIdempotency {
		c.Idempotency = buildIdempotencyTrace()
	}

	return c
}

// buildSyntheticTrace grows example_trace to totalCount spans under its own service and trace ID.
// Every dupFreq-th span repeats the first span's ID when dupFreq is positive.
func buildSyntheticTrace(t *testing.T, totalCount, dupFreq int, service string, traceIDByte byte) ptrace.Traces {
	source := getTraceFixture(t, "example_trace")
	sourceResource := source.ResourceSpans().At(0)
	sourceScope := sourceResource.ScopeSpans().At(0)
	sourceSpan := sourceScope.Spans().At(0)

	newResource := ptrace.NewResourceSpans()
	sourceResource.Resource().CopyTo(newResource.Resource())
	newResource.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, service)
	newScope := newResource.ScopeSpans().AppendEmpty()
	sourceScope.Scope().CopyTo(newScope.Scope())

	var traceID pcommon.TraceID
	traceID[0] = traceIDByte
	for i := 1; i < len(traceID); i++ {
		traceID[i] = byte(i)
	}

	spans := newScope.Spans()
	spans.EnsureCapacity(totalCount)
	for i := range totalCount {
		span := ptrace.NewSpan()
		sourceSpan.CopyTo(span)
		span.SetTraceID(traceID)
		switch {
		case dupFreq > 0 && i > 0 && i%dupFreq == 0:
			span.SetSpanID(sourceSpan.SpanID())
		default:
			var spanID [8]byte
			binary.BigEndian.PutUint64(spanID[:], uint64(i+1))
			span.SetSpanID(spanID)
		}
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(span.StartTimestamp().AsTime().Add(time.Second * time.Duration(i+1))))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(span.EndTimestamp().AsTime().Add(time.Second * time.Duration(i+1))))
		span.CopyTo(spans.AppendEmpty())
	}

	trace := ptrace.NewTraces()
	newResource.CopyTo(trace.ResourceSpans().AppendEmpty())
	return trace
}

// buildBoundedTrace is a trace of two spans starting 300 ms apart inside one second, at offsets
// a backend that stores microseconds returns unchanged. GetTraces with Start and End set to the
// two starts must return both spans, which a bound rendered at second precision does not.
func buildBoundedTrace() ptrace.Traces {
	trace := ptrace.NewTraces()
	rs := trace.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, "bounded-trace-service")
	spans := rs.ScopeSpans().AppendEmpty().Spans()
	first := time.Now().Add(-time.Hour).Truncate(time.Second).Add(100 * time.Millisecond)
	for i, start := range []time.Time{first, first.Add(300 * time.Millisecond)} {
		span := spans.AppendEmpty()
		span.SetTraceID(pcommon.TraceID{0xB1})
		span.SetSpanID(pcommon.SpanID{0xB1, byte(i + 1)})
		span.SetName("bounded-operation")
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	}
	return trace
}

// buildSubSecondWindowTraces are two one-span traces of one service that start 100 ms and 600 ms
// into the second that starts at base, so that a search window inside that second can hold either
// trace alone. The offsets are whole milliseconds, because some backends compare start times in
// milliseconds.
func buildSubSecondWindowTraces(base time.Time) []ptrace.Traces {
	traces := make([]ptrace.Traces, 0, 2)
	for i, offset := range []time.Duration{100 * time.Millisecond, 600 * time.Millisecond} {
		trace := ptrace.NewTraces()
		rs := trace.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, subSecondWindowService)
		span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(pcommon.TraceID{0x5B, byte(i + 1)})
		span.SetSpanID(pcommon.SpanID{0x5B, byte(i + 1)})
		span.SetName("subsecond-window-operation")
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(base.Add(offset)))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(base.Add(offset + time.Millisecond)))
		traces = append(traces, trace)
	}
	return traces
}

// buildCrossServiceTraces are two traces of different services carrying one shared attribute, so
// that a search on the attribute alone must return both.
func buildCrossServiceTraces() []ptrace.Traces {
	traces := make([]ptrace.Traces, 0, 2)
	for i, service := range []string{"cross-service-a", "cross-service-b"} {
		trace := ptrace.NewTraces()
		rs := trace.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, service)
		span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(pcommon.TraceID{byte(i + 1), 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
		span.SetSpanID(pcommon.SpanID{byte(i + 1), 2, 3, 4, 5, 6, 7, 8})
		span.SetName("cross-service-op")
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Now().Add(time.Millisecond)))
		span.Attributes().PutStr(crossServiceMarker, "yes")
		traces = append(traces, trace)
	}
	return traces
}

// nonFiniteAttributes are the double attributes the non-finite trace carries at every level,
// by key. A backend that encodes a double as JSON has to spell these specially, because JSON has
// no token for them, and a backend that stores them as text has to parse them back.
var nonFiniteAttributes = map[string]float64{
	"double.nan":     math.NaN(),
	"double.pos-inf": math.Inf(1),
	"double.neg-inf": math.Inf(-1),
}

func putNonFiniteAttributes(attrs pcommon.Map) {
	for key, value := range nonFiniteAttributes {
		attrs.PutDouble(key, value)
	}
}

// buildNonFiniteTrace is a single span under its own service, carrying the non-finite doubles
// on the resource, on the span and on one event.
func buildNonFiniteTrace() ptrace.Traces {
	trace := ptrace.NewTraces()
	rs := trace.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, nonFiniteService)
	putNonFiniteAttributes(rs.Resource().Attributes())
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID{0xF1})
	span.SetSpanID(pcommon.SpanID{0xF1, 1})
	span.SetName("non-finite-operation")
	start := time.Now().Add(-time.Hour)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	putNonFiniteAttributes(span.Attributes())
	event := span.Events().AppendEmpty()
	event.SetName("non-finite-event")
	event.SetTimestamp(span.StartTimestamp())
	putNonFiniteAttributes(event.Attributes())
	return trace
}

// buildSummaryTrace returns the trace whose summary testFindTraceSummaries expects. Only the two
// spans of summary-service-a match the search, which fails a reader that summarizes the matching
// spans and not the trace. The root is not the first row, does not have the lowest span ID and
// is not the earliest span, and the orphan span starts first and ends last, which fails a reader
// that takes the root or a timestamp from the span that is first by position, by ID or by start
// time alone.
func buildSummaryTrace(base time.Time) ptrace.Traces {
	trace := ptrace.NewTraces()
	// Every child lies within its parent, so the clock-skew adjuster of jaeger-query moves no span.
	for _, fixture := range []struct {
		service  string
		name     string
		id       pcommon.SpanID
		parent   pcommon.SpanID
		start    time.Duration
		duration time.Duration
		status   ptrace.StatusCode
	}{
		{
			service:  "summary-service-c",
			name:     "summary-late-root",
			id:       pcommon.SpanID{0x5A, 1},
			start:    6 * time.Second,
			duration: time.Second,
		},
		{
			service:  "summary-service-a",
			name:     "summary-child",
			id:       pcommon.SpanID{0x5A, 4},
			parent:   summaryRootSpanID,
			start:    3 * time.Second,
			duration: time.Second,
			status:   ptrace.StatusCodeError,
		},
		{
			service:  "summary-service-b",
			name:     "summary-root",
			id:       summaryRootSpanID,
			start:    2 * time.Second,
			duration: 10 * time.Second,
		},
		{
			service:  "summary-service-c",
			name:     "summary-orphan",
			id:       pcommon.SpanID{0x5A, 2},
			parent:   summaryAbsentSpanID,
			start:    time.Second,
			duration: 22 * time.Second,
			status:   ptrace.StatusCodeError,
		},
		{
			service:  "summary-service-a",
			name:     "summary-child",
			id:       pcommon.SpanID{0x5A, 5},
			parent:   summaryRootSpanID,
			start:    4 * time.Second,
			duration: time.Second,
		},
	} {
		rs := trace.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, fixture.service)
		span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(summaryTraceID)
		span.SetSpanID(fixture.id)
		span.SetParentSpanID(fixture.parent)
		span.SetName(fixture.name)
		span.Status().SetCode(fixture.status)
		start := base.Add(fixture.start)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(fixture.duration)))
	}
	return trace
}

// buildPaginationTraces returns the traces that assertPagination pages through. Every span matches
// the search. The trace with two spans is ordered by its later span, and its earlier span
// starts before the second-oldest trace, so a trace search that resumes by comparing span rows
// with the cursor, and not traces, returns the trace a second time.
func buildPaginationTraces() map[string]ptrace.Traces {
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	traces := make(map[string]ptrace.Traces)
	for _, fixture := range []struct {
		name    string
		starts  []time.Duration
		traceID byte
	}{
		{
			name:    "oldest",
			starts:  []time.Duration{time.Second},
			traceID: 1,
		},
		{
			name:    "second-oldest",
			starts:  []time.Duration{2 * time.Second},
			traceID: 2,
		},
		{
			name:    "tied-lower-id",
			starts:  []time.Duration{3 * time.Second},
			traceID: 3,
		},
		{
			name:    "tied-higher-id",
			starts:  []time.Duration{3 * time.Second},
			traceID: 4,
		},
		{
			name:    "newest",
			starts:  []time.Duration{4 * time.Second},
			traceID: 5,
		},
		{
			name:    "two-spans",
			starts:  []time.Duration{2500 * time.Millisecond, 1500 * time.Millisecond},
			traceID: 6,
		},
	} {
		trace := ptrace.NewTraces()
		rs := trace.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, "pagination-service")
		for i, offset := range fixture.starts {
			span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
			span.SetTraceID(pcommon.TraceID{0xE1, fixture.traceID})
			span.SetSpanID(pcommon.SpanID{byte(i + 1)})
			span.SetName("pagination-operation")
			start := base.Add(offset)
			span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
			span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
		}
		traces[fixture.name] = trace
	}
	return traces
}

// buildSearchTimeRangeTraces puts the spans outside the range a millisecond from a bound, which
// is the coarsest unit that a backend stores a start time in. Both bounds are whole seconds, so
// each is a whole unit of every backend and no backend rounds it.
func buildSearchTimeRangeTraces() map[string]ptrace.Traces {
	lowerBound := time.Now().Add(-time.Hour).Truncate(time.Second)
	upperBound := lowerBound.Add(10 * time.Second)
	traces := make(map[string]ptrace.Traces)
	for _, fixture := range []struct {
		name    string
		start   time.Time
		traceID byte
	}{
		{name: "before-lower", start: lowerBound.Add(-time.Millisecond), traceID: 1},
		{name: "on-lower", start: lowerBound, traceID: 2},
		{name: "inside", start: lowerBound.Add(5 * time.Second), traceID: 3},
		{name: "on-upper", start: upperBound, traceID: 4},
		{name: "after-upper", start: upperBound.Add(time.Millisecond), traceID: 5},
	} {
		traces[fixture.name] = buildOneSpanTrace(
			searchTimeRangeService,
			"search-time-range-operation",
			pcommon.TraceID{0xE3, fixture.traceID},
			fixture.start,
		)
	}
	return traces
}

// buildOneSpanTrace returns a trace of one span that lasts a millisecond.
func buildOneSpanTrace(service, operation string, traceID pcommon.TraceID, start time.Time) ptrace.Traces {
	trace := ptrace.NewTraces()
	rs := trace.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, service)
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(pcommon.SpanID{1})
	span.SetName(operation)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	return trace
}

// buildIdempotencyTrace builds one trace of three spans: two that share a span ID, as a client
// and a server span of one request do, and one with its own ID. The shared spans start a
// millisecond apart, so a backend that keys a span by its ID and start time keeps both, while
// a retried span, which repeats its start time exactly, lands on its own key again.
func buildIdempotencyTrace() ptrace.Traces {
	trace := ptrace.NewTraces()
	rs := trace.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, idempotencyService)
	ss := rs.ScopeSpans().AppendEmpty()
	ss.Scope().SetName("idempotency-scope")

	var traceID pcommon.TraceID
	traceID[15] = 0x42
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	add := func(id byte, name string, kind ptrace.SpanKind, offset time.Duration) {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(traceID)
		var spanID pcommon.SpanID
		spanID[7] = id
		span.SetSpanID(spanID)
		span.SetName(name)
		span.SetKind(kind)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start.Add(offset)))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(offset + time.Second)))
	}
	add(1, "shared", ptrace.SpanKindServer, 0)
	add(1, "shared", ptrace.SpanKindClient, time.Millisecond)
	add(2, "unique", ptrace.SpanKindInternal, time.Second)
	return trace
}

// idempotencySubTrace returns the spans of trace at indexes, with their resource and scope. The
// idempotency trace has one resource and one scope holding its three spans.
func idempotencySubTrace(trace ptrace.Traces, indexes ...int) ptrace.Traces {
	out := ptrace.NewTraces()
	srcRS := trace.ResourceSpans().At(0)
	dstRS := out.ResourceSpans().AppendEmpty()
	srcRS.Resource().CopyTo(dstRS.Resource())
	srcSS := srcRS.ScopeSpans().At(0)
	dstSS := dstRS.ScopeSpans().AppendEmpty()
	srcSS.Scope().CopyTo(dstSS.Scope())
	for _, i := range indexes {
		srcSS.Spans().At(i).CopyTo(dstSS.Spans().AppendEmpty())
	}
	return out
}

// All returns every trace in the corpus, in the order the write phase writes them.
func (c *Corpus) All() []ptrace.Traces {
	all := []ptrace.Traces{c.Example}
	if c.hasLarge {
		all = append(all, c.Large)
	}
	if c.hasDuplicates {
		all = append(all, c.Duplicates)
	}
	// A corpus built by hand, as the unit tests of this package do, may leave Bounded unset.
	if c.Bounded != (ptrace.Traces{}) {
		all = append(all, c.Bounded)
	}
	all = append(all, c.SubSecondWindow...)
	all = append(all, c.CrossService...)
	if c.hasNonFinite {
		all = append(all, c.NonFinite)
	}
	all = append(all, c.SpanOrdering...)
	if c.hasIdempotency {
		all = append(all, c.Idempotency)
	}
	// A corpus built by hand may leave Summary unset, like Bounded.
	if c.Summary != (ptrace.Traces{}) {
		all = append(all, c.Summary)
	}
	for _, name := range slices.Sorted(maps(c.Pagination)) {
		all = append(all, c.Pagination[name])
	}
	for _, name := range slices.Sorted(maps(c.SearchTimeRange)) {
		all = append(all, c.SearchTimeRange[name])
	}
	for _, name := range slices.Sorted(maps(c.QueryTraces)) {
		all = append(all, c.QueryTraces[name])
	}
	for _, name := range slices.Sorted(maps(c.Filter)) {
		all = append(all, c.Filter[name])
	}
	return all
}

// Services are the service names the corpus writes, sorted and deduplicated. GetServices asserts
// against this rather than a hardcoded list, so the assertion stays exact once the backend holds
// the whole corpus instead of one trace.
func (c *Corpus) Services() []string {
	seen := make(map[string]struct{})
	for _, trace := range c.All() {
		for i := 0; i < trace.ResourceSpans().Len(); i++ {
			attrs := trace.ResourceSpans().At(i).Resource().Attributes()
			if name, ok := attrs.Get(otelsemconv.ServiceNameKey); ok {
				seen[name.Str()] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// AbsentTraceID is an ID no trace in the corpus carries, for the assertion that a lookup of an
// unknown trace comes back empty. It is computed rather than hardcoded because three of the query
// fixtures do carry the all-but-last-byte-zero ID that assertion used to fabricate, which the
// per-test purge hid: the lookup ran when only one trace was in the backend.
func (c *Corpus) AbsentTraceID(t *testing.T) pcommon.TraceID {
	present := make(map[pcommon.TraceID]struct{})
	for _, trace := range c.All() {
		for _, span := range jptrace.SpanIter(trace) {
			present[span.TraceID()] = struct{}{}
		}
	}
	for b := range 256 {
		var candidate pcommon.TraceID
		for i := range candidate {
			candidate[i] = byte(b)
		}
		if _, taken := present[candidate]; !taken {
			return candidate
		}
	}
	require.Fail(t, "no absent trace ID left to probe with")
	return pcommon.TraceID{}
}

// QueryExpectations resolves each search case to the traces it must return. A case naming a
// fixture the corpus does not hold fails here rather than as an empty comparison further along.
func (c *Corpus) QueryExpectations(t *testing.T) [][]ptrace.Traces {
	expectations := make([][]ptrace.Traces, 0, len(c.Queries))
	for _, queryCase := range c.Queries {
		var expected []ptrace.Traces
		for _, name := range queryCase.ExpectedFixtures {
			trace, ok := c.QueryTraces[name]
			require.True(t, ok, "no fixture named %q in the corpus", name)
			expected = append(expected, trace)
		}
		expectations = append(expectations, expected)
	}
	return expectations
}

// WriteCorpus writes the whole corpus and performs no reads, so that it can run as a phase of its
// own against a Jaeger binary that is stopped before anything reads the data back.
func (s *StorageIntegration) WriteCorpus(t *testing.T) {
	s.requireCorpus(t)
	traces := s.Corpus.All()
	t.Logf("Writing corpus: %d traces, %d spans", len(traces), spanCount(traces))
	for _, trace := range traces {
		s.writeTrace(t, trace)
	}
	if s.Corpus.hasIdempotency {
		s.writeIdempotencyRetries(t, s.Corpus.Idempotency)
	}
}

// writeIdempotencyRetries writes trace again after its first delivery, in
// split, reordered and recombined batches, so apart from the final exact repeat
// no retry repeats an insert block: block-level deduplication cannot be what
// collapses them, only the identity of the spans themselves can.
func (s *StorageIntegration) writeIdempotencyRetries(t *testing.T, trace ptrace.Traces) {
	s.writeTrace(t, idempotencySubTrace(trace, 1))    // [1]
	s.writeTrace(t, idempotencySubTrace(trace, 2, 0)) // [2 0]
	s.writeTrace(t, idempotencySubTrace(trace, 0))    // [0]
	s.writeTrace(t, idempotencySubTrace(trace, 2))    // [2]
	s.writeTrace(t, trace)                            // [0 1 2], the exact first batch
	s.writeTrace(t, ptrace.NewTraces())
}

// maps returns the keys of m. (slices.Sorted wants an iterator; this keeps the call sites short.)
func maps[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// skipsTest reports whether the backend has excused itself from the named test, matching a skip
// list entry the same way skipIfNeeded does — as a substring of the test's name.
func skipsTest(caps capabilities.Capabilities, name string) bool {
	for _, pat := range caps.SkipList() {
		if strings.Contains(name, pat) {
			return true
		}
	}
	return false
}
