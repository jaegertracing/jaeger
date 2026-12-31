// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"go.opentelemetry.io/collector/pdata/pcommon"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

// attributeBuilder writes the conditions that search attributes, so that the way the spans
// table stores an attribute is decided here and not at each place that builds a query. The
// zero value is not usable, because every condition needs the layout.
type attributeBuilder struct {
	// layout is the layout of the typed attribute groups.
	layout AttributeLayout
	// columnBySource maps a hoisted attribute to its column.
	columnBySource map[hoistedSource]HoistedColumn
}

// hoistedSource identifies a hoisted attribute. The type is part of the identity because the
// column copies one typed group only, so the same key stored with another type is not in it.
type hoistedSource struct {
	level     expression.Level
	key       string
	valueType pcommon.ValueType
}

func newAttributeBuilder(layout AttributeLayout, columns []HoistedColumn) attributeBuilder {
	builder := attributeBuilder{
		layout:         layout,
		columnBySource: make(map[hoistedSource]HoistedColumn, len(columns)),
	}
	for _, column := range columns {
		source := hoistedSource{
			level:     column.Level,
			key:       column.Key,
			valueType: column.Type,
		}
		builder.columnBySource[source] = column
	}
	return builder
}

// appendComparison writes to q the condition that an attribute of the given level has the
// key of tav and a value that compares to the value of tav as op says, and returns args
// extended with the values that the condition binds. It writes the placeholders of the
// condition together with their bind values, so the two cannot drift apart between callers.
// A hoisted attribute is compared in its dedicated column; every other
// attribute, and the same key at another level or type, is searched in the typed groups by
// the condition of the layout. The condition is a whole one for every level, because an
// event or a link attribute has one value per event or link and can be compared only
// inside a lambda. For the level that a some operator quantifies over, the condition reads
// the event or the link of the enclosing lambda.
//
// Each branch adds to q.attributeComparisons what it wrote, so that the report of where a
// comparison looks for the value cannot differ from the SQL. The comparison is reported
// under filterOperator, and its condition is written with op.
func (b attributeBuilder) appendComparison(
	q *sqlBuilder,
	indent int,
	args []any,
	level expression.Level,
	filterOperator expression.Operator,
	op expression.Operator,
	tav typedAttributeValue,
) []any {
	q.appendNewlineAndIndent(indent)
	source := hoistedSource{
		level:     level,
		key:       tav.key,
		valueType: tav.valueType,
	}
	comparison := attributeComparison{
		attributeComparisonLabels: attributeComparisonLabels{
			operator: filterOperator,
			level:    level,
		},
		key: tav.key,
	}
	if column, ok := b.columnBySource[source]; ok {
		comparison.storage = attributeStorageHoistedColumn
		// The column is NULL on a span without the attribute, and a comparison with NULL is
		// NULL, which stays NULL under NOT and would drop the span. The IS NOT NULL test
		// makes the condition false there, as the condition of the layout is false there.
		// The column holds the first value of a key that a span carries more than once, so a
		// search for a later value does not match, unlike the condition of the nested layout.
		columnSQL := "s.`" + column.Name + "`"
		q.WriteString("(" + columnSQL + " IS NOT NULL AND ")
		if op == expression.OpPhrase && column.HasTextIndex {
			// ClickHouse answers no phrase condition from the text index, so the fulltext
			// condition over the same words goes first: the index then selects the granules that
			// hold every word, and the phrase condition tests the order of the words only there.
			q.WriteString(attributeComparisonSQL(expression.OpFulltext, columnSQL) + " AND ")
			args = append(args, tav.value)
			comparison.onTextIndex = true
		}
		q.WriteString(attributeComparisonSQL(op, columnSQL) + ")")
		if op == expression.OpFulltext && column.HasTextIndex {
			// The fulltext condition reads the expression that the text index is defined on.
			comparison.onTextIndex = true
		}
		q.attributeComparisons = append(q.attributeComparisons, comparison)
		return append(args, tav.value)
	}
	var elementCondition sqlBuilder
	args = b.layout.appendComparison(&elementCondition, args, level, op, tav)
	q.WriteString(q.levelConditionSQL(level, elementCondition.String()))
	comparison.storage = attributeStorageAttributeGroup
	q.attributeComparisons = append(q.attributeComparisons, comparison)
	return args
}

// appendExists writes to q the condition that the given level stores the key with a value of
// one of valueTypes, which must not be empty, and returns args extended with the values that
// the condition binds. It searches the typed groups even for a hoisted attribute, because a
// hoisted column copies one type only.
func (b attributeBuilder) appendExists(
	q *sqlBuilder,
	indent int,
	args []any,
	level expression.Level,
	key string,
	valueTypes []pcommon.ValueType,
) []any {
	q.appendNewlineAndIndent(indent)
	var elementCondition sqlBuilder
	for i, valueType := range valueTypes {
		if i > 0 {
			elementCondition.WriteString(" OR ")
		}
		args = b.layout.appendHasKey(&elementCondition, args, attributeGroup(level, valueType), dbmodel.ComplexKeyPrefix(valueType)+key)
	}
	elementConditionSQL := elementCondition.String()
	if q.arrayColumnToSearch(level) == "" {
		elementConditionSQL = "(" + elementConditionSQL + ")"
	}
	q.WriteString(q.levelConditionSQL(level, elementConditionSQL))
	return args
}
