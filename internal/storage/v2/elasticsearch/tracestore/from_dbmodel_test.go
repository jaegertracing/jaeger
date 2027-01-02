// Copyright (c) 2025 The Jaeger Authors.
// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0
// Code originally copied from https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/e49500a9b68447cbbe237fa29526ba99e4963f39/pkg/translator/jaeger/jaegerproto_to_traces_test.go

package tracestore

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/pdatatest/ptracetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

var testSpanEventTime = time.Date(2020, 2, 11, 20, 26, 13, 123000, time.UTC)

func TestZeroBatchLength(t *testing.T) {
	trace, err := FromDBModel([]dbmodel.Span{})
	require.NoError(t, err)
	assert.Equal(t, 0, trace.ResourceSpans().Len())
}

func TestEmptySpansAndProcess(t *testing.T) {
	trace, err := FromDBModel([]dbmodel.Span{})
	require.NoError(t, err)
	assert.Equal(t, 0, trace.ResourceSpans().Len())
}

func Test_SetSpanEventsFromDbSpanLogs(t *testing.T) {
	traces := ptrace.NewTraces()
	span := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.Events().AppendEmpty().SetName("event1")
	span.Events().AppendEmpty().SetName("event2")
	span.Events().AppendEmpty().Attributes().PutStr(eventNameAttr, "testing")

	logs := []dbmodel.Log{
		{
			Timestamp: model.TimeAsEpochMicroseconds(testSpanEventTime),
		},
		{
			Timestamp: model.TimeAsEpochMicroseconds(testSpanEventTime),
		},
	}

	dbSpanLogsToSpanEvents(logs, span.Events())
	for i := range logs {
		assert.Equal(t, testSpanEventTime, span.Events().At(i).Timestamp().AsTime())
	}
	assert.Equal(t, 1, span.Events().At(2).Attributes().Len())
	assert.Empty(t, span.Events().At(2).Name())
}

func TestSetAttributesFromDbTags(t *testing.T) {
	wrongValue := "wrong-inputValue"
	tests := []struct {
		name            string
		keyModel        dbmodel.KeyValue
		expectedValueFn func(pcommon.Map)
	}{
		{
			name: "wrong bool input value",
			keyModel: dbmodel.KeyValue{
				Key:   "bool-val",
				Type:  dbmodel.BoolType,
				Value: wrongValue,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("bool-val", "Can't convert the type bool for the key bool-val: strconv.ParseBool: parsing \"wrong-inputValue\": invalid syntax")
			},
		},
		{
			name: "right bool input value",
			keyModel: dbmodel.KeyValue{
				Key:   "bool-val",
				Type:  dbmodel.BoolType,
				Value: "true",
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutBool("bool-val", true)
			},
		},
		{
			name: "non string bool value",
			keyModel: dbmodel.KeyValue{
				Key:   "bool-val",
				Type:  dbmodel.BoolType,
				Value: true,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutBool("bool-val", true)
			},
		},
		{
			name: "wrong non string int input value",
			keyModel: dbmodel.KeyValue{
				Key:   "bool-val",
				Type:  dbmodel.BoolType,
				Value: 12,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("bool-val", "invalid bool type in 12")
			},
		},
		{
			name: "wrong int input value",
			keyModel: dbmodel.KeyValue{
				Key:   "int-val",
				Type:  dbmodel.Int64Type,
				Value: wrongValue,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("int-val", "Can't convert the type int64 for the key int-val: strconv.ParseInt: parsing \"wrong-inputValue\": invalid syntax")
			},
		},
		{
			name: "right int input value",
			keyModel: dbmodel.KeyValue{
				Key:   "int-val",
				Type:  dbmodel.Int64Type,
				Value: "123",
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutInt("int-val", 123)
			},
		},
		{
			name: "right non string int input value",
			keyModel: dbmodel.KeyValue{
				Key:   "int-val",
				Type:  dbmodel.Int64Type,
				Value: int64(123),
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutInt("int-val", 123)
			},
		},
		{
			name: "right non string int float input value",
			keyModel: dbmodel.KeyValue{
				Key:   "int-val",
				Type:  dbmodel.Int64Type,
				Value: float64(123),
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutInt("int-val", 123)
			},
		},
		{
			name: "right non string json number int input value",
			keyModel: dbmodel.KeyValue{
				Key:   "int-val",
				Type:  dbmodel.Int64Type,
				Value: json.Number("123"),
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutInt("int-val", 123)
			},
		},
		{
			name: "wrong non string int input value",
			keyModel: dbmodel.KeyValue{
				Key:   "int-val",
				Type:  dbmodel.Int64Type,
				Value: true,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("int-val", "invalid int64 type in true")
			},
		},
		{
			name: "wrong double input value",
			keyModel: dbmodel.KeyValue{
				Key:   "double-val",
				Type:  dbmodel.Float64Type,
				Value: wrongValue,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("double-val", "Can't convert the type float64 for the key double-val: strconv.ParseFloat: parsing \"wrong-inputValue\": invalid syntax")
			},
		},
		{
			name: "right double input value",
			keyModel: dbmodel.KeyValue{
				Key:   "double-val",
				Type:  dbmodel.Float64Type,
				Value: "1.23",
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutDouble("double-val", 1.23)
			},
		},
		{
			name: "right non string double input value",
			keyModel: dbmodel.KeyValue{
				Key:   "double-val",
				Type:  dbmodel.Float64Type,
				Value: 25.6,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutDouble("double-val", 25.6)
			},
		},
		{
			name: "right non string json number double input value",
			keyModel: dbmodel.KeyValue{
				Key:   "double-val",
				Type:  dbmodel.Float64Type,
				Value: json.Number("123.56"),
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutDouble("double-val", 123.56)
			},
		},
		{
			name: "wrong non string float input value",
			keyModel: dbmodel.KeyValue{
				Key:   "double-val",
				Type:  dbmodel.Float64Type,
				Value: true,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("double-val", "invalid float64 type in true")
			},
		},
		{
			name: "wrong binary input value",
			keyModel: dbmodel.KeyValue{
				Key:   "binary-val",
				Type:  dbmodel.BinaryType,
				Value: wrongValue,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("binary-val", "Can't convert the type binary for the key binary-val: encoding/hex: invalid byte: U+0077 'w'")
			},
		},
		{
			name: "right binary input value",
			keyModel: dbmodel.KeyValue{
				Key:   "binary-val",
				Type:  dbmodel.BinaryType,
				Value: hex.EncodeToString([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x64, 0x7D, 0x98}),
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutEmptyBytes("binary-val").FromRaw([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x64, 0x7D, 0x98})
			},
		},
		{
			name: "non-string input value with string type",
			keyModel: dbmodel.KeyValue{
				Key:   "bool-val",
				Type:  dbmodel.StringType,
				Value: 123,
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("bool-val", "invalid string type in 123")
			},
		},
		{
			name: "right string input value",
			keyModel: dbmodel.KeyValue{
				Key:   "string-val",
				Type:  dbmodel.StringType,
				Value: "right-value",
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("string-val", "right-value")
			},
		},
		{
			name: "unknown type",
			keyModel: dbmodel.KeyValue{
				Key:   "unknown",
				Type:  dbmodel.ValueType("unknown"),
				Value: "any",
			},
			expectedValueFn: func(p pcommon.Map) {
				p.PutStr("unknown", "<Unknown Jaeger TagType \"unknown\">")
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			expected := pcommon.NewMap()
			test.expectedValueFn(expected)
			got := pcommon.NewMap()
			dbTagsToAttributes([]dbmodel.KeyValue{test.keyModel}, got)
			assert.Equal(t, expected, got)
		})
	}
}

// TestDbTagsToAttributes_NonFiniteDoubles reads back the string tokens that
// ToDBModel stores for NaN and the infinities. NaN never equals itself, so the
// cases are checked with math.IsNaN instead of a map comparison.
func TestDbTagsToAttributes_NonFiniteDoubles(t *testing.T) {
	got := pcommon.NewMap()
	dbTagsToAttributes([]dbmodel.KeyValue{
		{Key: "nan", Type: dbmodel.Float64Type, Value: "NaN"},
		{Key: "pos-inf", Type: dbmodel.Float64Type, Value: "Infinity"},
		{Key: "neg-inf", Type: dbmodel.Float64Type, Value: "-Infinity"},
		{Key: "word", Type: dbmodel.StringType, Value: "NaN"},
	}, got)

	nan, ok := got.Get("nan")
	require.True(t, ok)
	assert.True(t, math.IsNaN(nan.Double()))
	posInf, ok := got.Get("pos-inf")
	require.True(t, ok)
	assert.True(t, math.IsInf(posInf.Double(), 1))
	negInf, ok := got.Get("neg-inf")
	require.True(t, ok)
	assert.True(t, math.IsInf(negInf.Double(), -1))
	word, ok := got.Get("word")
	require.True(t, ok)
	assert.Equal(t, pcommon.ValueTypeStr, word.Type())
	assert.Equal(t, "NaN", word.Str())
}

// TestDbSpanToScope_IgnoresNonStringTags checks that a double attribute that happens to be
// named like the scope metadata stays an attribute, even though a non-finite double is
// stored as a string token.
func TestDbSpanToScope_IgnoresNonStringTags(t *testing.T) {
	span := &dbmodel.Span{Tags: []dbmodel.KeyValue{
		{Key: conventions.AttributeOtelScopeName, Type: dbmodel.Float64Type, Value: "NaN"},
		{Key: conventions.AttributeOtelScopeVersion, Type: dbmodel.StringType, Value: "1.0"},
	}}
	scopeSpans := ptrace.NewScopeSpans()
	dbSpanToScope(span, scopeSpans)
	assert.Empty(t, scopeSpans.Scope().Name())
	assert.Empty(t, scopeSpans.Scope().Version())
	assert.Len(t, span.Tags, 2)

	span.Tags[0] = dbmodel.KeyValue{Key: conventions.AttributeOtelScopeName, Type: dbmodel.StringType, Value: "lib"}
	dbSpanToScope(span, scopeSpans)
	assert.Equal(t, "lib", scopeSpans.Scope().Name())
	assert.Equal(t, "1.0", scopeSpans.Scope().Version())
	assert.Empty(t, span.Tags)
}

func TestFromDBModelErrors(t *testing.T) {
	tests := []struct {
		name    string
		err     string
		dbSpans []dbmodel.Span
	}{
		{
			name: "wrong trace-id",
			dbSpans: []dbmodel.Span{{
				TraceID: dbmodel.TraceID("000000000000000000000000trace-id"),
				SpanID:  dbmodel.SpanID("0123456789abcdef"),
			}},
			err: "encoding/hex: invalid byte: U+0074 't'",
		},
		{
			name: "wrong span-id",
			dbSpans: []dbmodel.Span{{
				TraceID: dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
				SpanID:  dbmodel.SpanID("000000000span-id"),
			}},
			err: "encoding/hex: invalid byte: U+0073 's'",
		},
		{
			name: "wrong parent span-id",
			dbSpans: []dbmodel.Span{{
				TraceID:      dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
				SpanID:       dbmodel.SpanID("0123456789abcdef"),
				ParentSpanID: dbmodel.SpanID("00parent-span-id"),
			}},
			err: "encoding/hex: invalid byte: U+0070 'p'",
		},
		{
			name: "wrong-ref-trace-id",
			dbSpans: []dbmodel.Span{{
				TraceID: dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
				SpanID:  dbmodel.SpanID("0123456789abcdef"),
				References: []dbmodel.Reference{{
					TraceID: dbmodel.TraceID("00000000000000000000ref-trace-id"),
					SpanID:  dbmodel.SpanID("0123456789abcdef"),
				}},
			}},
			err: "encoding/hex: invalid byte: U+0072 'r'",
		},
		{
			name: "wrong-ref-span-id",
			dbSpans: []dbmodel.Span{{
				TraceID: dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
				SpanID:  dbmodel.SpanID("0123456789abcdef"),
				References: []dbmodel.Reference{{
					TraceID: dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
					SpanID:  dbmodel.SpanID("00000ref-span-id"),
				}},
			}},
			err: "encoding/hex: invalid byte: U+0072 'r'",
		},
		{
			name: "wrong parent span-id with valid trace-id",
			dbSpans: []dbmodel.Span{{
				TraceID:      dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
				SpanID:       dbmodel.SpanID("0123456789abcdef"),
				ParentSpanID: dbmodel.SpanID("00000invalid-par"),
			}},
			err: "encoding/hex: invalid byte: U+0069 'i'",
		},
		{
			name: "short non-empty ref trace-id",
			dbSpans: []dbmodel.Span{{
				TraceID: dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
				SpanID:  dbmodel.SpanID("0123456789abcdef"),
				References: []dbmodel.Reference{{
					TraceID: dbmodel.TraceID("0123456789abcdef"),
					SpanID:  dbmodel.SpanID("0123456789abcdef"),
				}},
			}},
			err: "trace ID from DB must be 32 chars",
		},
		{
			name: "short non-empty ref span-id",
			dbSpans: []dbmodel.Span{{
				TraceID: dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
				SpanID:  dbmodel.SpanID("0123456789abcdef"),
				References: []dbmodel.Reference{{
					TraceID: dbmodel.TraceID("0123456789abcdef0123456789abcdef"),
					SpanID:  dbmodel.SpanID("01234567"),
				}},
			}},
			err: "span ID from DB must be 16 chars",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := FromDBModel(test.dbSpans)
			require.ErrorContains(t, err, test.err)
		})
	}
}

func TestDbSpanRefsToSpanEvents(t *testing.T) {
	traceID := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xAB, 0xCD, 0xEF, 0x01, 0x23, 0x45, 0x67, 0x89, 0xAB, 0xCD, 0xEF}
	spanID := [8]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xAB, 0xCD, 0xEF}
	wantLink := func(tID pcommon.TraceID, sID pcommon.SpanID, refType string) ptrace.SpanLink {
		link := ptrace.NewSpanLink()
		link.SetTraceID(tID)
		link.SetSpanID(sID)
		link.Attributes().PutStr(conventions.AttributeOpentracingRefType, refType)
		return link
	}
	tests := []struct {
		name            string
		refs            []dbmodel.Reference
		excludeParentID dbmodel.SpanID
		want            []ptrace.SpanLink
		errContains     string
	}{
		{
			name: "empty trace and span IDs stay zero",
			refs: []dbmodel.Reference{{RefType: dbmodel.FollowsFrom}},
			want: []ptrace.SpanLink{
				wantLink(pcommon.TraceID{}, pcommon.SpanID{}, conventions.AttributeOpentracingRefTypeFollowsFrom),
			},
		},
		{
			name: "empty trace ID with valid span ID",
			refs: []dbmodel.Reference{{
				SpanID:  getDbSpanIdFromByteArray(spanID),
				RefType: dbmodel.FollowsFrom,
			}},
			want: []ptrace.SpanLink{
				wantLink(pcommon.TraceID{}, pcommon.SpanID(spanID), conventions.AttributeOpentracingRefTypeFollowsFrom),
			},
		},
		{
			name: "valid trace ID with empty span ID",
			refs: []dbmodel.Reference{{
				TraceID: getDbTraceIdFromByteArray(traceID),
				RefType: dbmodel.FollowsFrom,
			}},
			want: []ptrace.SpanLink{
				wantLink(pcommon.TraceID(traceID), pcommon.SpanID{}, conventions.AttributeOpentracingRefTypeFollowsFrom),
			},
		},
		{
			name: "empty ChildOf reference is not mistaken for a parent reference",
			refs: []dbmodel.Reference{{RefType: dbmodel.ChildOf}},
			want: []ptrace.SpanLink{
				wantLink(pcommon.TraceID{}, pcommon.SpanID{}, conventions.AttributeOpentracingRefTypeChildOf),
			},
		},
		{
			name: "parent reference skipped alongside attribute-only link",
			refs: []dbmodel.Reference{
				{
					TraceID: getDbTraceIdFromByteArray(traceID),
					SpanID:  getDbSpanIdFromByteArray(spanID),
					RefType: dbmodel.ChildOf,
				},
				{RefType: dbmodel.FollowsFrom},
			},
			excludeParentID: getDbSpanIdFromByteArray(spanID),
			want: []ptrace.SpanLink{
				wantLink(pcommon.TraceID{}, pcommon.SpanID{}, conventions.AttributeOpentracingRefTypeFollowsFrom),
			},
		},
		{
			name: "non-empty invalid trace ID is still validated",
			refs: []dbmodel.Reference{{
				TraceID: dbmodel.TraceID("0123456789abcdef"),
				SpanID:  getDbSpanIdFromByteArray(spanID),
			}},
			errContains: "trace ID from DB must be 32 chars",
		},
		{
			name: "non-empty invalid span ID is still validated",
			refs: []dbmodel.Reference{{
				TraceID: getDbTraceIdFromByteArray(traceID),
				SpanID:  dbmodel.SpanID("01234567"),
			}},
			errContains: "span ID from DB must be 16 chars",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			links := ptrace.NewSpanLinkSlice()
			err := dbSpanRefsToSpanEvents(tt.refs, tt.excludeParentID, links)
			if tt.errContains != "" {
				require.ErrorContains(t, err, tt.errContains)
				return
			}
			require.NoError(t, err)
			require.Equal(t, len(tt.want), links.Len())
			for i, want := range tt.want {
				require.NoError(t, ptracetest.CompareSpanLink(want, links.At(i)))
			}
		})
	}
}

func TestSetParentId(t *testing.T) {
	parentSpanId := [8]byte{0xF1, 0xF2, 0xF3, 0xF4, 0xF5, 0xF6, 0xF7, 0xF8}
	trace, err := FromDBModel([]dbmodel.Span{{
		TraceID:      dbmodel.TraceID("00000000000000000000000000000001"),
		SpanID:       dbmodel.SpanID("0000000000000001"),
		ParentSpanID: getDbSpanIdFromByteArray(parentSpanId),
	}})
	require.NoError(t, err)
	assert.Equal(t, pcommon.SpanID(parentSpanId), trace.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).ParentSpanID())
}

func TestParentIdWhenRefTraceIdIsDifferent(t *testing.T) {
	traceId := getDbTraceIdFromByteArray([16]byte{0xF1, 0xF2, 0xF3, 0xF4, 0xF5, 0xF6, 0xF7, 0xF8, 0xF9, 0xFA, 0xFB, 0xFC, 0xFD, 0xFE, 0xFF, 0x80})
	refTraceId := getDbTraceIdFromByteArray([16]byte{0xF1, 0xF2, 0xF3, 0xF4, 0xF5, 0xF6, 0xF7, 0xF8, 0xF9, 0xFA, 0xFB, 0xFC, 0xFD, 0xFE, 0xFF, 0x81})
	trace, err := FromDBModel([]dbmodel.Span{{
		TraceID: traceId,
		SpanID:  dbmodel.SpanID("0000000000000001"),
		References: []dbmodel.Reference{{
			TraceID: refTraceId,
			SpanID:  dbmodel.SpanID("0000000000000002"),
		}},
	}})
	require.NoError(t, err)
	assert.True(t, trace.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).ParentSpanID().IsEmpty())
}

func TestDbSpanToSpan(t *testing.T) {
	traceID := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xAB, 0xCD, 0xEF, 0x01, 0x23, 0x45, 0x67, 0x89, 0xAB, 0xCD, 0xEF}
	spanID := [8]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xAB, 0xCD, 0xEF}
	otherTraceID := [16]byte{0xF1, 0xF2, 0xF3, 0xF4, 0xF5, 0xF6, 0xF7, 0xF8, 0xF9, 0xFA, 0xFB, 0xFC, 0xFD, 0xFE, 0xFF, 0x80}
	otherSpanID := [8]byte{0xF1, 0xF2, 0xF3, 0xF4, 0xF5, 0xF6, 0xF7, 0xF8}
	startTime := time.Date(2021, 8, 15, 10, 30, 0, 123456000, time.UTC)
	eventTime := time.Date(2021, 8, 15, 10, 30, 5, 0, time.UTC)
	const durationMicros = 42

	baseSpan := func() dbmodel.Span {
		return dbmodel.Span{
			TraceID:       getDbTraceIdFromByteArray(traceID),
			SpanID:        getDbSpanIdFromByteArray(spanID),
			OperationName: "test-operation",
			StartTime:     model.TimeAsEpochMicroseconds(startTime),
			Duration:      durationMicros,
			Flags:         1,
		}
	}
	withSpanKind := func(kind string) dbmodel.Span {
		s := baseSpan()
		s.Tags = []dbmodel.KeyValue{
			{Key: model.SpanKindKey, Type: dbmodel.StringType, Value: kind},
		}
		return s
	}
	mutate := func(mod func(*dbmodel.Span)) dbmodel.Span {
		s := baseSpan()
		mod(&s)
		return s
	}
	baseWant := func() ptrace.Span {
		span := ptrace.NewSpan()
		span.SetTraceID(pcommon.TraceID(traceID))
		span.SetSpanID(pcommon.SpanID(spanID))
		span.SetName("test-operation")
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(startTime.Add(durationMicros * time.Microsecond)))
		span.SetFlags(1)
		return span
	}
	wantSpan := func(mod func(ptrace.Span)) ptrace.Span {
		span := baseWant()
		mod(span)
		return span
	}

	tests := []struct {
		name   string
		dbSpan dbmodel.Span
		want   ptrace.Span
	}{
		{
			name:   "span with no tags",
			dbSpan: baseSpan(),
			want:   baseWant(),
		},
		{
			name: "span with only non-special tags",
			dbSpan: mutate(func(s *dbmodel.Span) {
				s.Tags = []dbmodel.KeyValue{
					{Key: "string-key", Type: dbmodel.StringType, Value: "string-value"},
					{Key: "int-key", Type: dbmodel.Int64Type, Value: int64(42)},
					{Key: "bool-key", Type: dbmodel.BoolType, Value: true},
					{Key: "double-key", Type: dbmodel.Float64Type, Value: 3.14},
				}
			}),
			want: wantSpan(func(span ptrace.Span) {
				span.Attributes().PutStr("string-key", "string-value")
				span.Attributes().PutInt("int-key", 42)
				span.Attributes().PutBool("bool-key", true)
				span.Attributes().PutDouble("double-key", 3.14)
			}),
		},
		{
			name: "span with lowercase otel status code tag",
			dbSpan: mutate(func(s *dbmodel.Span) {
				s.Tags = []dbmodel.KeyValue{
					{Key: conventions.OtelStatusCode, Type: dbmodel.StringType, Value: "error"},
				}
			}),
			want: wantSpan(func(span ptrace.Span) {
				span.Status().SetCode(ptrace.StatusCodeError)
			}),
		},
		{
			name:   "span with client kind",
			dbSpan: withSpanKind("client"),
			want: wantSpan(func(span ptrace.Span) {
				span.SetKind(ptrace.SpanKindClient)
			}),
		},
		{
			name:   "span with server kind",
			dbSpan: withSpanKind("server"),
			want: wantSpan(func(span ptrace.Span) {
				span.SetKind(ptrace.SpanKindServer)
			}),
		},
		{
			name:   "span with unspecified kind",
			dbSpan: withSpanKind("unknown"),
			want: wantSpan(func(span ptrace.Span) {
				span.SetKind(ptrace.SpanKindUnspecified)
			}),
		},
		{
			name: "span with logs and references",
			dbSpan: mutate(func(s *dbmodel.Span) {
				s.Logs = []dbmodel.Log{{
					Timestamp: model.TimeAsEpochMicroseconds(eventTime),
					Fields: []dbmodel.KeyValue{
						{Key: eventNameAttr, Type: dbmodel.StringType, Value: "log-event"},
						{Key: "log-key", Type: dbmodel.StringType, Value: "log-value"},
					},
				}}
				s.References = []dbmodel.Reference{{
					RefType: dbmodel.FollowsFrom,
					TraceID: getDbTraceIdFromByteArray(otherTraceID),
					SpanID:  getDbSpanIdFromByteArray(otherSpanID),
				}}
			}),
			want: wantSpan(func(span ptrace.Span) {
				event := span.Events().AppendEmpty()
				event.SetTimestamp(pcommon.NewTimestampFromTime(eventTime))
				event.SetName("log-event")
				event.Attributes().PutStr("log-key", "log-value")

				// a cross-trace reference becomes a link, not the parent span
				link := span.Links().AppendEmpty()
				link.SetTraceID(pcommon.TraceID(otherTraceID))
				link.SetSpanID(pcommon.SpanID(otherSpanID))
				link.Attributes().PutStr(
					conventions.AttributeOpentracingRefType,
					conventions.AttributeOpentracingRefTypeFollowsFrom,
				)
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			span := ptrace.NewSpan()
			require.NoError(t, dbSpanToSpan(&tt.dbSpan, span))
			require.NoError(t, ptracetest.CompareSpan(tt.want, span), "converted span does not match the expected span")
			// CompareSpan does not look at the flags field, so pin it explicitly.
			assert.Equal(t, tt.want.Flags(), span.Flags())
		})
	}
}

func TestDbProcessToResource(t *testing.T) {
	tests := []struct {
		name          string
		process       dbmodel.Process
		expectedAttrs map[string]any
		description   string
	}{
		{
			name: "process with service name and tags",
			process: dbmodel.Process{
				ServiceName: "test-service",
				Tags: []dbmodel.KeyValue{
					{Key: "key1", Value: "value1", Type: dbmodel.StringType},
					{Key: "key2", Value: "value2", Type: dbmodel.StringType},
				},
			},
			expectedAttrs: map[string]any{
				string(conventions.ServiceNameKey): "test-service",
				"key1":                             "value1",
				"key2":                             "value2",
			},
			description: "Process with service name should trigger first branch",
		},
		{
			name: "process with empty service name and tags",
			process: dbmodel.Process{
				ServiceName: "",
				Tags: []dbmodel.KeyValue{
					{Key: "key1", Value: "value1", Type: dbmodel.StringType},
					{Key: "key2", Value: "value2", Type: dbmodel.StringType},
				},
			},
			expectedAttrs: map[string]any{
				"key1": "value1",
				"key2": "value2",
			},
			description: "Process with empty service name should trigger else branch",
		},
		{
			name: "process with noServiceName and tags",
			process: dbmodel.Process{
				ServiceName: noServiceName,
				Tags: []dbmodel.KeyValue{
					{Key: "key1", Value: "value1", Type: dbmodel.StringType},
				},
			},
			expectedAttrs: map[string]any{
				"key1": "value1",
			},
			description: "Process with noServiceName should trigger else branch",
		},
		{
			name: "process with empty service name and no tags",
			process: dbmodel.Process{
				ServiceName: "",
				Tags:        nil,
			},
			expectedAttrs: map[string]any{},
			description:   "Process with no service name and no tags should return early",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource := pcommon.NewResource()
			dbProcessToResource(tt.process, resource)

			// Instead of comparing the entire map structure, compare individual attributes
			attrs := resource.Attributes()
			for key, expectedValue := range tt.expectedAttrs {
				actualValue, exists := attrs.Get(key)
				assert.True(t, exists, "Expected attribute %s to exist", key)

				// Fixed: Replace switch with if-then as suggested by linter
				if v, ok := expectedValue.(string); ok {
					assert.Equal(t, v, actualValue.Str(), "Attribute %s value mismatch", key)
				}
			}

			// Verify the total number of attributes matches
			assert.Equal(t, len(tt.expectedAttrs), attrs.Len(), "Total attribute count mismatch")
		})
	}
}

func TestGetTraceStateFromAttrs(t *testing.T) {
	tests := []struct {
		name               string
		attrs              map[string]any
		expectedTraceState string
		expectedAttrCount  int
		description        string
	}{
		{
			name: "attrs with w3c trace state",
			attrs: map[string]any{
				tagW3CTraceState: "vendor1=value1,vendor2=value2",
				"other-attr":     "other-value",
			},
			expectedTraceState: "vendor1=value1,vendor2=value2",
			expectedAttrCount:  1,
			description:        "Should extract and remove W3C trace state",
		},
		{
			name: "attrs without w3c trace state",
			attrs: map[string]any{
				"other-attr": "other-value",
			},
			expectedTraceState: "",
			expectedAttrCount:  1,
			description:        "Should return empty string when no trace state",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attrs := pcommon.NewMap()
			require.NoError(t, attrs.FromRaw(tt.attrs))
			traceState := getTraceStateFromAttrs(attrs)
			assert.Equal(t, tt.expectedTraceState, traceState, tt.description)
			assert.Equal(t, tt.expectedAttrCount, attrs.Len(), "Attribute count should match expected")
		})
	}
}

func TestSetInternalSpanStatus(t *testing.T) {
	okStatus := ptrace.NewStatus()
	okStatus.SetCode(ptrace.StatusCodeOk)
	errorStatus := ptrace.NewStatus()
	errorStatus.SetCode(ptrace.StatusCodeError)
	errorStatusWithMessage := ptrace.NewStatus()
	errorStatusWithMessage.SetCode(ptrace.StatusCodeError)
	errorStatusWithMessage.SetMessage("Error: Invalid argument")
	tests := []struct {
		name             string
		attrs            map[string]any
		status           ptrace.Status
		expectedAttrs    map[string]any
		attrsModifiedLen int // Length of attributes map after dropping converted fields
	}{
		{
			name: "status.code is set as string",
			attrs: map[string]any{
				conventions.OtelStatusCode: statusOk,
			},
			status:           okStatus,
			attrsModifiedLen: 0,
		},
		{
			name: "status.code, status.message and error tags are set",
			attrs: map[string]any{
				conventions.OtelStatusCode:        statusError,
				conventions.OtelStatusDescription: "Error: Invalid argument",
			},
			status:           errorStatusWithMessage,
			attrsModifiedLen: 0,
		},
		{
			name: "HTTP status code does not set span status",
			attrs: map[string]any{
				conventions.HTTPResponseStatusCodeKey: 500,
			},
			status: ptrace.NewStatus(),
			expectedAttrs: map[string]any{
				conventions.HTTPResponseStatusCodeKey: 500,
			},
			attrsModifiedLen: 1,
		},
		{
			name: "HTTP status code and message remain attributes",
			attrs: map[string]any{
				conventions.HTTPResponseStatusCodeKey: 404,
				"http.status_message":                 "HTTP 404: Not Found",
			},
			status: ptrace.NewStatus(),
			expectedAttrs: map[string]any{
				conventions.HTTPResponseStatusCodeKey: 404,
				"http.status_message":                 "HTTP 404: Not Found",
			},
			attrsModifiedLen: 2,
		},
		{
			name: "Explicit status is decoded while HTTP attributes remain",
			attrs: map[string]any{
				conventions.OtelStatusCode:            statusError,
				conventions.HTTPResponseStatusCodeKey: 500,
				"http.status_message":                 "Server Error",
			},
			status: errorStatus,
			expectedAttrs: map[string]any{
				conventions.HTTPResponseStatusCodeKey: 500,
				"http.status_message":                 "Server Error",
			},
			attrsModifiedLen: 2,
		},
		{
			name: "error tag set and message present",
			attrs: map[string]any{
				tagError:                          true,
				conventions.OtelStatusDescription: "Error: Invalid argument",
			},
			status:           errorStatusWithMessage,
			attrsModifiedLen: 0,
		},
		{
			name: "Error status does not source message from HTTP attribute",
			attrs: map[string]any{
				tagError:              true,
				"http.status_message": "HTTP 404: Not Found",
			},
			status: errorStatus,
			expectedAttrs: map[string]any{
				"http.status_message": "HTTP 404: Not Found",
			},
			attrsModifiedLen: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			span := ptrace.NewSpan()
			status := span.Status()
			attrs := pcommon.NewMap()
			require.NoError(t, attrs.FromRaw(test.attrs))
			setSpanStatus(attrs, span)
			assert.Equal(t, test.status, status)
			assert.Equal(t, test.attrsModifiedLen, attrs.Len())
			for key, expected := range test.expectedAttrs {
				actual, ok := attrs.Get(key)
				require.True(t, ok, "Expected attribute %s to exist", key)
				switch expected := expected.(type) {
				case int:
					assert.Equal(t, int64(expected), actual.Int(), "Attribute %s value mismatch", key)
				case string:
					assert.Equal(t, expected, actual.Str(), "Attribute %s value mismatch", key)
				default:
					t.Fatalf("unsupported expected attribute type %T", expected)
				}
			}
		})
	}
}

func TestDBSpanKindToOTELSpanKind(t *testing.T) {
	tests := []struct {
		jSpanKind    string
		otlpSpanKind ptrace.SpanKind
	}{
		{
			jSpanKind:    "client",
			otlpSpanKind: ptrace.SpanKindClient,
		},
		{
			jSpanKind:    "server",
			otlpSpanKind: ptrace.SpanKindServer,
		},
		{
			jSpanKind:    "producer",
			otlpSpanKind: ptrace.SpanKindProducer,
		},
		{
			jSpanKind:    "consumer",
			otlpSpanKind: ptrace.SpanKindConsumer,
		},
		{
			jSpanKind:    "internal",
			otlpSpanKind: ptrace.SpanKindInternal,
		},
		{
			jSpanKind:    "all-others",
			otlpSpanKind: ptrace.SpanKindUnspecified,
		},
	}

	for _, test := range tests {
		t.Run(test.jSpanKind, func(t *testing.T) {
			assert.Equal(t, test.otlpSpanKind, dbSpanKindToOTELSpanKind(test.jSpanKind))
		})
	}
}

func TestDbSpanKindToOTELSpanKind_DefaultCase(t *testing.T) {
	result := dbSpanKindToOTELSpanKind("unknown-span-kind")
	assert.Equal(t, ptrace.SpanKindUnspecified, result)

	result = dbSpanKindToOTELSpanKind("")
	assert.Equal(t, ptrace.SpanKindUnspecified, result)

	result = dbSpanKindToOTELSpanKind("invalid")
	assert.Equal(t, ptrace.SpanKindUnspecified, result)
}

func TestSetInternalSpanStatus_DefaultCase(t *testing.T) {
	span := ptrace.NewSpan()
	status := span.Status()
	attrs := pcommon.NewMap()

	attrs.PutStr(conventions.OtelStatusCode, "UNKNOWN_STATUS")

	setSpanStatus(attrs, span)

	assert.Equal(t, ptrace.StatusCodeUnset, status.Code())
	assert.Empty(t, status.Message())
}

func TestRoundTrip_LinkWithOnlyAttributes(t *testing.T) {
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID([16]byte{1}))
	span.SetSpanID(pcommon.SpanID([8]byte{2}))
	link := span.Links().AppendEmpty()
	link.Attributes().PutStr("link-key", "link-value")

	dbSpans := ToDBModel(td)
	require.Len(t, dbSpans, 1)
	require.Len(t, dbSpans[0].References, 1)
	assert.Empty(t, dbSpans[0].References[0].TraceID)
	assert.Empty(t, dbSpans[0].References[0].SpanID)

	got, err := FromDBModel(dbSpans)
	require.NoError(t, err)
	gotSpan := got.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	assert.Equal(t, span.TraceID(), gotSpan.TraceID())
	assert.Equal(t, span.SpanID(), gotSpan.SpanID())
	require.Equal(t, 1, gotSpan.Links().Len())
	gotLink := gotSpan.Links().At(0)
	assert.True(t, gotLink.TraceID().IsEmpty())
	assert.True(t, gotLink.SpanID().IsEmpty())
	// ToDBModel stores only reference IDs and ref type, so the link's own
	// attributes are not persisted; FromDBModel adds the default ref type back.
	require.Equal(t, 1, gotLink.Attributes().Len())
	refType, ok := gotLink.Attributes().Get(conventions.AttributeOpentracingRefType)
	require.True(t, ok)
	assert.Equal(t, conventions.AttributeOpentracingRefTypeFollowsFrom, refType.Str())
}

func TestFromDbModel_Fixtures(t *testing.T) {
	tracesData, spansData := loadFixtures(t, 1)
	unmarshaller := ptrace.JSONUnmarshaler{}
	expectedTd, err := unmarshaller.UnmarshalTraces(tracesData)
	require.NoError(t, err)
	spans := ToDBModel(expectedTd)
	assert.Len(t, spans, 1)
	testSpans(t, spansData, spans[0])
	actualTd, err := FromDBModel(spans)
	require.NoError(t, err)
	testTraces(t, tracesData, actualTd)
}

func TestToDbModel_Fixtures_StringTags(t *testing.T) {
	spanData, err := os.ReadFile("fixtures/es_01_string_tags.json")
	require.NoError(t, err)
	var dbSpan dbmodel.Span
	require.NoError(t, json.Unmarshal(spanData, &dbSpan))
	td, err := FromDBModel([]dbmodel.Span{dbSpan})
	require.NoError(t, err)
	expectedTraces := loadTraces(t, 1)
	testTraces(t, expectedTraces, td)
}

func getDbTraceIdFromByteArray(arr [16]byte) dbmodel.TraceID {
	return dbmodel.TraceID(hex.EncodeToString(arr[:]))
}

func getDbSpanIdFromByteArray(arr [8]byte) dbmodel.SpanID {
	return dbmodel.SpanID(hex.EncodeToString(arr[:]))
}

func BenchmarkProtoBatchToInternalTraces(b *testing.B) {
	data, err := os.ReadFile("fixtures.es_01.json")
	require.NoError(b, err)
	var dbSpan dbmodel.Span
	err = json.Unmarshal(data, &dbSpan)
	require.NoError(b, err)
	jb := []dbmodel.Span{dbSpan}

	for b.Loop() {
		_, err := FromDBModel(jb)
		assert.NoError(b, err)
	}
}
