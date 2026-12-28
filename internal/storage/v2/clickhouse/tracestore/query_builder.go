// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/xpdata"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

// marshalValueForQuery is a simpler wrapper around xpdata.JSONMarshaler.
// It can be overridden in tests to simulate marshaling errors.
var marshalValueForQuery = func(v pcommon.Value) (string, error) {
	m := &xpdata.JSONMarshaler{}
	b, err := m.MarshalValue(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// legacyAttributeLevels is the levels at which the legacy Attributes map searches an attribute,
// in the order the conditions are written.
var legacyAttributeLevels = []expression.Level{
	expression.LevelSpan,
	expression.LevelResource,
	expression.LevelScope,
	expression.LevelEvent,
	expression.LevelLink,
}

type typedAttributeValue struct {
	key       string
	value     any
	valueType pcommon.ValueType
}

// sqlBuilder assembles a statement clause by clause. Its methods write the fragments the
// query builders and the filter lowering share, each on its own indented line.
type sqlBuilder struct {
	strings.Builder
	attrBuilder attributeBuilder
	// quantifiedLevel is the level that a some operator quantifies over, the events or the
	// links, while the predicate of that operator is being written. A lambda then binds one
	// event or link to x, and a reference at that level reads x and does not search the array
	// again (RFC 0005 §5.5).
	quantifiedLevel expression.Level
	// attributeComparisons lists the comparisons that appendComparison wrote, in order. The
	// reader reports them after the statement is built; the builder itself reports nothing.
	attributeComparisons []attributeComparison
}

// arrayColumnToSearch returns the array column, events or links, that a condition on the
// level has to search for an event or a link. It returns an empty string for a level with
// one value per span, and for the level that a some operator quantifies over.
func (q *sqlBuilder) arrayColumnToSearch(level expression.Level) string {
	if level == q.quantifiedLevel {
		return ""
	}
	return AttributeGroup{Level: level}.arrayColumn()
}

// levelConditionSQL returns elementConditionSQL, a condition on one element of the level, as
// a condition on the span. An element is one event or one link (RFC 0005 §5.5), and the span
// passes when one of them passes. A span has one resource and one scope, so a condition on
// the span, the resource or the scope is returned unchanged. For the level that a some
// operator quantifies over, the condition is returned unchanged as well, because it is
// written inside the lambda of that operator.
func (q *sqlBuilder) levelConditionSQL(level expression.Level, elementConditionSQL string) string {
	arrayColumn := q.arrayColumnToSearch(level)
	if arrayColumn == "" {
		return elementConditionSQL
	}
	return elementLambdaOpenSQL() + elementConditionSQL + elementLambdaCloseSQL(arrayColumn)
}

// elementLambdaOpenSQL returns the start of the condition that one element of an array
// column passes the condition that follows, in which the lambda binds that element to x.
func elementLambdaOpenSQL() string {
	return "arrayExists(x -> "
}

// elementLambdaCloseSQL returns the end of the condition that elementLambdaOpenSQL() starts,
// which names the array column, events or links, that the lambda searches.
func elementLambdaCloseSQL(arrayColumn string) string {
	return ", s." + arrayColumn + ")"
}

// elementFieldSQL returns the field of the element that the lambda of elementLambdaOpenSQL()
// binds.
func elementFieldSQL(field string) string {
	return "x." + field
}

func (q *sqlBuilder) appendNewlineAndIndent(indent int) {
	q.WriteString("\n")
	for range indent {
		q.WriteString("\t")
	}
}

// appendClause starts a line and writes a top-level clause of the statement on it, such as
// WHERE or ORDER BY.
func (q *sqlBuilder) appendClause(clause string) {
	q.appendNewlineAndIndent(0)
	q.WriteString(clause)
}

// appendAnd writes cond as one more AND clause of a WHERE that already has a predicate.
func (q *sqlBuilder) appendAnd(cond string) {
	q.appendNewlineAndIndent(1)
	q.WriteString("AND ")
	q.WriteString(cond)
}

// appendTimeRange writes the start-time bounds of a search as a half-open range [from, to),
// skipping a zero bound. An upper bound past sql.MaxUnixNanoTime is also skipped, because
// every stored timestamp is strictly less than it whereas clamping to sql.MaxUnixNanoTime
// with '<' would exclude spans at sql.MaxUnixNanoTime.
func (q *sqlBuilder) appendTimeRange(args []any, from, to time.Time) []any {
	if to.After(sql.MaxUnixNanoTime) {
		to = time.Time{}
	}
	return q.appendTimeBounds(args, from, to, "<")
}

// appendInclusiveTimeRange writes the start-time bounds of a single-trace lookup as a closed
// interval [from, to], skipping a zero bound.
func (q *sqlBuilder) appendInclusiveTimeRange(args []any, from, to time.Time) []any {
	return q.appendTimeBounds(args, from, to, "<=")
}

func (q *sqlBuilder) appendTimeBounds(args []any, from, to time.Time, upperOp string) []any {
	if !from.IsZero() {
		q.appendAnd("s.start_time >= fromUnixTimestamp64Nano(?)")
		args = append(args, sql.TimeBoundUnixNano(from))
	}
	if !to.IsZero() {
		q.appendAnd("s.start_time " + upperOp + " fromUnixTimestamp64Nano(?)")
		args = append(args, sql.TimeBoundUnixNano(to))
	}
	return args
}

// appendSelectSpans writes the statement that reads spans, up to and including its FROM clause.
func (q *sqlBuilder) appendSelectSpans() {
	q.WriteString(q.attrBuilder.layout.selectSpansSQL())
}

func (r *Reader) buildGetTracesQuery(params tracestore.GetTraceParams) (string, []any) {
	q := r.newSQLBuilder()
	q.appendSelectSpans()
	q.appendClause("WHERE s.trace_id = ?")
	args := []any{params.TraceID}
	args = q.appendInclusiveTimeRange(args, params.Start, params.End)
	return q.String(), args
}

func (r *Reader) buildFindTracesQuery(traceIDs []tracestore.FoundTraceID) (string, []any) {
	q := r.newSQLBuilder()
	q.appendSelectSpans()
	args := q.appendWhereTraces(traceIDs)
	q.appendClause("ORDER BY s.trace_id")
	return q.String(), args
}

// appendWhereTraces writes the WHERE clause that selects every span of the given traces, each
// trace within its own bounds.
func (q *sqlBuilder) appendWhereTraces(traceIDs []tracestore.FoundTraceID) []any {
	q.appendClause("WHERE ")
	args := make([]any, 0, 3*len(traceIDs))
	for i, trace := range traceIDs {
		if i > 0 {
			q.WriteString(" OR ")
		}
		q.WriteString("(s.trace_id = ?")
		args = append(args, trace.TraceID.String())
		// Missing metadata leaves only this trace unbounded.
		if !trace.Start.IsZero() && !trace.End.IsZero() {
			// Positional time.Time arguments are truncated to seconds by clickhouse-go.
			q.WriteString(" AND s.start_time >= fromUnixTimestamp64Nano(?) AND s.start_time <= fromUnixTimestamp64Nano(?)")
			args = append(args, trace.Start.UnixNano(), trace.End.UnixNano())
		}
		q.WriteString(")")
	}
	return args
}

// searchDepth returns the largest number of traces that a search with query returns.
func (r *Reader) searchDepth(query tracestore.TraceQueryParams) (uint32, error) {
	depth := query.SearchDepth
	if depth == 0 {
		depth = r.config.DefaultSearchDepth
	}
	if depth > r.config.MaxSearchDepth {
		return 0, fmt.Errorf("search depth %d exceeds maximum allowed %d", depth, r.config.MaxSearchDepth)
	}
	return depth, nil
}

func (r *Reader) buildFindTraceIDsQuery(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) (*sqlBuilder, []any, error) {
	limit, err := r.searchDepth(query)
	if err != nil {
		return nil, nil, err
	}

	// Build the inner subquery that finds distinct trace IDs from spans.
	inner := r.newSQLBuilder()
	inner.WriteString(sql.SearchTraceIDsBase)
	args, err := r.appendTraceSearchConditions(ctx, inner, query)
	if err != nil {
		return nil, nil, err
	}

	inner.appendClause("LIMIT ?")
	args = append(args, limit)

	return inner, args, nil
}

// buildFindTraceIDPageQuery builds the statement that finds one page of trace IDs. The
// condition that skips the earlier pages is in HAVING, where it compares the latest start time
// among all the matching spans of a trace. In WHERE it would remove only the newest spans of a
// trace that an earlier page returned, and the older spans would put that trace on a later page
// again.
func (r *Reader) buildFindTraceIDPageQuery(
	ctx context.Context,
	query tracestore.TraceQueryParams,
	page pageRequest,
) (*sqlBuilder, []any, error) {
	q := r.newSQLBuilder()
	q.WriteString(sql.SelectTraceIDPage)
	args, err := r.appendTraceSearchConditions(ctx, q, query)
	if err != nil {
		return nil, nil, err
	}
	q.appendClause("GROUP BY s.trace_id")
	if page.after != nil {
		q.appendClause("HAVING ")
		args = q.appendContinuation(args, page.sort, page.after)
	}
	q.appendOrderBy(page.sort)
	q.appendClause("LIMIT ?")
	args = append(args, page.rowLimit())
	return q, args, nil
}

// appendTraceSearchConditions writes the conditions that a span must meet to match query, and
// returns their arguments. It writes each condition as an AND clause, so the statement must
// already have a WHERE with a predicate.
func (r *Reader) appendTraceSearchConditions(
	ctx context.Context,
	q *sqlBuilder,
	query tracestore.TraceQueryParams,
) ([]any, error) {
	args := []any{}

	if query.Filter != nil {
		// The query service refuses a query that carries both a filter and the legacy
		// scalar fields (EnsureFilterStandsAlone), so the two shapes are alternatives here
		// rather than combined. A remote-storage client reaches this reader without that
		// check, so it is repeated rather than letting the legacy fields be dropped silently.
		if err := query.EnsureFilterStandsAlone(); err != nil {
			return nil, err
		}
		var err error
		if args, err = r.appendFilter(ctx, q, args, query.Filter); err != nil {
			return nil, err
		}
		args = q.appendTimeRange(args, query.StartTimeMin, query.StartTimeMax)
	} else {
		if query.ServiceName != "" {
			q.appendAnd("s.service_name = ?")
			args = append(args, query.ServiceName)
		}
		if query.OperationName != "" {
			q.appendAnd("s.name = ?")
			args = append(args, query.OperationName)
		}
		if query.DurationMin > 0 {
			q.appendAnd("s.duration >= ?")
			args = append(args, query.DurationMin.Nanoseconds())
		}
		if query.DurationMax > 0 {
			q.appendAnd("s.duration <= ?")
			args = append(args, query.DurationMax.Nanoseconds())
		}
		args = q.appendTimeRange(args, query.StartTimeMin, query.StartTimeMax)

		attributeMetadata, err := r.getAttributeMetadata(ctx, query.Attributes)
		if err != nil {
			return nil, fmt.Errorf("failed to get attribute metadata: %w", err)
		}

		args, err = q.buildAttributeConditions(args, query.Attributes, attributeMetadata)
		if err != nil {
			return nil, err
		}
	}
	return args, nil
}

// appendFilter lowers a structured filter as one more AND clause of a WHERE that already has a
// predicate. The attribute metadata for the whole tree is looked up once here, and the
// lowering reads it from that map.
func (r *Reader) appendFilter(ctx context.Context, q *sqlBuilder, args []any, filter *expression.Call) ([]any, error) {
	metadata, err := r.lookupFilterAttributeMetadata(ctx, filter)
	if err != nil {
		return nil, err
	}
	q.appendAnd("(")
	args, err = q.buildFilterCondition(2, args, metadata, filter)
	if err != nil {
		return nil, err
	}
	q.appendNewlineAndIndent(1)
	q.WriteString(")")
	return args, nil
}

func (q *sqlBuilder) buildAttributeConditions(args []any, attributes pcommon.Map, metadata attributeMetadata) ([]any, error) {
	for key, attr := range attributes.All() {
		q.appendAnd("(")

		var err error
		switch attr.Type() {
		case pcommon.ValueTypeBool:
			args = q.buildSimpleAttributeCondition(args, key, pcommon.ValueTypeBool, attr.Bool())
		case pcommon.ValueTypeDouble:
			args = q.buildSimpleAttributeCondition(args, key, pcommon.ValueTypeDouble, attr.Double())
		case pcommon.ValueTypeInt:
			args = q.buildSimpleAttributeCondition(args, key, pcommon.ValueTypeInt, attr.Int())
		case pcommon.ValueTypeStr:
			args = q.buildStringAttributeCondition(args, key, attr, metadata)
		case pcommon.ValueTypeBytes:
			args = q.buildBytesAttributeCondition(args, key, attr)
		case pcommon.ValueTypeSlice:
			args, err = q.buildSliceAttributeCondition(args, key, attr)
			if err != nil {
				return args, err
			}
		case pcommon.ValueTypeMap:
			args, err = q.buildMapAttributeCondition(args, key, attr)
			if err != nil {
				return args, err
			}
		default:
			return args, fmt.Errorf("unsupported attribute type %v for key %s", attr.Type(), key)
		}

		q.appendNewlineAndIndent(1)
		q.WriteString(")")
	}

	return args, nil
}

// buildSimpleAttributeCondition matches one typed value at every level, which is how the legacy
// Attributes map searches an attribute whose stored type the query states or cannot look up.
func (q *sqlBuilder) buildSimpleAttributeCondition(args []any, key string, valueType pcommon.ValueType, value any) []any {
	tav := typedAttributeValue{
		key:       dbmodel.ComplexKeyPrefix(valueType) + key,
		value:     value,
		valueType: valueType,
	}
	for i, level := range legacyAttributeLevels {
		if i > 0 {
			q.appendNewlineAndIndent(2)
			q.WriteString("OR")
		}
		args = q.attrBuilder.appendComparison(q, 2, args, level, expression.OpEq, expression.OpEq, tav)
	}
	return args
}

func (q *sqlBuilder) buildBytesAttributeCondition(args []any, key string, attr pcommon.Value) []any {
	return q.buildSimpleAttributeCondition(args, key, pcommon.ValueTypeBytes, base64.StdEncoding.EncodeToString(attr.Bytes().AsRaw()))
}

func (q *sqlBuilder) buildSliceAttributeCondition(args []any, key string, attr pcommon.Value) ([]any, error) {
	b, err := marshalValueForQuery(attr)
	if err != nil {
		return args, fmt.Errorf("failed to marshal slice attribute %q: %w", key, err)
	}
	return q.buildSimpleAttributeCondition(args, key, pcommon.ValueTypeSlice, b), nil
}

func (q *sqlBuilder) buildMapAttributeCondition(args []any, key string, attr pcommon.Value) ([]any, error) {
	b, err := marshalValueForQuery(attr)
	if err != nil {
		return args, fmt.Errorf("failed to marshal map attribute %q: %w", key, err)
	}
	return q.buildSimpleAttributeCondition(args, key, pcommon.ValueTypeMap, b), nil
}

func parseStringToTypedValue(key string, attr pcommon.Value, t pcommon.ValueType) (typedAttributeValue, error) {
	switch t {
	case pcommon.ValueTypeBool:
		b, parseErr := strconv.ParseBool(attr.Str())
		if parseErr != nil {
			return typedAttributeValue{}, fmt.Errorf("failed to parse bool attribute %q: %w", key, parseErr)
		}
		return typedAttributeValue{key: key, value: b, valueType: t}, nil
	case pcommon.ValueTypeDouble:
		f, parseErr := strconv.ParseFloat(attr.Str(), 64)
		if parseErr != nil {
			return typedAttributeValue{}, fmt.Errorf("failed to parse double attribute %q: %w", key, parseErr)
		}
		return typedAttributeValue{key: key, value: f, valueType: t}, nil
	case pcommon.ValueTypeInt:
		i, parseErr := strconv.ParseInt(attr.Str(), 10, 64)
		if parseErr != nil {
			return typedAttributeValue{}, fmt.Errorf("failed to parse int attribute %q: %w", key, parseErr)
		}
		return typedAttributeValue{key: key, value: i, valueType: t}, nil
	case pcommon.ValueTypeStr:
		return typedAttributeValue{key: key, value: attr.Str(), valueType: t}, nil
	case pcommon.ValueTypeBytes, pcommon.ValueTypeMap, pcommon.ValueTypeSlice:
		return typedAttributeValue{key: dbmodel.ComplexKeyPrefix(t) + key, value: attr.Str(), valueType: t}, nil
	default:
		return typedAttributeValue{}, fmt.Errorf("unsupported attribute type %v for key %q", t, key)
	}
}

// buildStringAttributeCondition adds a condition for string attributes by looking up their
// actual stored type(s) and level(s) from the attribute_metadata table.
//
// String attributes require special handling because the query service passes all
// attributes as strings (via AsString()), regardless of their actual stored type.
// We must look up the attribute_metadata to determine the actual type(s) and
// level(s) where this attribute is stored, then convert the string back to the
// appropriate type for querying.
//
// If metadata exists but the value cannot be parsed as any of the metadata types,
// we fall back to treating it as a string attribute.
func (q *sqlBuilder) buildStringAttributeCondition(
	args []any,
	key string,
	attr pcommon.Value,
	metadata attributeMetadata,
) []any {
	levelTypes, ok := metadata[key]

	// if no metadata found, assume string type
	if !ok {
		return q.buildSimpleAttributeCondition(args, key, pcommon.ValueTypeStr, attr.Str())
	}

	generatedCondition := false
	appendLevel := func(types []pcommon.ValueType, level expression.Level) {
		for _, t := range types {
			tav, err := parseStringToTypedValue(key, attr, t)
			if err != nil {
				// Skip types that can't parse this value
				continue
			}

			if generatedCondition {
				q.appendNewlineAndIndent(2)
				q.WriteString("OR")
			}
			generatedCondition = true

			args = q.attrBuilder.appendComparison(q, 2, args, level, expression.OpEq, expression.OpEq, tav)
		}
	}

	appendLevel(levelTypes.resource, expression.LevelResource)
	appendLevel(levelTypes.scope, expression.LevelScope)
	appendLevel(levelTypes.span, expression.LevelSpan)
	appendLevel(levelTypes.event, expression.LevelEvent)
	appendLevel(levelTypes.link, expression.LevelLink)

	// If no conditions were generated (all types failed to parse),
	// fall back to treating it as a string attribute
	if !generatedCondition {
		return q.buildSimpleAttributeCondition(args, key, pcommon.ValueTypeStr, attr.Str())
	}
	return args
}

func buildSelectAttributeMetadataQuery(attributes pcommon.Map) (string, []any) {
	args := []any{}
	var placeholders []string

	for key, attr := range attributes.All() {
		if attr.Type() == pcommon.ValueTypeStr {
			placeholders = append(placeholders, "?")
			args = append(args, key)
		}
	}

	var q sqlBuilder
	q.WriteString(sql.SelectAttributeMetadata)
	if len(placeholders) > 0 {
		q.appendClause("WHERE")
		q.appendNewlineAndIndent(1)
		q.WriteString("attribute_key IN (")
		q.WriteString(strings.Join(placeholders, ", "))
		q.WriteString(")")
	}
	q.appendClause("GROUP BY")
	q.appendNewlineAndIndent(1)
	q.WriteString("attribute_key,")
	q.appendNewlineAndIndent(1)
	q.WriteString("type,")
	q.appendNewlineAndIndent(1)
	q.WriteString("level")
	return q.String(), args
}
