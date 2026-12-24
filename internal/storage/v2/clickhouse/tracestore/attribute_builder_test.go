// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// testHoistedColumns hoists the string span attribute "model", the string span attribute
// "prompt", whose column has a text index, and the int resource attribute "shard".
var testHoistedColumns = []HoistedColumn{
	{
		Name:  "model_column",
		Level: expression.LevelSpan,
		Key:   "model",
		Type:  pcommon.ValueTypeStr,
	},
	{
		Name:         "prompt_column",
		Level:        expression.LevelSpan,
		Key:          "prompt",
		Type:         pcommon.ValueTypeStr,
		HasTextIndex: true,
	},
	{
		Name:  "shard_column",
		Level: expression.LevelResource,
		Key:   "shard",
		Type:  pcommon.ValueTypeInt,
	},
}

// testLayouts lists every attribute layout, for a test that snapshots one file per layout.
var testLayouts = []struct {
	name   string
	layout AttributeLayout
}{
	{
		name:   "nested layout",
		layout: NestedLayout{},
	},
	{
		name:   "map layout",
		layout: MapLayout{},
	},
}

// newHoistedColumnReader returns a reader of a table with testHoistedColumns, whose attribute
// metadata says that the resource attribute "shard" is stored as an int.
func newHoistedColumnReader() *Reader {
	driver := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectAttributeMetadata: {
				Rows: &clickhousetest.Rows[dbmodel.AttributeMetadata]{
					Data: []dbmodel.AttributeMetadata{
						{
							AttributeKey: "shard",
							Type:         "int",
							Level:        "resource",
						},
					},
					ScanFn: scanAttributeMetadataFn(),
				},
			},
		},
	}
	config := testReaderConfig
	config.HoistedColumns = testHoistedColumns
	return NewReader(driver, NestedLayout{}, config, telemetry.NoopSettings())
}

// nestedSelectSpans and nestedSelectSpansByTraceID are the statements that read spans from
// a table in the nested layout, which the test driver matches its responses by.
var (
	nestedSelectSpans          = sql.SelectSpansNestedLayout + sql.FinalClause(true)
	nestedSelectSpansByTraceID = nestedSelectSpans + "\nWHERE s.trace_id = ?"
)

// newNestedSQLBuilder returns a builder for a table in the nested layout without hoisted
// columns.
func newNestedSQLBuilder() sqlBuilder {
	return sqlBuilder{attrBuilder: newAttributeBuilder(NestedLayout{}, nil)}
}

// TestAttributeBuilder_AppendComparison snapshots, in one file per layout, the condition for
// every level and comparison below. The span attribute "model" of type string and the
// resource attribute "shard" of type int are hoisted. Each condition follows the values that
// it binds.
func TestAttributeBuilder_AppendComparison(t *testing.T) {
	levels := []expression.Level{
		expression.LevelSpan,
		expression.LevelResource,
		expression.LevelScope,
		expression.LevelEvent,
		expression.LevelLink,
	}
	comparisons := []struct {
		op  expression.Operator
		tav typedAttributeValue
		// hoistedColumn is the column that testHoistedColumns hoists the attribute into at
		// hoistedLevel. It is empty for an attribute that is not hoisted at any level.
		hoistedLevel  expression.Level
		hoistedColumn string
	}{
		{
			op: expression.OpEq,
			tav: typedAttributeValue{
				key:       "model",
				value:     "x",
				valueType: pcommon.ValueTypeStr,
			},
			hoistedLevel:  expression.LevelSpan,
			hoistedColumn: "model_column",
		},
		{
			op: expression.OpEq,
			tav: typedAttributeValue{
				key:       "model",
				value:     int64(1),
				valueType: pcommon.ValueTypeInt,
			},
		},
		{
			op: expression.OpGte,
			tav: typedAttributeValue{
				key:       "shard",
				value:     int64(0),
				valueType: pcommon.ValueTypeInt,
			},
			hoistedLevel:  expression.LevelResource,
			hoistedColumn: "shard_column",
		},
		{
			op: expression.OpLt,
			tav: typedAttributeValue{
				key:       "ratio",
				value:     0.5,
				valueType: pcommon.ValueTypeDouble,
			},
		},
		{
			op: expression.OpEq,
			tav: typedAttributeValue{
				key:       "retry",
				value:     true,
				valueType: pcommon.ValueTypeBool,
			},
		},
	}
	for _, tt := range testLayouts {
		t.Run(tt.name, func(t *testing.T) {
			builder := newAttributeBuilder(tt.layout, testHoistedColumns)
			var snapshot strings.Builder
			for _, level := range levels {
				for _, c := range comparisons {
					fmt.Fprintf(&snapshot, "\n-- %s attribute %q of type %s", level, c.tav.key, c.tav.valueType)
					if c.hoistedColumn != "" && c.hoistedLevel == level {
						fmt.Fprintf(&snapshot, ", hoisted into the column %q", c.hoistedColumn)
					}
					var q sqlBuilder
					args := builder.appendComparison(&q, 0, nil, level, c.op, c.op, c.tav)
					fmt.Fprintf(&snapshot, "\n-- binds %v%s", args, q.String())
				}
			}
			clickhousetest.VerifyQuerySnapshot(t, snapshot.String())
		})
	}
}

func newAttributeComparison(
	level expression.Level,
	key string,
	op expression.Operator,
	storage attributeStorage,
	onTextIndex bool,
) attributeComparison {
	return attributeComparison{
		attributeComparisonLabels: attributeComparisonLabels{
			operator:    op,
			level:       level,
			storage:     storage,
			onTextIndex: onTextIndex,
		},
		key: key,
	}
}

func TestAttributeBuilder_AppendComparison_ListsComparisons(t *testing.T) {
	for _, tc := range []struct {
		name                string
		filter              *expression.Call
		expectedComparisons []attributeComparison
	}{
		{
			name:   "fulltext on a hoisted column with a text index",
			filter: p.Span().Attr("prompt").Fulltext("tell", "me"),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "prompt", expression.OpFulltext, attributeStorageHoistedColumn, true),
			},
		},
		{
			name:   "phrase on a hoisted column with a text index",
			filter: p.Span().Attr("prompt").Phrase("tell", "me"),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "prompt", expression.OpPhrase, attributeStorageHoistedColumn, true),
			},
		},
		{
			name:   "equality on a hoisted column with a text index",
			filter: p.Span().Attr("prompt").Eq(p.String("tell me")),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "prompt", expression.OpEq, attributeStorageHoistedColumn, false),
			},
		},
		{
			name:   "fulltext on a hoisted column without a text index",
			filter: p.Span().Attr("model").Fulltext("large"),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "model", expression.OpFulltext, attributeStorageHoistedColumn, false),
			},
		},
		{
			name:   "phrase on a hoisted column without a text index",
			filter: p.Span().Attr("model").Phrase("large", "one"),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "model", expression.OpPhrase, attributeStorageHoistedColumn, false),
			},
		},
		{
			name:   "fulltext on an attribute that is not hoisted",
			filter: p.Span().Attr("answer").Fulltext("yes"),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "answer", expression.OpFulltext, attributeStorageAttributeGroup, false),
			},
		},
		{
			name:   "the key of a hoisted column at another level",
			filter: p.Resource().Attr("prompt").Fulltext("tell"),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelResource, "prompt", expression.OpFulltext, attributeStorageAttributeGroup, false),
			},
		},
		{
			name:   "an attribute without a level",
			filter: p.Attr("prompt").Fulltext("tell"),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "prompt", expression.OpFulltext, attributeStorageHoistedColumn, true),
				newAttributeComparison(expression.LevelResource, "prompt", expression.OpFulltext, attributeStorageAttributeGroup, false),
			},
		},
		{
			name: "inside some, beside a comparison outside it",
			filter: p.And(
				p.Some(p.Event(), p.Event().Attr("attempt").Gt(p.Int(1))),
				p.Resource().Attr("shard").Lt(p.Int(8)),
			),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelEvent, "attempt", expression.OpGt, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelResource, "shard", expression.OpLt, attributeStorageHoistedColumn, false),
			},
		},
		{
			name:   "ne is counted as ne, although its condition negates an equality",
			filter: p.Span().Attr("model").Ne(p.String("large")),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "model", expression.OpNe, attributeStorageHoistedColumn, false),
			},
		},
		{
			name:   "in is counted as in, once per element of its list",
			filter: p.Resource().Attr("shard").In(p.List(expression.ValueTypeInt, 1, 2)),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelResource, "shard", expression.OpIn, attributeStorageHoistedColumn, false),
				newAttributeComparison(expression.LevelResource, "shard", expression.OpIn, attributeStorageHoistedColumn, false),
			},
		},
		{
			name:   "not_in is counted as not_in, once per element of its list",
			filter: p.Span().Attr("answer").NotIn("yes", "no"),
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "answer", expression.OpNotIn, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelSpan, "answer", expression.OpNotIn, attributeStorageAttributeGroup, false),
			},
		},
		{
			name:                "exists is not a comparison",
			filter:              p.Span().Attr("prompt").Exists(),
			expectedComparisons: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := newHoistedColumnReader()
			q := reader.newSQLBuilder()

			_, err := lowerFilter(t, reader, q, tc.filter)

			require.NoError(t, err)
			assert.Equal(t, tc.expectedComparisons, q.attributeComparisons)
		})
	}

	for _, tc := range []struct {
		name                string
		putAttribute        func(attributes pcommon.Map)
		expectedComparisons []attributeComparison
	}{
		{
			name: "legacy attribute map with an int value",
			putAttribute: func(attributes pcommon.Map) {
				attributes.PutInt("shard", 7)
			},
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "shard", expression.OpEq, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelResource, "shard", expression.OpEq, attributeStorageHoistedColumn, false),
				newAttributeComparison(expression.LevelScope, "shard", expression.OpEq, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelEvent, "shard", expression.OpEq, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelLink, "shard", expression.OpEq, attributeStorageAttributeGroup, false),
			},
		},
		{
			name: "legacy attribute map with a bytes value, whose key has the prefix of its type",
			putAttribute: func(attributes pcommon.Map) {
				attributes.PutEmptyBytes("payload").FromRaw([]byte{1, 2})
			},
			expectedComparisons: []attributeComparison{
				newAttributeComparison(expression.LevelSpan, "@bytes@payload", expression.OpEq, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelResource, "@bytes@payload", expression.OpEq, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelScope, "@bytes@payload", expression.OpEq, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelEvent, "@bytes@payload", expression.OpEq, attributeStorageAttributeGroup, false),
				newAttributeComparison(expression.LevelLink, "@bytes@payload", expression.OpEq, attributeStorageAttributeGroup, false),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attributes := pcommon.NewMap()
			tc.putAttribute(attributes)

			q, _, err := newHoistedColumnReader().buildFindTraceIDsQuery(t.Context(), tracestore.TraceQueryParams{
				Attributes: attributes,
			})

			require.NoError(t, err)
			assert.Equal(t, tc.expectedComparisons, q.attributeComparisons)
		})
	}
}

// TestAttributeBuilder_AppendExists snapshots, in one file per layout, the condition that an
// attribute is stored at a level with a value of one type, for each level and each type. Each
// condition follows the values that it binds.
func TestAttributeBuilder_AppendExists(t *testing.T) {
	levels := []expression.Level{
		expression.LevelSpan,
		expression.LevelResource,
		expression.LevelScope,
		expression.LevelEvent,
		expression.LevelLink,
	}
	valueTypes := []pcommon.ValueType{
		pcommon.ValueTypeBool,
		pcommon.ValueTypeDouble,
		pcommon.ValueTypeInt,
		pcommon.ValueTypeStr,
		pcommon.ValueTypeBytes,
		pcommon.ValueTypeMap,
		pcommon.ValueTypeSlice,
	}
	for _, tt := range testLayouts {
		t.Run(tt.name, func(t *testing.T) {
			builder := newAttributeBuilder(tt.layout, testHoistedColumns)
			var snapshot strings.Builder
			for _, level := range levels {
				for _, valueType := range valueTypes {
					var q sqlBuilder
					args := builder.appendExists(&q, 0, nil, level, "model", []pcommon.ValueType{valueType})
					fmt.Fprintf(&snapshot, "\n-- %s attribute %q of type %s\n-- binds %v%s", level, "model", valueType, args, q.String())
				}
			}
			clickhousetest.VerifyQuerySnapshot(t, snapshot.String())
		})
	}
}
