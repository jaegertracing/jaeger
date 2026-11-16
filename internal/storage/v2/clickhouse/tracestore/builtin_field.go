// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"fmt"
	"math"
	"slices"
	"time"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// minUnixNanoTime and maxUnixNanoTime are the earliest and the latest instant that a signed
// 64-bit count of Unix nanoseconds holds. The lowering passes a timestamp constant to
// ClickHouse as such a count.
var (
	minUnixNanoTime = time.Unix(0, math.MinInt64)
	maxUnixNanoTime = time.Unix(0, math.MaxInt64)
)

// builtinFieldColumns is the built-in fields this lowering compares, keyed by level and name.
// resource.schemaURL and scope.schemaURL have no column in the spans table, so they are
// refused (errUnsupportedField) rather than approximated.
var builtinFieldColumns = map[expression.Level]map[string]builtinFieldColumn{
	expression.LevelSpan: {
		expression.SpanFieldTraceID: {
			column: "s.trace_id",
		},
		expression.SpanFieldSpanID: {
			column: "s.id",
		},
		expression.SpanFieldParentSpanID: {
			column:           "s.parent_span_id",
			emptyMeansAbsent: true,
		},
		expression.SpanFieldTraceState: {
			column:           "s.trace_state",
			emptyMeansAbsent: true,
		},
		expression.SpanFieldName: {
			column: "s.name",
		},
		expression.SpanFieldKind: {
			column: "s.kind",
		},
		expression.SpanFieldStatus: {
			column: "s.status_code",
		},
		expression.SpanFieldStartTime: {
			column: "s.start_time",
		},
		expression.SpanFieldEndTime: {
			column: "addNanoseconds(s.start_time, s.duration)",
		},
		expression.SpanFieldDuration: {
			column: "s.duration",
		},
		expression.SpanFieldStatusMessage: {
			column:           "s.status_message",
			emptyMeansAbsent: true,
		},
	},
	expression.LevelResource: {
		expression.ResourceFieldService: {
			column:           "s.service_name",
			emptyMeansAbsent: true,
		},
	},
	expression.LevelScope: {
		expression.ScopeFieldName: {
			column:           "s.scope_name",
			emptyMeansAbsent: true,
		},
		expression.ScopeFieldVersion: {
			column:           "s.scope_version",
			emptyMeansAbsent: true,
		},
	},
	expression.LevelEvent: {
		expression.EventFieldName: {
			column: elementFieldSQL("name"),
		},
		expression.EventFieldTime: {
			column: elementFieldSQL("timestamp"),
		},
		expression.EventFieldTimeSinceStart: {
			column: "(toUnixTimestamp64Nano(" + elementFieldSQL("timestamp") + ") - toUnixTimestamp64Nano(s.start_time))",
		},
	},
	expression.LevelLink: {
		expression.LinkFieldTraceID: {
			column: elementFieldSQL("trace_id"),
		},
		expression.LinkFieldSpanID: {
			column: elementFieldSQL("span_id"),
		},
		expression.LinkFieldTraceState: {
			column:           elementFieldSQL("trace_state"),
			emptyMeansAbsent: true,
		},
	},
}

// builtinFieldColumn is one built-in field's SQL column and the type its constant is read as.
type builtinFieldColumn struct {
	// column is the SQL expression of the value. For a field of an event or a link it is the
	// value of the one event or link that a lambda binds to x.
	column string
	// emptyMeansAbsent is set for a field that can be absent, which the column stores as an
	// empty string. No comparison matches an absent value; only the boolean not operator
	// does (RFC 0005 §5.3).
	emptyMeansAbsent bool
	// level and fieldType have no value in builtinFieldColumns. The lookupBuiltinField
	// function fills them in from the reference and from the field registry of the
	// expression package, which declares the type of every built-in field.
	level     expression.Level
	fieldType expression.FieldType
}

// lookupBuiltinField returns the column of a built-in field. Every level is indexed, so a
// field with no entry is refused as an unsupported field, whichever level it belongs to.
func lookupBuiltinField(ref expression.FieldRef) (builtinFieldColumn, error) {
	mapping, ok := builtinFieldColumns[ref.Level][ref.Name]
	if !ok {
		return builtinFieldColumn{}, errUnsupportedField(ref)
	}
	field, _ := expression.LookupField(ref.Level, ref.Name)
	mapping.level = ref.Level
	mapping.fieldType = field.Type
	return mapping, nil
}

// hasOneValuePerSpan reports whether the field belongs to the span, the resource or the
// scope, and not to an event or a link, which a span has any number of.
func (c builtinFieldColumn) hasOneValuePerSpan() bool {
	return AttributeGroup{Level: c.level}.arrayColumn() == ""
}

// needsPresenceTest reports whether a condition on the field has to test that the value is
// not an empty string. equalityConstants holds the constants of eq and in, and has no
// elements for every other operator. The test is left out of eq and in when none of the
// constants is an empty string, because equality with such a constant already implies
// that the value is present.
func (c builtinFieldColumn) needsPresenceTest(equalityConstants []any) bool {
	return c.emptyMeansAbsent && (len(equalityConstants) == 0 || slices.Contains(equalityConstants, any("")))
}

// valueConditionSQL returns the condition that one value of the field is present and passes
// comparisonSQL, the SQL that follows the column, such as " = ?".
func (c builtinFieldColumn) valueConditionSQL(comparisonSQL string, equalityConstants ...any) string {
	if c.needsPresenceTest(equalityConstants) {
		return c.column + " != '' AND " + c.column + comparisonSQL
	}
	return c.column + comparisonSQL
}

// presenceSQL returns the condition that the span has a value of the field.
func (c builtinFieldColumn) presenceSQL(q *sqlBuilder) string {
	if c.emptyMeansAbsent {
		return q.levelConditionSQL(c.level, c.column+" != ''")
	}
	return q.levelConditionSQL(c.level, "true")
}

func (c builtinFieldColumn) placeholderSQL() string {
	if c.fieldType == expression.FieldTypeTimestamp {
		return unixNanoPlaceholderSQL
	}
	return "?"
}

func (c builtinFieldColumn) appendCondition(q *sqlBuilder, indent int, comparisonSQL string, equalityConstants ...any) {
	valueSQL := c.valueConditionSQL(comparisonSQL, equalityConstants...)
	if c.needsPresenceTest(equalityConstants) && c.hasOneValuePerSpan() {
		valueSQL = "(" + valueSQL + ")"
	}
	q.appendNewlineAndIndent(indent)
	q.WriteString(q.levelConditionSQL(c.level, valueSQL))
}

// appendNegatedCondition writes on its own line the condition of the ne and not_in
// operators: the span has a value of the field and none of its values passes comparisonSQL,
// which is the comparison of the operator that is negated.
func (c builtinFieldColumn) appendNegatedCondition(q *sqlBuilder, indent int, comparisonSQL string) {
	q.appendNewlineAndIndent(indent)
	if !c.hasOneValuePerSpan() {
		q.WriteString("(" + c.presenceSQL(q) + " AND NOT " + q.levelConditionSQL(c.level, c.valueConditionSQL(comparisonSQL)) + ")")
		return
	}
	noMatchSQL := "NOT (" + c.column + comparisonSQL + ")"
	if c.emptyMeansAbsent {
		noMatchSQL = "(" + c.presenceSQL(q) + " AND " + noMatchSQL + ")"
	}
	q.WriteString(noMatchSQL)
}

// builtinFieldValue reads valueExpr as the bind value a built-in field's column compares
// against. The query boundary already resolved an untyped constant against the field's type
// (RFC 0005 §5.4) before this reader ever sees it, so a mismatch here means a remote-storage
// client skipped that step, not that the caller wrote something unusual.
func builtinFieldValue(fieldType expression.FieldType, valueExpr expression.Expression) (any, error) {
	switch fieldType {
	case expression.FieldTypeString:
		v, ok := valueExpr.(*expression.StringValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		return v.Value, nil
	case expression.FieldTypeSpanKind:
		v, ok := valueExpr.(*expression.StringValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		return spanKindColumnValue(v.Value), nil
	case expression.FieldTypeSpanStatus:
		v, ok := valueExpr.(*expression.StringValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		return spanStatusColumnValue(v.Value)
	case expression.FieldTypeDuration:
		v, ok := valueExpr.(*expression.DurationValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		return v.Value.Nanoseconds(), nil
	case expression.FieldTypeTimestamp:
		v, ok := valueExpr.(*expression.TimestampValue)
		if !ok {
			return nil, errTypedConstant(valueExpr)
		}
		// The result of UnixNano is undefined for a time outside this range.
		if v.Value.Before(minUnixNanoTime) || v.Value.After(maxUnixNanoTime) {
			return nil, fmt.Errorf("%w: the timestamp %s is outside the range of signed 64-bit Unix nanoseconds",
				tracestore.ErrFilterUnsupported, v.Value.Format(time.RFC3339Nano))
		}
		return v.Value.UnixNano(), nil
	default:
		return nil, fmt.Errorf("%w: it does not support the built-in field type %q",
			tracestore.ErrFilterUnsupported, fieldType)
	}
}

// spanKindColumnValue maps an RFC 0005 span.kind word to the value the kind column stores.
// SpanKindToString (dbmodel's own writer) already lowercases every kind but the unspecified
// one, which it stores as "" rather than the word "unspecified" (jptrace.SpanKindToString);
// every other word already matches the column verbatim.
func spanKindColumnValue(word string) string {
	if word == "unspecified" {
		return ""
	}
	return word
}

// spanStatusColumnValue maps an RFC 0005 span.status word to the value the status_code column
// stores: ptrace.StatusCode's own Stringer, capitalized, which is what the writer records
// (dbmodel.spanToRow's StatusCode field). span.status holds one of a closed set of words
// (RFC 0005 §5.4), and the query boundary already refuses anything outside it; a word this
// reader does not recognize means a remote-storage client skipped that check, so it is refused
// here too rather than silently read as "unset".
func spanStatusColumnValue(word string) (string, error) {
	switch word {
	case "ok":
		return "Ok", nil
	case "error":
		return "Error", nil
	case "unset":
		return "Unset", nil
	default:
		return "", fmt.Errorf("%w: %q is not a span.status word", tracestore.ErrFilterInvalid, word)
	}
}
