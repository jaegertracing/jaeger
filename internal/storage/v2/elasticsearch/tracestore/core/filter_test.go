// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	esquery "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/snapshottest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
)

// The cases below are written with the Predicate builder wherever it can express them. These three
// helpers serve the handful that it cannot: an operator holding the wrong number or kind of
// arguments. The builder gives each operator its own method, so it has no way to say "eq with one
// operand", and it keeps the reference term private, so such a tree cannot be assembled from what a
// chain returns either — which is the builder working as intended, and why these cases go to the
// AST directly. A remote-storage client can still put one on the wire, so the reader is tested
// against them.
func spanAttr(name string) *expression.AttributeRef {
	return &expression.AttributeRef{Key: name, Level: expression.LevelSpan}
}

func scalar(value string) *expression.AnyValue {
	return &expression.AnyValue{Value: value}
}

func call(op expression.Operator, args ...expression.Expression) *expression.Call {
	return &expression.Call{Op: op, Args: args}
}

// TestFilterCapabilities pins what this reader declares it can serve, because the query
// service refuses a filter on the strength of that declaration alone: a level or operator
// missing here is one no caller can reach, and one listed here that buildFilterQuery cannot
// lower would reach the reader and fail late.
func TestFilterCapabilities(t *testing.T) {
	caps := FilterCapabilities()
	assert.Equal(t, []expression.Level{
		expression.LevelSpan,
		expression.LevelResource,
		expression.LevelEvent,
	}, caps.Levels)
	for _, op := range []expression.Operator{
		expression.OpAnd, expression.OpOr, expression.OpNot,
		expression.OpEq, expression.OpNe, expression.OpGt, expression.OpLt,
		expression.OpGte, expression.OpLte, expression.OpRegex, expression.OpExists,
		expression.OpIn, expression.OpNotIn,
	} {
		assert.True(t, caps.SupportsOperator(op), "expected %q to be declared", op)
	}
	assert.False(t, caps.SupportsOperator(expression.OpSome),
		"correlated matching over a span's events is not implemented")
	assert.False(t, caps.SupportsLevel(expression.LevelScope))
	assert.False(t, caps.SupportsLevel(expression.LevelLink))
}

// filterSnapshots is where the lowered form of each accepted case is committed, one file per case
// named after it, so a case that is renamed or deleted shows up as a snapshot nothing claims.
const filterSnapshots = "testdata/filter"

// TestBuildFilterQuery covers what this schema can answer, one predicate at a time. The queries are
// written with the Predicate builder a caller uses rather than as AST literals, so a case reads as
// the query it stands for; the few cases that need a tree the builder does not produce say so.
//
// The lowered query is compared against a committed snapshot, which is the convention in this
// package: the expected Elasticsearch JSON is large enough that inlining it hides the case.
func TestBuildFilterQuery(t *testing.T) {
	var p builder.Predicate
	tests := []struct {
		name   string
		filter *expression.Call
		// numericAttributes configures the typed-attribute mapping for this case, which is what
		// makes ordering an attribute servable (RFC 0015).
		numericAttributes bool
	}{
		{
			name:   "unqualified attribute searches the span and resource levels",
			filter: p.Attr("http.status_code").Eq("500"),
		},
		{
			name:   "span level searches only the span's own attributes",
			filter: p.Span().Attr("component").Eq("grpc"),
		},
		{
			name:   "resource level searches only the process attributes",
			filter: p.Resource().Attr("deployment.environment").Eq("staging"),
		},
		{
			name:   "event level has one location, so it needs no disjunction",
			filter: p.Event().Attr("exception.type").Eq("IOError"),
		},
		{
			name:   "event.name reads the logs.fields entry the write path stores it in",
			filter: p.Event().Name.Eq("exception"),
		},
		{
			name:   "span.name is the operation name",
			filter: p.Span().Name.Eq("/api/v3/traces"),
		},
		{
			name:   "gt on the span name compares lexicographically",
			filter: p.Span().Name.Gt("m"),
		},
		{
			name:   "gte on the span name compares lexicographically",
			filter: p.Span().Name.Gte("m"),
		},
		{
			name:   "lt on the span name compares lexicographically",
			filter: p.Span().Name.Lt("m"),
		},
		{
			name:   "lte on the span name compares lexicographically",
			filter: p.Span().Name.Lte("m"),
		},
		{
			name:   "gt on the event name compares lexicographically",
			filter: p.Event().Name.Gt("m"),
		},
		{
			name:   "gte on the event name compares lexicographically",
			filter: p.Event().Name.Gte("m"),
		},
		{
			name:   "lt on the event name compares lexicographically",
			filter: p.Event().Name.Lt("m"),
		},
		{
			name:   "lte on the event name compares lexicographically",
			filter: p.Event().Name.Lte("m"),
		},
		{
			name:   "resource.service is the service name",
			filter: p.Resource().Service.Eq("cart"),
		},
		{
			name:   "span.traceID is the top-level trace identifier keyword",
			filter: p.Span().TraceID.Eq("0af7651916cd43dd8448eb211c80319c"),
		},
		{
			name:   "span.spanID is the top-level span identifier keyword",
			filter: p.Span().SpanID.Eq("b7ad6b7169203331"),
		},
		{
			name:   "a regex on the trace identifier matches the keyword",
			filter: p.Span().TraceID.Matches("0af7.*"),
		},
		{
			name:   "an uppercase trace identifier is lowered to the hex the write path stores",
			filter: p.Span().TraceID.Eq("0AF7651916CD43DD8448EB211C80319C"),
		},
		{
			name:   "an uppercase span identifier is lowered in every member of in",
			filter: p.Span().SpanID.In("B7AD6B7169203331", "00F067AA0BA902B7"),
		},
		{
			name:   "an uppercase pattern on the trace identifier folds case to match the lowercase hex",
			filter: p.Span().TraceID.Matches("0AF7[A-F].*"),
		},
		{
			name:   "a shorthand in a pattern on the span identifier keeps its meaning",
			filter: p.Span().SpanID.Matches(`^\D+$`),
		},
		{
			name:   "in on the span identifier is a disjunction of term queries",
			filter: p.Span().SpanID.In("b7ad6b7169203331", "00f067aa0ba902b7"),
		},
		{
			name:   "not_in on the trace identifier requires the identifier to be present",
			filter: p.Span().TraceID.NotIn("0af7651916cd43dd8448eb211c80319c"),
		},
		{
			name:   "ne on the span identifier requires the identifier to be present",
			filter: p.Span().SpanID.Ne("b7ad6b7169203331"),
		},
		{
			name:   "exists on the trace identifier",
			filter: p.Span().TraceID.Exists(),
		},
		{
			name:   "exists on the span identifier",
			filter: p.Span().SpanID.Exists(),
		},
		{
			name:   "span.duration compares microseconds against a value carrying its unit",
			filter: p.Span().Duration.Gt("2s"),
		},
		{
			name:   "gte on the duration",
			filter: p.Span().Duration.Gte("1500ms"),
		},
		{
			name:   "lt on the duration",
			filter: p.Span().Duration.Lt("1m"),
		},
		{
			name:   "lte on the duration",
			filter: p.Span().Duration.Lte("500us"),
		},
		{
			name:   "eq on the duration",
			filter: p.Span().Duration.Eq("3s"),
		},
		{
			name:   "span.startTime compares epoch microseconds against a timestamp",
			filter: p.Span().StartTime.Gt("2020-01-02T03:04:05Z"),
		},
		{
			name:   "ne on the start time asks for spans that hold another start time",
			filter: p.Span().StartTime.Ne("2020-01-02T03:04:05Z"),
		},
		{
			name:   "exists on the start time",
			filter: p.Span().StartTime.Exists(),
		},
		{
			name:   "lte on the start time with a timestamp constant, which is what a finalized filter carries",
			filter: p.Span().StartTime.Lte(&expression.TimestampValue{Value: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)}),
		},
		{
			name:   "an instant before the epoch keeps a negative bound on the start time",
			filter: p.Span().StartTime.Lt(&expression.TimestampValue{Value: time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC)}),
		},
		{
			name:   "an instant past 2262 does not overflow the start time bound",
			filter: p.Span().StartTime.Gte(&expression.TimestampValue{Value: time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC)}),
		},
		{
			name:   "a negative duration keeps a negative bound",
			filter: p.Span().Duration.Lt(&expression.DurationValue{Value: -time.Second}),
		},
		{
			name:   "event.time compares epoch microseconds inside the nested logs",
			filter: p.Event().Time.Gt("2020-01-02T03:04:05Z"),
		},
		{
			name:   "lte on the event time with a timestamp constant",
			filter: p.Event().Time.Lte(&expression.TimestampValue{Value: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)}),
		},
		{
			name:   "eq on the event time keeps sub-second precision",
			filter: p.Event().Time.Eq("2020-01-02T03:04:05.123456Z"),
		},
		{
			name:   "exists on the event time",
			filter: p.Event().Time.Exists(),
		},
		{
			name:   "lt on the event time between two microseconds keeps the one below",
			filter: p.Event().Time.Lt("2020-01-02T03:04:05.123456500Z"),
		},
		{
			name:   "gte on the event time between two microseconds leaves out the one below",
			filter: p.Event().Time.Gte("2020-01-02T03:04:05.123456500Z"),
		},
		{
			name:   "gt on the event time between two microseconds leaves out the one below",
			filter: p.Event().Time.Gt("2020-01-02T03:04:05.123456500Z"),
		},
		{
			name:   "lte on the event time between two microseconds keeps the one below",
			filter: p.Event().Time.Lte("2020-01-02T03:04:05.123456500Z"),
		},
		{
			name:   "eq on the event time between two microseconds matches no event",
			filter: p.Event().Time.Eq("2020-01-02T03:04:05.123456500Z"),
		},
		{
			name:   "ne on the event time between two microseconds asks only for an event",
			filter: p.Event().Time.Ne("2020-01-02T03:04:05.123456500Z"),
		},
		{
			name:   "lt on the start time just before the epoch rounds the bound down",
			filter: p.Span().StartTime.Lt("1969-12-31T23:59:59.9999995Z"),
		},
		{
			name:   "lt on a negative duration between two microseconds rounds the bound down",
			filter: p.Span().Duration.Lt(&expression.DurationValue{Value: -1500 * time.Nanosecond}),
		},
		{
			name:   "gte on a duration between two microseconds leaves out the one below",
			filter: p.Span().Duration.Gte(&expression.DurationValue{Value: 1500 * time.Nanosecond}),
		},
		{
			name:   "ne on the event time asks for spans with an event at another time",
			filter: p.Event().Time.Ne("2020-01-02T03:04:05Z"),
		},
		{
			name:   "in on the event time matches an event at one of the instants",
			filter: p.Event().Time.In("2020-01-02T03:04:05Z", "2020-01-02T03:04:06Z"),
		},
		{
			name:   "an event time before the epoch keeps a negative bound",
			filter: p.Event().Time.Lt(&expression.TimestampValue{Value: time.Date(1969, 12, 31, 23, 59, 59, 0, time.UTC)}),
		},
		{
			name:   "a string constant against the operation name, which is what finalizing produces",
			filter: p.Span().Name.Eq(p.String("checkout")),
		},
		{
			name:   "a string constant against the service name",
			filter: p.Resource().Service.Eq(p.String("cart")),
		},
		{
			name:   "a string constant against the event name",
			filter: p.Event().Name.Eq(p.String("exception")),
		},
		{
			// A Go duration reaches the AST as the untyped constant "2s", so the typed constant
			// resolving produces is written out here.
			name:   "a duration constant, which is what a finalized filter carries",
			filter: p.Span().Duration.Gt(&expression.DurationValue{Value: 2 * time.Second}),
		},
		{
			name:   "regex matches anywhere in the value, which this engine needs told",
			filter: p.Span().Name.Matches("GET .*"),
		},
		{
			name:   "regex anchored at the start drops the leading wildcard",
			filter: p.Span().Name.Matches("^GET"),
		},
		{
			name:   "regex anchored at the end drops the trailing wildcard",
			filter: p.Span().Name.Matches(`\.json$`),
		},
		{
			name:   "regex anchored at both ends keeps no wildcard",
			filter: p.Span().Name.Matches("^GET /api/[a-z]+$"),
		},
		{
			name:   "an escaped dollar is a literal and keeps both wildcards",
			filter: p.Span().Attr("http.route").Matches(`GET\$`),
		},
		{
			name:   "regex folding case writes each letter as the class of its case equivalents",
			filter: p.Span().Name.Matches("(?i)get"),
		},
		{
			name:   "regex folding case and anchored at both ends, with a range folded into both cases",
			filter: p.Span().Attr("http.route").Matches("(?i)^/api/users/[a-z]+$"),
		},
		{
			name:   "a fold on one branch of an alternation",
			filter: p.Span().Name.Matches("get|(?i)post"),
		},
		{
			name:   "a non-capturing group",
			filter: p.Span().Name.Matches("(?:GET|POST) /api"),
		},
		{
			name:   "a Perl shorthand is written as the class it stands for",
			filter: p.Span().Attr("http.status_code").Matches(`^5\d\d$`),
		},
		{
			name:   "a negated class",
			filter: p.Span().Name.Matches("GET /[^/]+$"),
		},
		{
			name:   "regex on an attribute reaches every location the attribute lives in",
			filter: p.Span().Attr("http.route").Matches("/api/.*"),
		},
		{
			name:   "an escaped punctuation character, which both dialects read the same way",
			filter: p.Span().Attr("http.route").Matches(`/cart\.json`),
		},
		{
			name:   "an escaped backslash, which does not escape what follows it",
			filter: p.Span().Attr("http.route").Matches(`a\\d`),
		},
		{
			name:   "an alternation is grouped, so the wildcards apply to the whole pattern",
			filter: p.Span().Attr("http.route").Matches("cart|checkout"),
		},
		{
			name:   "exists tests the key alone",
			filter: p.Event().Attr("exception.stacktrace").Exists(),
		},
		{
			name:   "exists on an attribute tests the key in every location it may live in",
			filter: p.Span().Attr("http.route").Exists(),
		},
		{
			name:   "exists on event.name tests the key the write path stores it under",
			filter: p.Event().Name.Exists(),
		},
		{
			name:   "exists on a built-in field tests its own field",
			filter: p.Span().Duration.Exists(),
		},
		{
			name:   "exists on the operation name",
			filter: p.Span().Name.Exists(),
		},
		{
			name:   "exists on the service name",
			filter: p.Resource().Service.Exists(),
		},
		{
			name:   "and becomes the must clause",
			filter: p.And(p.Resource().Service.Eq("cart"), p.Span().Duration.Gt("2s")),
		},
		{
			// A one-argument conjunction is not a filter a caller can send through the query
			// service, which validates arity first, and the builder collapses it to the predicate
			// it wraps, so it is written out here. It can still arrive from a remote-storage
			// client, and it means that predicate.
			name: "a conjunction of one predicate is that predicate",
			filter: &expression.Call{
				Op:   expression.OpAnd,
				Args: []expression.Expression{p.Resource().Service.Eq("cart")},
			},
		},
		{
			name:   "or becomes the should clause",
			filter: p.Or(p.Resource().Service.Eq("cart"), p.Resource().Service.Eq("checkout")),
		},
		{
			name:   "not becomes the must_not clause, which also matches a span missing the reference",
			filter: p.Not(p.Resource().Service.Eq("healthcheck")),
		},
		{
			name: "nesting composes to nested bool queries",
			filter: p.And(
				p.Resource().Service.Eq("cart"),
				p.Or(
					p.Span().Name.Eq("a"),
					p.Not(p.Span().Name.Eq("b")),
				),
			),
		},
		{
			name:   "ne requires the reference to be present, so an absent one does not match",
			filter: p.Event().Attr("exception.type").Ne("IOError"),
		},
		{
			name:   "ne on a built-in field guards on the field's own presence",
			filter: p.Resource().Service.Ne("cart"),
		},
		{
			name:   "in is the disjunction of equalities it stands for",
			filter: p.Resource().Service.In("cart", "checkout"),
		},
		{
			name:   "a single-member list needs no disjunction",
			filter: p.Resource().Service.In("cart"),
		},
		{
			name:   "not_in requires the reference to be present, like ne",
			filter: p.Resource().Service.NotIn("cart", "checkout"),
		},
		{
			// The lowering is the disjunction of equalities the membership stands for, and each
			// element is compared as text, because this schema writes every attribute value as a
			// keyword. A list with no type and a list declaring string therefore ask for the same
			// comparison (the next case); a numeric or boolean element type is refused.
			name:   "membership against an attribute is the disjunction of equalities it stands for",
			filter: p.Span().Attr("http.method").In("GET", "POST"),
		},
		{
			name:   "a list declaring string, beside an attribute this schema matches as text",
			filter: p.Span().Attr("http.method").In(p.List(expression.ValueTypeString, "GET")),
		},
		{
			// The legacy tag search carried a map of strings, so a string constant matched a value
			// of any stored type. A declared string asks for that same comparison, the only one
			// this schema performs on an attribute.
			name:   "a string constant, beside an attribute this schema matches as text",
			filter: p.Span().Attr("http.route").Eq(p.String("/cart")),
		},
		{
			name:   "not_in against an attribute requires the attribute to be present",
			filter: p.Span().Attr("http.method").NotIn("GET"),
		},
		{
			name:   "membership against an unqualified attribute searches both levels",
			filter: p.Attr("http.method").In("GET"),
		},
		{
			name:   "error=true matches the tag the write path records",
			filter: p.Span().Attr("error").Eq("true"),
		},
		{
			name:   "error=false excludes error=true, because a span that succeeded carries no tag",
			filter: p.Span().Attr("error").Eq("false"),
		},
		{
			name:   "an unqualified error=0 is read the same way as error=false",
			filter: p.Attr("error").Eq("0"),
		},
		{
			name:   "a non-boolean error value keeps its literal match",
			filter: p.Span().Attr("error").Eq("oops"),
		},
		{
			name:   "an error tag at the resource level is an ordinary attribute",
			filter: p.Resource().Attr("error").Eq("false"),
		},
		{
			name:              "ordering an attribute ranges over its numeric sub-field",
			filter:            p.Span().Attr("http.response.size").Gt("500"),
			numericAttributes: true,
		},
		{
			name:              "ordering an unqualified attribute ranges over every location it lives in",
			filter:            p.Attr("retry.count").Gte("3"),
			numericAttributes: true,
		},
		{
			name:              "lt on an attribute",
			filter:            p.Span().Attr("queue.depth").Lt("10"),
			numericAttributes: true,
		},
		{
			name:              "lte on an attribute",
			filter:            p.Event().Attr("payload.bytes").Lte("2048"),
			numericAttributes: true,
		},
		{
			name:              "a fractional bound is compared as written",
			filter:            p.Span().Attr("sampler.param").Gt("0.001"),
			numericAttributes: true,
		},
	}
	claimed := make(map[string]bool, len(tests))
	withSpanReader(t, func(r *spanReaderTest) {
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				r.reader.numericAttributes = test.numericAttributes
				query, err := r.reader.buildFilterQuery(test.filter)
				require.NoError(t, err)
				source, err := query.Source()
				require.NoError(t, err)
				got, err := json.MarshalIndent(source, "", "  ")
				require.NoError(t, err)
				snapshottest.Assert(t, filterSnapshots+"/"+snapshotName(test.name), string(got))
			})
			claimed[snapshotName(test.name)+".json"] = true
		}
	})
	assertEverySnapshotIsClaimed(t, filterSnapshots, claimed)
}

// snapshotName turns a case name into the file name holding its lowered query.
func snapshotName(testName string) string {
	var name strings.Builder
	for _, r := range strings.ToLower(testName) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			name.WriteRune(r)
		case name.Len() > 0 && !strings.HasSuffix(name.String(), "_"):
			name.WriteRune('_')
		default:
			// Leading and repeated punctuation contribute nothing.
		}
	}
	return strings.TrimSuffix(name.String(), "_")
}

// assertEverySnapshotIsClaimed fails on a snapshot file no case asked for, which is what a renamed
// or deleted case leaves behind. snapshottest's own orphan check cannot see these, because it looks
// for other spellings of the one subject it was asked about rather than at the directory.
// Regenerating removes them instead of reporting them.
func assertEverySnapshotIsClaimed(t *testing.T, dir string, claimed map[string]bool) {
	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "reading %s", dir)
	for _, entry := range entries {
		if claimed[entry.Name()] {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if snapshottest.Regenerate {
			require.NoError(t, os.Remove(path))
			continue
		}
		assert.Fail(t, "stale snapshot",
			"%s belongs to no test case; run REGENERATE_SNAPSHOTS=true to remove it", path)
	}
}

// TestBuildFilterQueryRefused covers what this schema cannot answer. Every case is refused
// rather than approximated, and each refusal is one of the two sentinels the API layers turn
// into a 400 — ErrFilterUnsupported for a predicate this backend cannot serve,
// ErrFilterInvalid for one that is malformed however it is served.
//
// A predicate the builder can write is written with it. The rest are trees the builder will not
// produce — a typed constant, a malformed one, or an operator given the wrong arguments — and are
// written out term by term, which is also what a remote client can put on the wire.
func TestBuildFilterQueryRefused(t *testing.T) {
	var p builder.Predicate
	tests := []struct {
		name    string
		filter  *expression.Call
		wantErr error
		wantMsg string
		// numericAttributes configures the typed-attribute mapping, for a refusal that only
		// arises once ordering an attribute is servable at all.
		numericAttributes bool
	}{
		{
			name:    "the scope level is folded into the span's own tags",
			filter:  p.Scope().Attr("otel.scope.name").Eq("lib"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `does not index the "scope" level`,
		},
		{
			name:    "link attributes are not indexed at all",
			filter:  p.Link().Attr("k").Eq("v"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `does not index the "link" level`,
		},
		{
			name:    "a built-in field this schema has no field for",
			filter:  p.Span().Kind.Eq("server"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `built-in field "kind" of the "span" level`,
		},
		{
			name:    "the trace identifier is a keyword, so it carries no order",
			filter:  p.Span().TraceID.Gt("0af7651916cd43dd8448eb211c80319c"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `indexes "traceID" as a keyword rather than a number`,
		},
		{
			name:    "the span identifier is a keyword, so it carries no order",
			filter:  p.Span().SpanID.Lte("b7ad6b7169203331"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `indexes "spanID" as a keyword rather than a number`,
		},
		{
			name:    "exists on a built-in field this schema has no field for",
			filter:  p.Link().TraceID.Exists(),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `built-in field "traceID" of the "link" level`,
		},
		{
			name:    "ordering an attribute without the typed index",
			filter:  p.Span().Attr("http.response.size").Gt("500"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `indexes "http.response.size" as a keyword rather than a number, so it cannot evaluate "gt" on it; set indices.spans.numeric_attributes`,
		},
		{
			name:    "ordering the service name",
			filter:  p.Resource().Service.Gt("m"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `indexes "service" as a keyword rather than a number`,
		},
		{
			name:    "a pattern over the duration, which is a number",
			filter:  p.Span().Duration.Matches("2.*"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `operator "regex" on a duration`,
		},
		{
			name:    "a constant that declares its type, which there is no typed storage to route to",
			filter:  p.Span().Attr("http.status_code").Eq(&expression.IntValue{Value: 500}),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "an integer constant declares a type",
		},
		{
			name:    "two references, which this engine would need a script to compare",
			filter:  p.Span().Name.Eq(p.Span().Attr("http.route")),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `it evaluates "eq" against a constant only`,
		},
		{
			name:    "an anchor in the middle of the pattern",
			filter:  p.Span().Name.Matches("GET^x"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "an anchor is honored only as the first or the last element of the pattern",
		},
		{
			name:    "an anchor inside an alternation",
			filter:  p.Span().Name.Matches("^GET|POST"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "an anchor is honored only as the first or the last element of the pattern",
		},
		{
			name:    "a duration constant carrying nothing, which a finalized filter never holds",
			filter:  p.Span().Duration.Gt((*expression.DurationValue)(nil)),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a duration constant declares a type",
		},
		{
			name:    "an untyped constant carrying nothing",
			filter:  p.Span().Duration.Gt((*expression.AnyValue)(nil)),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "that operand declares a type",
		},
		{
			name:    "a list where a comparison takes one value",
			filter:  p.Span().Attr("http.route").Eq(&expression.List{Values: []string{"/cart"}}),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "that operand declares a type",
		},
		{
			name:    "a list of doubles, refused for the reason a double constant is",
			filter:  p.Span().Attr("ratio").In(p.List(expression.ValueTypeDouble, 1.5)),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a floating-point constant declares a type",
		},
		{
			name:    "a list of booleans, refused the same way",
			filter:  p.Span().Attr("ok").In(p.List(expression.ValueTypeBool, true)),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a boolean constant declares a type",
		},
		{
			name:    "a timestamp constant against a field holding text",
			filter:  p.Span().Name.Eq(&expression.TimestampValue{Value: time.Unix(0, 0).UTC()}),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a timestamp constant declares a type",
		},
		{
			name:    "a pattern over the start time, which is a number",
			filter:  p.Span().StartTime.Matches("2020.*"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `operator "regex" on a timestamp`,
		},
		{
			name:    "a timestamp constant carrying nothing, which a finalized filter never holds",
			filter:  p.Span().StartTime.Gt((*expression.TimestampValue)(nil)),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a timestamp constant declares a type",
		},
		{
			name:    "an untyped constant carrying nothing where the start time belongs",
			filter:  p.Span().StartTime.Gt((*expression.AnyValue)(nil)),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "that operand declares a type",
		},
		{
			name:    "a boolean where the start time belongs",
			filter:  p.Span().StartTime.Gt(&expression.BoolValue{Value: true}),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a boolean constant declares a type",
		},
		{
			name:    "a pattern over the event time, which is a number",
			filter:  p.Event().Time.Matches("2020.*"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `operator "regex" on a timestamp`,
		},
		{
			name:    "a boolean where the event time belongs",
			filter:  p.Event().Time.Gt(&expression.BoolValue{Value: true}),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a boolean constant declares a type",
		},
		{
			name:    "a timestamp constant carrying nothing where the event time belongs",
			filter:  p.Event().Time.Gt((*expression.TimestampValue)(nil)),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a timestamp constant declares a type",
		},
		{
			name:    "a boolean where the duration belongs",
			filter:  p.Span().Duration.Gt(&expression.BoolValue{Value: true}),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "a boolean constant declares a type",
		},
		{
			name:    "a typed list, whose type applies to every member",
			filter:  p.Span().Attr("http.status_code").In(p.List(expression.ValueTypeInt, 500)),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: "an integer constant declares a type",
		},
		{
			name:    "the some quantifier, whose correlated matching is not implemented",
			filter:  p.Some(p.Event(), p.Event().Name.Eq("exception")),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `operator "some"`,
		},
		{
			name:    "an operator this build does not know",
			filter:  p.Compare("json_extract", p.Span().Attr("input"), "$.a"),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `operator "json_extract"`,
		},
		{
			name:    "comparing two values read off the same span, which would need a script",
			filter:  p.Span().Attr("enduser.id").Ne(p.Resource().Attr("enduser.id")),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `evaluates "ne" against a constant only`,
		},
		{
			// Compare routes membership through a list, so the builder cannot put a lone constant
			// where in expects one.
			name: "membership against something other than a list",
			filter: call(expression.OpIn,
				&expression.FieldRef{Name: expression.ResourceFieldService, Level: expression.LevelResource},
				scalar("cart")),
			wantErr: tracestore.ErrFilterUnsupported,
			wantMsg: `evaluates "in" against a constant only`,
		},
		{
			name:    "a start time value that is not a timestamp",
			filter:  p.Span().StartTime.Gt("yesterday"),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"yesterday" is not a timestamp such as`,
		},
		{
			name:    "an event time that is not a timestamp",
			filter:  p.Event().Time.Gt("yesterday"),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"yesterday" is not a timestamp such as`,
		},
		{
			name:    "a duration value with no unit",
			filter:  p.Span().Duration.Gt("2"),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"2" is not a duration such as "2s"`,
		},
		{
			// ne builds the presence test before the comparison, so this reaches the second of
			// the two and is refused by it.
			name:    "a duration value with no unit, negated",
			filter:  p.Span().Duration.Ne("2"),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"2" is not a duration such as "2s"`,
		},
		{
			name:    "a list member that is not a duration",
			filter:  p.Span().Duration.NotIn("2s", "later"),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `invalid duration "later"`,
		},
		{
			name:    "a comparison with the wrong number of arguments",
			filter:  call(expression.OpEq, spanAttr("k")),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"eq" cannot take 1 arguments`,
		},
		{
			name: "not, which negates exactly one predicate",
			filter: call(expression.OpNot,
				call(expression.OpEq, spanAttr("a"), scalar("1")),
				call(expression.OpEq, spanAttr("b"), scalar("2"))),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"not" cannot take 2 arguments`,
		},
		{
			name:    "a combinator with no arguments",
			filter:  call(expression.OpAnd),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"and" cannot take 0 arguments`,
		},
		{
			name:    "a combinator given a value where a predicate belongs",
			filter:  call(expression.OpAnd, spanAttr("k"), scalar("v")),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"and" combines predicates, not values`,
		},
		{
			// A nil *expression.Call still asserts ok as a *expression.Call in a type switch, so
			// this reaches a different line than the case above despite refusing for the same
			// reason. ValidateFilter already refuses a filter built this way (TestCombineFlattens
			// in the builder's own tests), but this reader has to refuse it independently too: its
			// own doc comment says a remote-storage client can reach it without that check.
			name:    "a combinator given a nil predicate where a predicate belongs",
			filter:  call(expression.OpAnd, call(expression.OpEq, spanAttr("k"), scalar("v")), (*expression.Call)(nil)),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"and" combines predicates, not values`,
		},
		{
			name:    "exists given a constant, which reads nothing off the span",
			filter:  call(expression.OpExists, scalar("k")),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"exists" reads a value on the span`,
		},
		{
			name:    "exists with the wrong number of arguments",
			filter:  call(expression.OpExists, spanAttr("a"), spanAttr("b")),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"exists" cannot take 2 arguments`,
		},
		{
			name:    "membership against an empty list, which nothing can satisfy",
			filter:  p.Compare(expression.OpIn, p.Resource().Service, &expression.List{}),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"in" compares against an empty list`,
		},
		{
			name: "membership with the wrong number of arguments",
			filter: call(expression.OpNotIn,
				&expression.List{Values: []string{"a"}}),
			wantErr: tracestore.ErrFilterInvalid,
			wantMsg: `"not_in" cannot take 1 arguments`,
		},
		{
			name:              "ordering an attribute against a bound that is not a number",
			filter:            p.Span().Attr("retry.count").Gt("soon"),
			wantErr:           tracestore.ErrFilterInvalid,
			wantMsg:           `"gt" on "retry.count" compares against a number, and "soon" is not one`,
			numericAttributes: true,
		},
		{
			name:              "ordering an attribute against a bound that is not a finite number",
			filter:            p.Span().Attr("retry.count").Lt("NaN"),
			wantErr:           tracestore.ErrFilterInvalid,
			wantMsg:           `"lt" on "retry.count" compares against a number, and "NaN" is not one`,
			numericAttributes: true,
		},
		{
			name:              "ordering an attribute against an infinite bound",
			filter:            p.Span().Attr("retry.count").Gte("-Inf"),
			wantErr:           tracestore.ErrFilterInvalid,
			wantMsg:           `"gte" on "retry.count" compares against a number, and "-Inf" is not one`,
			numericAttributes: true,
		},
		{
			name:              "ordering an attribute against a bound that declares the string type",
			filter:            p.Span().Attr("retry.count").Gt(p.String("10")),
			wantErr:           tracestore.ErrFilterUnsupported,
			wantMsg:           `orders "retry.count" only as a number, so it cannot evaluate "gt" against a string constant`,
			numericAttributes: true,
		},
		{
			// ne builds the presence test first, so this reaches the comparison behind it.
			name:              "a negated comparison against a constant this schema cannot type",
			filter:            p.Span().Attr("retry.count").Ne(&expression.IntValue{Value: 3}),
			wantErr:           tracestore.ErrFilterUnsupported,
			wantMsg:           "an integer constant declares a type",
			numericAttributes: true,
		},
	}
	withSpanReader(t, func(r *spanReaderTest) {
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				r.reader.numericAttributes = test.numericAttributes
				query, err := r.reader.buildFilterQuery(test.filter)
				assert.Nil(t, query)
				require.ErrorIs(t, err, test.wantErr)
				assert.Contains(t, err.Error(), test.wantMsg)
			})
		}
	})
}

func TestTextValueMatchRefusesUnsupportedOperator(t *testing.T) {
	match, err := textValueMatch(
		expression.OpNe,
		reference{name: expression.SpanFieldName, level: expression.LevelSpan},
		"checkout",
	)
	assert.Nil(t, match)
	require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
	assert.Contains(t, err.Error(), `cannot evaluate "ne"`)
}

// TestBuildFindTraceIDsQueryWithFilter checks how the filter joins the search: as one more
// must clause beside the time range, which is the only other clause a filter query carries
// because the query service keeps the legacy predicate fields out of it.
func TestBuildFindTraceIDsQueryWithFilter(t *testing.T) {
	var p builder.Predicate
	withSpanReader(t, func(r *spanReaderTest) {
		start := time.Time{}
		end := time.Time{}.Add(time.Second)
		query, err := r.reader.buildFindTraceIDsQuery(dbmodel.TraceQueryParameters{
			StartTimeMin: start,
			StartTimeMax: end,
			Filter:       p.Resource().Service.Eq("cart"),
		})
		require.NoError(t, err)
		got, err := query.Source()
		require.NoError(t, err)
		want, err := esquery.NewBoolQuery().Must(
			r.reader.buildStartTimeQuery(start, end),
			esquery.NewTermQuery(serviceNameField, "cart"),
		).Source()
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

// TestFindTraceIDsRefusesUnservableFilter checks that a refusal reaches the caller instead of
// a search running without the predicate it could not lower, which would answer a different
// question than the one asked.
func TestFindTraceIDsRefusesUnservableFilter(t *testing.T) {
	var p builder.Predicate
	withSpanReader(t, func(r *spanReaderTest) {
		now := time.Now()
		_, err := r.reader.FindTraceIDs(context.Background(), dbmodel.TraceQueryParameters{
			StartTimeMin: now,
			StartTimeMax: now.Add(time.Hour),
			Filter:       p.Span().Kind.Eq("server"),
		})
		require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
	})
}

// TestBuildFilterQueryRefusalFromWithin checks that a refusal deep in the tree is the
// refusal the caller sees, rather than being lost as a partially built query.
func TestBuildFilterQueryRefusalFromWithin(t *testing.T) {
	var p builder.Predicate
	unservable := p.Link().Attr("k").Eq("v")
	servable := p.Resource().Service.Eq("cart")
	for _, filter := range []*expression.Call{
		p.And(servable, unservable),
		p.Or(servable, unservable),
		p.Not(unservable),
		p.And(servable, p.Or(servable, unservable)),
		// The negated leaves build the positive comparison and the presence test in turn, so
		// either of them can be the one that refuses.
		p.Link().Attr("k").Ne("v"),
		p.Link().Attr("k").NotIn("v"),
	} {
		withSpanReader(t, func(r *spanReaderTest) {
			query, err := r.reader.buildFilterQuery(filter)
			assert.Nil(t, query)
			require.ErrorIs(t, err, tracestore.ErrFilterUnsupported)
			assert.Contains(t, err.Error(), `does not index the "link" level`)
		})
	}
}
