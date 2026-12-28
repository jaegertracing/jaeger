// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// spanNames collects every span's name from a ptrace.Traces, across however
// many ResourceSpans/ScopeSpans it holds, for asserting on FindSpans results
// without caring how the store chose to group them.
func spanNames(td ptrace.Traces) []string {
	var names []string
	for _, rs := range td.ResourceSpans().All() {
		for _, ss := range rs.ScopeSpans().All() {
			for _, span := range ss.Spans().All() {
				names = append(names, span.Name())
			}
		}
	}
	return names
}

func writeTwoTraceStore(t *testing.T) (*Store, time.Time) {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	traces := ptrace.NewTraces()

	rs1 := traces.ResourceSpans().AppendEmpty()
	rs1.Resource().Attributes().PutStr("service.name", "frontend")
	ss1 := rs1.ScopeSpans().AppendEmpty()
	span1 := ss1.Spans().AppendEmpty()
	span1.SetTraceID(pcommon.TraceID{1})
	span1.SetSpanID(pcommon.SpanID{1})
	span1.SetName("GET /")
	span1.SetStartTimestamp(pcommon.NewTimestampFromTime(base))
	span1.SetEndTimestamp(pcommon.NewTimestampFromTime(base.Add(10 * time.Millisecond)))

	span2 := ss1.Spans().AppendEmpty()
	span2.SetTraceID(pcommon.TraceID{1})
	span2.SetSpanID(pcommon.SpanID{2})
	span2.SetParentSpanID(pcommon.SpanID{1})
	span2.SetName("call-backend")
	span2.SetStartTimestamp(pcommon.NewTimestampFromTime(base.Add(1 * time.Millisecond)))
	span2.SetEndTimestamp(pcommon.NewTimestampFromTime(base.Add(9 * time.Millisecond)))

	rs2 := traces.ResourceSpans().AppendEmpty()
	rs2.Resource().Attributes().PutStr("service.name", "backend")
	ss2 := rs2.ScopeSpans().AppendEmpty()
	span3 := ss2.Spans().AppendEmpty()
	span3.SetTraceID(pcommon.TraceID{2})
	span3.SetSpanID(pcommon.SpanID{3})
	span3.SetName("handle-request")
	span3.SetStartTimestamp(pcommon.NewTimestampFromTime(base.Add(24 * time.Hour)))
	span3.SetEndTimestamp(pcommon.NewTimestampFromTime(base.Add(24*time.Hour + 5*time.Millisecond)))

	require.NoError(t, store.WriteTraces(context.Background(), traces))
	return store, base
}

func TestFindSpans_MatchesAcrossTraces(t *testing.T) {
	store, _ := writeTwoTraceStore(t)

	filter := p.Compare(expression.OpRegex, p.Span().Name, p.String("^(GET /|handle-request)$"))

	var results []ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{Filter: filter}) {
		require.NoError(t, err)
		results = append(results, chunk.Results)
		assert.Empty(t, chunk.NextPageToken)
	}
	require.Len(t, results, 1)

	names := spanNames(results[0])
	assert.ElementsMatch(t, []string{"GET /", "handle-request"}, names,
		"a span-search result holds exactly the matching spans, from however many different traces")
}

func TestFindSpans_TimeRangeBound(t *testing.T) {
	store, base := writeTwoTraceStore(t)

	var results []ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{
		StartTimeMin: base.Add(-time.Minute),
		StartTimeMax: base.Add(time.Minute),
	}) {
		require.NoError(t, err)
		results = append(results, chunk.Results)
	}
	require.Len(t, results, 1)

	// Only the two spans on the first day fall in the bound; handle-request,
	// 24h later, does not.
	assert.ElementsMatch(t, []string{"GET /", "call-backend"}, spanNames(results[0]))
}

func TestFindSpans_NilFilterReturnsEverySpan(t *testing.T) {
	store, _ := writeTwoTraceStore(t)

	var results []ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{}) {
		require.NoError(t, err)
		results = append(results, chunk.Results)
	}
	require.Len(t, results, 1)
	assert.ElementsMatch(t, []string{"GET /", "call-backend", "handle-request"}, spanNames(results[0]))
}

func TestFindSpans_NoMatchesYieldsEmptyChunk(t *testing.T) {
	store, _ := writeTwoTraceStore(t)

	filter := p.Span().Name.Eq(p.String("nonexistent"))

	var results []ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{Filter: filter}) {
		require.NoError(t, err)
		results = append(results, chunk.Results)
	}
	require.Len(t, results, 1)
	assert.Empty(t, spanNames(results[0]))
}

// TestFindSpans_ResultIsIndependentOfStore proves the clone contract FindSpans
// shares with GetTraces/FindTraces: mutating what a caller received must not
// rewrite what the store holds for the next caller.
func TestFindSpans_ResultIsIndependentOfStore(t *testing.T) {
	store, _ := writeTwoTraceStore(t)

	var first ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{}) {
		require.NoError(t, err)
		first = chunk.Results
		break
	}
	require.Positive(t, first.ResourceSpans().Len())
	first.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).SetName("mutated")

	var second ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{}) {
		require.NoError(t, err)
		second = chunk.Results
		break
	}
	assert.NotContains(t, spanNames(second), "mutated")
}

// TestFindSpans_BytesAttributeIsIndependentOfStore pins the one field pdata's CopyTo shares with
// its source: a caller rewriting a bytes-valued attribute in a FindSpans result must not rewrite
// the stored span.
func TestFindSpans_BytesAttributeIsIndependentOfStore(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "checkout")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID{1})
	span.SetSpanID(pcommon.SpanID{1})
	span.Attributes().PutEmptyBytes("payload").FromRaw([]byte{1, 2, 3})
	require.NoError(t, store.WriteTraces(context.Background(), traces))

	payloadOf := func(td ptrace.Traces) pcommon.ByteSlice {
		v, ok := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes().Get("payload")
		require.True(t, ok)
		return v.Bytes()
	}
	first, err := jiter.CollectWithErrors(store.FindSpans(context.Background(), tracestore.SpanQueryParams{}))
	require.NoError(t, err)
	payloadOf(first[0].Results).SetAt(0, 9)

	second, err := jiter.CollectWithErrors(store.FindSpans(context.Background(), tracestore.SpanQueryParams{}))
	require.NoError(t, err)
	assert.Equal(t, []byte{1, 2, 3}, payloadOf(second[0].Results).AsRaw())
}

func TestFindSpans_CloneFailureIsReturned(t *testing.T) {
	store, _ := writeTwoTraceStore(t)
	orig := marshalTraces
	marshalTraces = func(ptrace.Traces) ([]byte, error) { return nil, assert.AnError }
	t.Cleanup(func() { marshalTraces = orig })

	_, err := jiter.CollectWithErrors(store.FindSpans(context.Background(), tracestore.SpanQueryParams{}))
	require.ErrorIs(t, err, assert.AnError)
}

// TestFindSpans_PreservesSchemaURLs pins that findSpans' result-copy path carries the schema
// URLs from the source ResourceSpans/ScopeSpans, not only the inner Resource/Scope: a match
// filtered on resource.schemaURL or scope.schemaURL, and a caller reading the field back off
// the result, both depend on it surviving the copy.
func TestFindSpans_PreservesSchemaURLs(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)

	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.SetSchemaUrl("https://opentelemetry.io/schemas/1.9.0")
	rs.Resource().Attributes().PutStr("service.name", "checkout")
	ss := rs.ScopeSpans().AppendEmpty()
	ss.SetSchemaUrl("https://opentelemetry.io/schemas/1.4.0")
	span := ss.Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID{1})
	span.SetSpanID(pcommon.SpanID{1})
	span.SetName("checkout-span")

	require.NoError(t, store.WriteTraces(context.Background(), traces))

	filter := p.Resource().SchemaURL.Eq(p.String("https://opentelemetry.io/schemas/1.9.0"))

	var results []ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{Filter: filter}) {
		require.NoError(t, err)
		results = append(results, chunk.Results)
	}
	require.Len(t, results, 1)
	require.Equal(t, 1, results[0].ResourceSpans().Len())
	resultRS := results[0].ResourceSpans().At(0)
	assert.Equal(t, "https://opentelemetry.io/schemas/1.9.0", resultRS.SchemaUrl())
	require.Equal(t, 1, resultRS.ScopeSpans().Len())
	assert.Equal(t, "https://opentelemetry.io/schemas/1.4.0", resultRS.ScopeSpans().At(0).SchemaUrl())
}

// TestFindSpans_InvalidFilterShapeReturnsError pins that a malformed filter is refused rather
// than silently under-matching: the query service already validates a filter's shape before a
// Reader ever sees it, but a remote-storage client can reach this store without that check.
func TestFindSpans_InvalidFilterShapeReturnsError(t *testing.T) {
	store, _ := writeTwoTraceStore(t)

	filter := &expression.Call{Op: expression.OpAnd} // and requires at least one argument

	var sawError bool
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{Filter: filter}) {
		if err != nil {
			sawError = true
			require.ErrorIs(t, err, tracestore.ErrFilterInvalid)
			continue
		}
		t.Fatalf("expected no successful chunk, got %d resource spans", chunk.Results.ResourceSpans().Len())
	}
	assert.True(t, sawError, "FindSpans must yield the shape error rather than an empty, error-free result")
}

// TestFindSpans_ShapedTagFindsTagOnAnyLevel pins that a legacy tag shaped into a filter finds the
// span that carries it on an event, a link or the instrumentation scope, as the trace-ID search
// does, and not only on the span or the resource. The tag sits on a different span in each case.
func TestFindSpans_ShapedTagFindsTagOnAnyLevel(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)

	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	newSpan := func(ss ptrace.ScopeSpans, name string, id byte) ptrace.Span {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(pcommon.TraceID{id})
		span.SetSpanID(pcommon.SpanID{id})
		span.SetName(name)
		return span
	}

	// Each scope holds one span, so a tag set on one scope cannot reach the spans of another.
	eventScope := rs.ScopeSpans().AppendEmpty()
	newSpan(eventScope, "on-event", 1).Events().AppendEmpty().Attributes().PutStr("error.kind", "timeout")

	linkScope := rs.ScopeSpans().AppendEmpty()
	newSpan(linkScope, "on-link", 2).Links().AppendEmpty().Attributes().PutStr("error.kind", "timeout")

	instrumentedScope := rs.ScopeSpans().AppendEmpty()
	instrumentedScope.Scope().Attributes().PutStr("error.kind", "timeout")
	newSpan(instrumentedScope, "on-scope", 3)

	untaggedScope := rs.ScopeSpans().AppendEmpty()
	newSpan(untaggedScope, "untagged", 4)

	require.NoError(t, store.WriteTraces(context.Background(), traces))

	attributes := pcommon.NewMap()
	attributes.PutStr("error.kind", "timeout")
	query := tracestore.TraceQueryParams{Attributes: attributes}.ToFilterShape()

	var results []ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{Filter: query.Filter}) {
		require.NoError(t, err)
		results = append(results, chunk.Results)
	}
	require.Len(t, results, 1)
	assert.ElementsMatch(t, []string{"on-event", "on-link", "on-scope"}, spanNames(results[0]),
		"a tag on any level of a span matches it, as the trace search matches it")
}

// TestFindSpans_ShapedVirtualTagMatchesStatusOnly pins that error=true matches the span whose status
// is Error, and not an OK span that has an event attribute named error, which is what the trace
// search does.
func TestFindSpans_ShapedVirtualTagMatchesStatusOnly(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)

	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	ss := rs.ScopeSpans().AppendEmpty()

	failed := ss.Spans().AppendEmpty()
	failed.SetTraceID(pcommon.TraceID{1})
	failed.SetSpanID(pcommon.SpanID{1})
	failed.SetName("failed")
	failed.Status().SetCode(ptrace.StatusCodeError)

	okWithEvent := ss.Spans().AppendEmpty()
	okWithEvent.SetTraceID(pcommon.TraceID{2})
	okWithEvent.SetSpanID(pcommon.SpanID{2})
	okWithEvent.SetName("ok-with-event")
	okWithEvent.Status().SetCode(ptrace.StatusCodeOk)
	okWithEvent.Events().AppendEmpty().Attributes().PutStr("error", "true")

	require.NoError(t, store.WriteTraces(context.Background(), traces))

	attributes := pcommon.NewMap()
	attributes.PutStr("error", "true")
	query := tracestore.TraceQueryParams{Attributes: attributes}.ToFilterShape()

	var results []ptrace.Traces
	for chunk, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{Filter: query.Filter}) {
		require.NoError(t, err)
		results = append(results, chunk.Results)
	}
	require.Len(t, results, 1)
	assert.ElementsMatch(t, []string{"failed"}, spanNames(results[0]))
}

func TestSearchCapabilities_DeclareSpanSearchAndFilter(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	caps, err := store.SearchCapabilities(context.Background())
	require.NoError(t, err)
	assert.True(t, caps.SpanSearch)
	require.NotNil(t, caps.Filter)
	assert.ElementsMatch(t, expression.Levels(), caps.Filter.Levels)
	assert.Subset(t, expression.Operators(), caps.Filter.Operators)
	assert.Len(t, caps.Filter.Operators, len(expression.Operators())-len(unsupportedOperators),
		"the store declares the vocabulary minus the operators it withholds")
	for _, op := range unsupportedOperators {
		assert.NotContains(t, caps.Filter.Operators, op, "the store does not evaluate %q yet", op)
	}
}

// TestDeclaredOperatorsAreEvaluated pins that the declared capabilities and the evaluator agree:
// every operator the store declares has a case in the validateFilterShape function, and every
// operator it withholds is refused by that function as unsupported. An operator with the wrong
// arguments is enough to tell the two apart, since only an unknown operator is refused that way.
func TestDeclaredOperatorsAreEvaluated(t *testing.T) {
	for _, op := range expression.Operators() {
		t.Run(string(op), func(t *testing.T) {
			err := validateFilterShape(&expression.Call{Op: op})
			if slices.Contains(unsupportedOperators, op) {
				require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
				return
			}
			assert.NotErrorIs(t, err, tracestore.ErrFilterUnsupported,
				"operator %q is declared but the store does not evaluate it", op)
		})
	}
}

// TestFindTraces_StructuredFilter pins that a TraceQueryParams.Filter reaches
// the same evaluator FindSpans uses: FindTraces looks for a trace with at
// least one matching span, not the matching spans themselves.
func TestFindTraces_StructuredFilter(t *testing.T) {
	store, _ := writeTwoTraceStore(t)

	filter := p.Span().Name.Eq(p.String("call-backend"))

	var traces []ptrace.Traces
	for batch, err := range store.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Filter:      filter,
		SearchDepth: 10,
	}) {
		require.NoError(t, err)
		traces = append(traces, batch...)
	}
	require.Len(t, traces, 1, "the whole trace containing the matching span, not just that span")

	names := spanNames(traces[0])
	assert.ElementsMatch(t, []string{"GET /", "call-backend"}, names,
		"FindTraces returns every span of a matched trace, unlike FindSpans")
}

func TestFindTraces_StructuredFilterNoMatch(t *testing.T) {
	store, _ := writeTwoTraceStore(t)

	filter := p.Span().Name.Eq(p.String("nonexistent"))

	var traces []ptrace.Traces
	for batch, err := range store.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Filter:      filter,
		SearchDepth: 10,
	}) {
		require.NoError(t, err)
		traces = append(traces, batch...)
	}
	assert.Empty(t, traces)
}

func TestFindSpans_UnhintedTimeConstants(t *testing.T) {
	store, base := writeTwoTraceStore(t)
	for _, tc := range []struct {
		name, field, value string
		want               []string
	}{
		{"duration", expression.SpanFieldDuration, "9ms", []string{"GET /"}},
		{"timestamp", expression.SpanFieldStartTime, base.Add(time.Hour).Format(time.RFC3339Nano), []string{"handle-request"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := tracestore.SpanQueryParams{Filter: p.Span().Field(tc.field).Gt(tc.value)}
			chunk, err := findSpansPage(t, store, query)
			require.NoError(t, err)
			assert.Equal(t, tc.want, spanNames(chunk.Results))
			assert.IsType(t, &expression.AnyValue{}, query.Filter.Args[1])
		})
	}
	_, err := findSpansPage(t, store, tracestore.SpanQueryParams{Filter: p.Span().Duration.Gt("invalid")})
	require.ErrorIs(t, err, tracestore.ErrFilterInvalid)
}
