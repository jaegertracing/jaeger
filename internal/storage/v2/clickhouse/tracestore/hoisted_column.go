// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"strings"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.uber.org/zap/zapcore"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
)

// hoistedColumnTypes maps the stored type of an attribute to the type of its hoisted column.
// The type is Nullable because a span without the attribute has no value, which is not the
// same as zero, false or an empty string.
var hoistedColumnTypes = map[pcommon.ValueType]string{
	pcommon.ValueTypeBool:   "Nullable(Bool)",
	pcommon.ValueTypeDouble: "Nullable(Float64)",
	pcommon.ValueTypeInt:    "Nullable(Int64)",
	pcommon.ValueTypeStr:    "Nullable(String)",
}

// HoistedColumn is a column of the spans table that holds a copy of one attribute. ClickHouse
// computes it from the typed attribute group on insert, so the group stays the source of the
// value.
type HoistedColumn struct {
	// Name is the name of the column.
	Name string
	// Level is the level of the attribute: span or resource.
	Level expression.Level
	// Key is the attribute key, an opaque string.
	Key string
	// Type is the stored type of the attribute: string, int, double or bool. An attribute
	// stored under the same key with another type is not copied.
	Type pcommon.ValueType
	// Codec is the compression codec of the column.
	Codec string
	// Layout is the layout of the typed group that the column copies from.
	Layout AttributeLayout
	// HasTextIndex says that the configuration declares a text index on the column; the
	// factory checks at startup that the storage table has it. The index answers fulltext
	// and narrows phrase.
	HasTextIndex bool
}

// MarshalLogObject writes the attribute that the column copies (its level, key and stored
// type), the name of the column, and whether the configuration declares a text index on it.
// text_index does not report the state of the table: an index that stays in the table after
// its text_index section is removed is logged as false.
func (c HoistedColumn) MarshalLogObject(encoder zapcore.ObjectEncoder) error {
	encoder.AddString("level", string(c.Level))
	encoder.AddString("key", c.Key)
	encoder.AddString("type", string(attributeTypeOf(c.Type)))
	encoder.AddString("column", c.Name)
	encoder.AddBool("text_index", c.HasTextIndex)
	return nil
}

// TextIndexExpression returns the expression that the text index is defined on. ClickHouse
// uses the index only for a condition on the same expression, so it is the expression that
// the fulltext condition reads (fulltextValueSQL).
func (c HoistedColumn) TextIndexExpression() string {
	return fulltextValueSQL("`" + c.Name + "`")
}

// TextIndexDefinition returns the index as CREATE TABLE and ALTER TABLE ADD declare it.
func (c HoistedColumn) TextIndexDefinition() string {
	return "INDEX idx_" + c.Name + "_text " + c.TextIndexExpression() + " TYPE text(tokenizer = '" + FulltextTokenizer + "')"
}

// Definition returns the column as CREATE TABLE declares it. The name is quoted because a
// name such as index is a keyword at that position.
func (c HoistedColumn) Definition() string {
	return "`" + c.Name + "` " + c.Declaration()
}

// Declaration returns the type, expression and codec of the column, as they follow its name
// in CREATE TABLE.
func (c HoistedColumn) Declaration() string {
	return c.NullableType() + " MATERIALIZED " + c.SourceExpression() + " CODEC(" + c.Codec + ")"
}

// NullableType returns the ClickHouse type of the column.
func (c HoistedColumn) NullableType() string {
	return hoistedColumnTypes[c.Type]
}

// SourceExpression returns the expression that ClickHouse computes the column from: the value
// stored under Key in the typed group of Level, or NULL when the group has no such key.
func (c HoistedColumn) SourceExpression() string {
	return c.Layout.valueSQL(attributeGroup(c.Level, c.Type), quoteString(c.Key))
}

// quoteString returns s as a ClickHouse string literal.
func quoteString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}
