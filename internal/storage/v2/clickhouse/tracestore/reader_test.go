// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"errors"
	"fmt"
	"io"
	stditer "iter"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	chbuffer "github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	chproto "github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

var (
	testReaderConfig = ReaderConfig{
		DefaultSearchDepth:            100,
		MaxSearchDepth:                1000,
		AttributeMetadataCacheMaxSize: 1000,
	}
	testTraceIDsData = [][]any{
		{
			traceIDHex1,
			now.Add(-1 * time.Hour),
			now,
		},
		{
			traceIDHex2,
			time.Time{},
			time.Time{},
		},
	}
	testAttributeMetadata = []dbmodel.AttributeMetadata{
		{AttributeKey: "span.flag", Type: "bool", Level: "span"},
		{AttributeKey: "resource.latency", Type: "double", Level: "resource"},
		{AttributeKey: "scope.attempt", Type: "int", Level: "scope"},
		{AttributeKey: "http.method", Type: "str", Level: "span"},
		{AttributeKey: "http.method", Type: "int", Level: "span"},
		{AttributeKey: "resource.checksum", Type: "bytes", Level: "resource"},
		{AttributeKey: "metadata", Type: "map", Level: "span"},
		{AttributeKey: "tags", Type: "slice", Level: "span"},
		{AttributeKey: "event.attr", Type: "str", Level: "event"},
	}
)

func flattenPageChunks[T any](seq stditer.Seq2[tracestore.PageChunk[[]T], error]) ([]T, error) {
	var results []T
	for chunk, err := range seq {
		if err != nil {
			return nil, err
		}
		if chunk.NextPageToken != "" {
			return nil, errors.New("unexpected next page token")
		}
		results = append(results, chunk.Results...)
	}
	return results, nil
}

func buildTestAttributes() pcommon.Map {
	attrs := pcommon.NewMap()
	attrs.PutBool("login_successful", true)
	attrs.PutDouble("response_time", 0.123)
	attrs.PutInt("attempt_count", 1)
	b := attrs.PutEmptyBytes("file.checksum")
	s := attrs.PutEmptySlice("http.headers")
	m := attrs.PutEmptyMap("http.cookies")

	b.FromRaw([]byte{0x12, 0x34, 0x56, 0x78})
	s.AppendEmpty().SetStr("header1: value1")
	m.PutStr("session_id", "abc123")

	// these attributes will require type lookup from attribute_metadata
	attrs.PutStr("no.metadata", "nonexistent") // no metadata entry
	attrs.PutStr("http.method", "GET")
	attrs.PutStr("span.flag", "true")
	attrs.PutStr("resource.latency", "0.5")
	attrs.PutStr("scope.attempt", "7")
	attrs.PutStr("resource.checksum", "EjRWeA==")
	attrs.PutStr("metadata", "{\"kvlistValue\":{\"values\":[{\"key\":\"key\",\"value\":{\"stringValue\":\"value\"}}]}}")
	attrs.PutStr("tags", "{\"arrayValue\":{\"values\":[{\"intValue\":\"1\"},{\"intValue\":\"2\"},{\"intValue\":\"3\"}]}}")
	attrs.PutStr("event.attr", "event-value")

	return attrs
}

func scanSpanRowFn() func(dest any, src *dbmodel.SpanRow) error {
	return func(dest any, src *dbmodel.SpanRow) error {
		ptrs, ok := dest.([]any)
		if !ok {
			return fmt.Errorf("expected []any for dest, got %T", dest)
		}
		if len(ptrs) != 68 {
			return fmt.Errorf("expected 68 destination arguments, got %d", len(ptrs))
		}

		values := []any{
			&src.ID,
			&src.TraceID,
			&src.TraceState,
			&src.ParentSpanID,
			&src.Name,
			&src.Kind,
			&src.StartTime,
			&src.StatusCode,
			&src.StatusMessage,
			&src.Duration,
			&src.Attributes.BoolKeys,
			&src.Attributes.BoolValues,
			&src.Attributes.DoubleKeys,
			&src.Attributes.DoubleValues,
			&src.Attributes.IntKeys,
			&src.Attributes.IntValues,
			&src.Attributes.StrKeys,
			&src.Attributes.StrValues,
			&src.Attributes.ComplexKeys,
			&src.Attributes.ComplexValues,
			&src.EventNames,
			&src.EventTimestamps,
			&src.EventAttributes.BoolKeys,
			&src.EventAttributes.BoolValues,
			&src.EventAttributes.DoubleKeys,
			&src.EventAttributes.DoubleValues,
			&src.EventAttributes.IntKeys,
			&src.EventAttributes.IntValues,
			&src.EventAttributes.StrKeys,
			&src.EventAttributes.StrValues,
			&src.EventAttributes.ComplexKeys,
			&src.EventAttributes.ComplexValues,
			&src.LinkTraceIDs,
			&src.LinkSpanIDs,
			&src.LinkTraceStates,
			&src.LinkAttributes.BoolKeys,
			&src.LinkAttributes.BoolValues,
			&src.LinkAttributes.DoubleKeys,
			&src.LinkAttributes.DoubleValues,
			&src.LinkAttributes.IntKeys,
			&src.LinkAttributes.IntValues,
			&src.LinkAttributes.StrKeys,
			&src.LinkAttributes.StrValues,
			&src.LinkAttributes.ComplexKeys,
			&src.LinkAttributes.ComplexValues,
			&src.ServiceName,
			&src.ResourceAttributes.BoolKeys,
			&src.ResourceAttributes.BoolValues,
			&src.ResourceAttributes.DoubleKeys,
			&src.ResourceAttributes.DoubleValues,
			&src.ResourceAttributes.IntKeys,
			&src.ResourceAttributes.IntValues,
			&src.ResourceAttributes.StrKeys,
			&src.ResourceAttributes.StrValues,
			&src.ResourceAttributes.ComplexKeys,
			&src.ResourceAttributes.ComplexValues,
			&src.ScopeName,
			&src.ScopeVersion,
			&src.ScopeAttributes.BoolKeys,
			&src.ScopeAttributes.BoolValues,
			&src.ScopeAttributes.DoubleKeys,
			&src.ScopeAttributes.DoubleValues,
			&src.ScopeAttributes.IntKeys,
			&src.ScopeAttributes.IntValues,
			&src.ScopeAttributes.StrKeys,
			&src.ScopeAttributes.StrValues,
			&src.ScopeAttributes.ComplexKeys,
			&src.ScopeAttributes.ComplexValues,
		}

		for i := range ptrs {
			reflect.ValueOf(ptrs[i]).Elem().Set(reflect.ValueOf(values[i]).Elem())
		}
		return nil
	}
}

func scanAttributeMetadataFn() func(dest any, src dbmodel.AttributeMetadata) error {
	return func(dest any, src dbmodel.AttributeMetadata) error {
		ptr, ok := dest.(*dbmodel.AttributeMetadata)
		if !ok {
			return fmt.Errorf("expected *dbmodel.AttributeMetadata for dest, got %T", dest)
		}
		*ptr = src
		return nil
	}
}

func scanTraceIDFn() func(dest any, src []any) error {
	return func(dest any, src []any) error {
		ptrs, ok := dest.([]any)
		if !ok {
			return fmt.Errorf("expected []any for dest, got %T", dest)
		}
		if len(ptrs) == 1 {
			*ptrs[0].(*string) = src[0].(string)
			return nil
		}
		if len(ptrs) != 3 {
			return fmt.Errorf("expected 3 destination arguments, got %d", len(ptrs))
		}

		ptr, ok := ptrs[0].(*string)
		if !ok {
			return fmt.Errorf("expected *string for dest[0], got %T", ptrs[0])
		}

		startPtr, ok := ptrs[1].(*time.Time)
		if !ok {
			return fmt.Errorf("expected *time.Time for dest[1], got %T", ptrs[1])
		}

		endPtr, ok := ptrs[2].(*time.Time)
		if !ok {
			return fmt.Errorf("expected *time.Time for dest[2], got %T", ptrs[2])
		}

		*ptr = src[0].(string)
		*startPtr = src[1].(time.Time)
		*endPtr = src[2].(time.Time)
		return nil
	}
}

func TestGetTraces_Success(t *testing.T) {
	tests := []struct {
		name   string
		params tracestore.GetTraceParams
		data   []*dbmodel.SpanRow
	}{
		{
			name: "single span",
			params: tracestore.GetTraceParams{
				TraceID: traceID,
			},
			data: singleSpan,
		},
		{
			name: "multiple spans",
			params: tracestore.GetTraceParams{
				TraceID: traceID,
			},
			data: multipleSpans,
		},
		{
			name: "with time range",
			params: tracestore.GetTraceParams{
				TraceID: traceID,
				Start:   now.Add(-1 * time.Hour),
				End:     now,
			},
			data: singleSpan,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectTraceIDTimestamps: {
						Rows: &clickhousetest.Rows[[]any]{
							Data:   [][]any{},
							ScanFn: scanTraceIDFn(),
						},
					},
					nestedSelectSpansByTraceID: {
						Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
							Data:   tt.data,
							ScanFn: scanSpanRowFn(),
						},
						Err: nil,
					},
				},
			}

			telset, _, spans := recordingTelemetry(t)
			reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)
			getTracesIter := reader.GetTraces(context.Background(), tt.params)
			traces, err := jiter.FlattenWithErrors(getTracesIter)

			require.NoError(t, err)
			expectedSpans := []string{"trace"}
			expectedQueries := 2
			if !tt.params.Start.IsZero() || !tt.params.End.IsZero() {
				expectedQueries = 1
			}
			if expectedQueries == 2 {
				expectedSpans = []string{"trace_bounds", "trace"}
			}
			assert.Equal(t, expectedSpans, endedSpanNames(spans))
			require.Len(t, conn.RecordedQueries, expectedQueries)
			clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
			requireTracesEqual(t, tt.data, traces)
		})
	}
}

func TestGetTraces_ErrorCases(t *testing.T) {
	tests := []struct {
		name        string
		driver      *clickhousetest.Driver
		expectedErr string
	}{
		{
			name: "QueryError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectTraceIDTimestamps: {
						Rows: &clickhousetest.Rows[[]any]{
							Data:   [][]any{},
							ScanFn: scanTraceIDFn(),
						},
					},
					nestedSelectSpansByTraceID: {
						Rows: nil,
						Err:  assert.AnError,
					},
				},
			},
			expectedErr: "failed to query trace",
		},
		{
			name: "ScanError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectTraceIDTimestamps: {
						Rows: &clickhousetest.Rows[[]any]{
							Data:   [][]any{},
							ScanFn: scanTraceIDFn(),
						},
					},
					nestedSelectSpansByTraceID: {
						Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
							Data:    singleSpan,
							ScanErr: assert.AnError,
						},
						Err: nil,
					},
				},
			},
			expectedErr: "failed to scan span row",
		},
		{
			name: "CloseError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectTraceIDTimestamps: {
						Rows: &clickhousetest.Rows[[]any]{
							Data:   [][]any{},
							ScanFn: scanTraceIDFn(),
						},
					},
					nestedSelectSpansByTraceID: {
						Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
							Data:     singleSpan,
							ScanFn:   scanSpanRowFn(),
							CloseErr: assert.AnError,
						},
						Err: nil,
					},
				},
			},
			expectedErr: "failed to close rows",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := NewReader(test.driver, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
			iter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{
				TraceID: traceID,
			})
			_, err := jiter.FlattenWithErrors(iter)
			require.ErrorContains(t, err, test.expectedErr)
		})
	}
}

func TestGetTraces_RowsError(t *testing.T) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   [][]any{},
					ScanFn: scanTraceIDFn(),
				},
			},
			nestedSelectSpansByTraceID: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					RowsErr: assert.AnError,
				},
			},
		},
	}
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	iter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{
		TraceID: traceID,
	})
	_, err := jiter.FlattenWithErrors(iter)
	require.ErrorContains(t, err, "failed to read span rows")
}

func TestGetTraces_ScanErrorStopsIteration(t *testing.T) {
	scanCalled := 0

	scanFn := func(dest any, src *dbmodel.SpanRow) error {
		scanCalled++
		if scanCalled == 1 {
			return assert.AnError // simulate scan error on the first row
		}
		return scanSpanRowFn()(dest, src)
	}

	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   [][]any{},
					ScanFn: scanTraceIDFn(),
				},
			},
			nestedSelectSpansByTraceID: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   multipleSpans,
					ScanFn: scanFn,
				},
				Err: nil,
			},
		},
	}

	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	iter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{
		TraceID: traceID,
	})
	_, err := jiter.FlattenWithErrors(iter)
	require.ErrorContains(t, err, "failed to scan span row")
}

func TestGetTraces_YieldFalseOnSuccessStopsIteration(t *testing.T) {
	rows := &clickhousetest.Rows[*dbmodel.SpanRow]{
		Data:   multipleSpans,
		ScanFn: scanSpanRowFn(),
	}
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   [][]any{},
					ScanFn: scanTraceIDFn(),
				},
			},
			nestedSelectSpansByTraceID: {Rows: rows},
		},
	}

	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	getTracesIter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{
		TraceID: traceID,
	}, tracestore.GetTraceParams{
		TraceID: pcommon.TraceID{15: 2},
	})

	var gotTraces []ptrace.Traces
	getTracesIter(func(traces []ptrace.Traces, err error) bool {
		require.NoError(t, err)
		gotTraces = append(gotTraces, traces...)
		return false // stop iteration after the first span
	})

	require.Len(t, gotTraces, 1)
	requireTracesEqual(t, multipleSpans[0:1], gotTraces)
	// The consumer stopped during the first trace, so only that trace's timestamps
	// lookup and span query ran; the second trace is never queried.
	require.Len(t, conn.RecordedQueries, 2)
	require.True(t, rows.Closed)
}

func TestGetTraces_YieldFalseSkipsRowsError(t *testing.T) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   [][]any{},
					ScanFn: scanTraceIDFn(),
				},
			},
			nestedSelectSpansByTraceID: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:    multipleSpans,
					ScanFn:  scanSpanRowFn(),
					RowsErr: assert.AnError,
				},
				Err: nil,
			},
		},
	}

	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	getTracesIter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{
		TraceID: traceID,
	})

	called := 0
	getTracesIter(func(_ []ptrace.Traces, err error) bool {
		called++
		require.NoError(t, err)
		return false
	})

	require.Equal(t, 1, called)
}

func TestGetTraces_BoundsUnboundedByTraceTimestamps(t *testing.T) {
	tests := []struct {
		name             string
		traceID          pcommon.TraceID
		hex              string
		timestampRows    [][]any
		expectedSpanArgs []any
	}{
		{
			name:          "bounds found bounds the query",
			traceID:       traceID,
			hex:           traceIDHex1,
			timestampRows: [][]any{{traceIDHex1, now.Add(-2 * time.Hour), now.Add(-1 * time.Hour)}},
			expectedSpanArgs: []any{
				traceID,
				now.Add(-2 * time.Hour).UnixNano(),
				now.Add(-1 * time.Hour).UnixNano(),
			},
		},
		{
			name:          "no timestamps row keeps the query unbounded",
			traceID:       pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}),
			hex:           traceIDHex2,
			timestampRows: [][]any{{traceIDHex2, time.Time{}, time.Time{}}},
			expectedSpanArgs: []any{
				pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectTraceIDTimestamps: {
						Rows: &clickhousetest.Rows[[]any]{
							Data:   tt.timestampRows,
							ScanFn: scanTraceIDFn(),
						},
					},
					nestedSelectSpansByTraceID: {
						Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
							Data:   singleSpan,
							ScanFn: scanSpanRowFn(),
						},
					},
				},
			}

			reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
			getTracesIter := reader.GetTraces(context.Background(), tracestore.GetTraceParams{
				TraceID: tt.traceID,
			})
			traces, err := jiter.FlattenWithErrors(getTracesIter)

			require.NoError(t, err)
			require.Len(t, conn.RecordedQueries, 2)
			clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
			require.Len(t, conn.RecordedArgs, 2)
			require.Equal(t, []any{[]string{tt.hex}}, conn.RecordedArgs[0])
			require.Equal(t, tt.expectedSpanArgs, conn.RecordedArgs[1])
			requireTracesEqual(t, singleSpan, traces)
		})
	}
}

// spanForTrace returns a copy of singleSpan's span attributed to the given trace and span ID.
func spanForTrace(id pcommon.TraceID, spanID string) *dbmodel.SpanRow {
	span := *singleSpan[0]
	span.TraceID = id.String()
	span.ID = spanID
	return &span
}

// TestGetTraces_MixedBounds checks that one call mixing entries with and without caller bounds
// looks up timestamps only for the unbounded entry and runs the lookup once.
func TestGetTraces_MixedBounds(t *testing.T) {
	traceID2 := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2})
	span1 := spanForTrace(traceID, "0000000000000001")
	span2 := spanForTrace(traceID2, "0000000000000002")
	start := now.Add(-3 * time.Hour)
	end := now.Add(-2 * time.Hour)
	lookedUpStart := now.Add(-5 * time.Hour)
	lookedUpEnd := now.Add(-4 * time.Hour)
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   [][]any{{traceIDHex2, lookedUpStart, lookedUpEnd}},
					ScanFn: scanTraceIDFn(),
				},
			},
		},
		// Both span queries carry start and end bounds, so they share the same query text;
		// serve one trace per call.
		QuerySequences: map[string][]*clickhousetest.QueryResponse{
			nestedSelectSpansByTraceID: {
				{Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   []*dbmodel.SpanRow{span1},
					ScanFn: scanSpanRowFn(),
				}},
				{Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   []*dbmodel.SpanRow{span2},
					ScanFn: scanSpanRowFn(),
				}},
			},
		},
	}

	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	getTracesIter := reader.GetTraces(context.Background(),
		tracestore.GetTraceParams{TraceID: traceID, Start: start, End: end},
		tracestore.GetTraceParams{TraceID: traceID2},
	)
	traces, err := jiter.FlattenWithErrors(getTracesIter)

	require.NoError(t, err)
	require.Len(t, conn.RecordedQueries, 3)
	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
	require.Len(t, conn.RecordedArgs, 3)
	// The bounds lookup covers only the entry without caller bounds.
	require.Equal(t, []any{[]string{traceIDHex2}}, conn.RecordedArgs[0])
	// The bounded entry keeps the range the caller gave.
	require.Equal(t, []any{traceID, start.UnixNano(), end.UnixNano()}, conn.RecordedArgs[1])
	// The unbounded entry uses the looked-up bounds.
	require.Equal(t, []any{traceID2, lookedUpStart.UnixNano(), lookedUpEnd.UnixNano()}, conn.RecordedArgs[2])
	// Both traces come back, each bounded by its own range.
	requireTracesEqual(t, []*dbmodel.SpanRow{span1, span2}, traces)
}

// TestGetTraces_MultipleUnboundedBounds checks that several unbounded entries share one bounds
// lookup and that each entry receives the bounds of its own trace.
func TestGetTraces_MultipleUnboundedBounds(t *testing.T) {
	traceID2 := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2})
	traceID3 := pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 3})
	span1 := spanForTrace(traceID, "0000000000000001")
	span2 := spanForTrace(traceID2, "0000000000000002")
	span3 := spanForTrace(traceID3, "0000000000000003")
	start := now.Add(-3 * time.Hour)
	end := now.Add(-2 * time.Hour)
	lookedUpStart1 := now.Add(-7 * time.Hour)
	lookedUpEnd1 := now.Add(-6 * time.Hour)
	lookedUpStart2 := now.Add(-5 * time.Hour)
	lookedUpEnd2 := now.Add(-4 * time.Hour)
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {
				Rows: &clickhousetest.Rows[[]any]{
					Data: [][]any{
						{traceIDHex1, lookedUpStart1, lookedUpEnd1},
						{traceIDHex2, lookedUpStart2, lookedUpEnd2},
					},
					ScanFn: scanTraceIDFn(),
				},
			},
		},
		QuerySequences: map[string][]*clickhousetest.QueryResponse{
			nestedSelectSpansByTraceID: {
				{Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   []*dbmodel.SpanRow{span1},
					ScanFn: scanSpanRowFn(),
				}},
				{Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   []*dbmodel.SpanRow{span3},
					ScanFn: scanSpanRowFn(),
				}},
				{Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   []*dbmodel.SpanRow{span2},
					ScanFn: scanSpanRowFn(),
				}},
			},
		},
	}

	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	getTracesIter := reader.GetTraces(context.Background(),
		tracestore.GetTraceParams{TraceID: traceID},
		tracestore.GetTraceParams{TraceID: traceID3, Start: start, End: end},
		tracestore.GetTraceParams{TraceID: traceID2},
	)
	traces, err := jiter.FlattenWithErrors(getTracesIter)

	require.NoError(t, err)
	require.Len(t, conn.RecordedQueries, 4)
	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
	require.Len(t, conn.RecordedArgs, 4)
	// One lookup covers both unbounded entries; the bounded entry is not looked up.
	require.Equal(t, []any{[]string{traceIDHex1, traceIDHex2}}, conn.RecordedArgs[0])
	// Each entry is bounded by its own range: looked-up, caller-given, looked-up.
	require.Equal(t, []any{traceID, lookedUpStart1.UnixNano(), lookedUpEnd1.UnixNano()}, conn.RecordedArgs[1])
	require.Equal(t, []any{traceID3, start.UnixNano(), end.UnixNano()}, conn.RecordedArgs[2])
	require.Equal(t, []any{traceID2, lookedUpStart2.UnixNano(), lookedUpEnd2.UnixNano()}, conn.RecordedArgs[3])
	requireTracesEqual(t, []*dbmodel.SpanRow{span1, span3, span2}, traces)
}

// TestGetTraces_DuplicateUnboundedBounds checks that repeated unbounded entries with the same
// trace ID share one deduplicated lookup and both receive the looked-up bounds.
func TestGetTraces_DuplicateUnboundedBounds(t *testing.T) {
	span1 := spanForTrace(traceID, "0000000000000001")
	span2 := spanForTrace(traceID, "0000000000000002")
	lookedUpStart := now.Add(-5 * time.Hour)
	lookedUpEnd := now.Add(-4 * time.Hour)
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   [][]any{{traceIDHex1, lookedUpStart, lookedUpEnd}},
					ScanFn: scanTraceIDFn(),
				},
			},
		},
		QuerySequences: map[string][]*clickhousetest.QueryResponse{
			nestedSelectSpansByTraceID: {
				{Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   []*dbmodel.SpanRow{span1},
					ScanFn: scanSpanRowFn(),
				}},
				{Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   []*dbmodel.SpanRow{span2},
					ScanFn: scanSpanRowFn(),
				}},
			},
		},
	}

	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	getTracesIter := reader.GetTraces(context.Background(),
		tracestore.GetTraceParams{TraceID: traceID},
		tracestore.GetTraceParams{TraceID: traceID},
	)
	traces, err := jiter.FlattenWithErrors(getTracesIter)

	require.NoError(t, err)
	require.Len(t, conn.RecordedQueries, 3)
	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
	require.Len(t, conn.RecordedArgs, 3)
	// The repeated ID is looked up once.
	require.Equal(t, []any{[]string{traceIDHex1}}, conn.RecordedArgs[0])
	// Both entries use the looked-up bounds.
	require.Equal(t, []any{traceID, lookedUpStart.UnixNano(), lookedUpEnd.UnixNano()}, conn.RecordedArgs[1])
	require.Equal(t, []any{traceID, lookedUpStart.UnixNano(), lookedUpEnd.UnixNano()}, conn.RecordedArgs[2])
	requireTracesEqual(t, []*dbmodel.SpanRow{span1, span2}, traces)
}

// TestGetTraces_DoesNotMutateCallerEntries checks that inferred bounds stay out of the
// caller's slice, which QueryService reuses for its archive fallback.
func TestGetTraces_DoesNotMutateCallerEntries(t *testing.T) {
	lookedUpStart := now.Add(-5 * time.Hour)
	lookedUpEnd := now.Add(-4 * time.Hour)
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   [][]any{{traceIDHex1, lookedUpStart, lookedUpEnd}},
					ScanFn: scanTraceIDFn(),
				},
			},
			nestedSelectSpansByTraceID: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   singleSpan,
					ScanFn: scanSpanRowFn(),
				},
			},
		},
	}

	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	entries := []tracestore.GetTraceParams{{TraceID: traceID}}
	traces, err := jiter.FlattenWithErrors(reader.GetTraces(context.Background(), entries...))

	require.NoError(t, err)
	require.Len(t, conn.RecordedQueries, 2)
	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
	require.Equal(t, []any{traceID, lookedUpStart.UnixNano(), lookedUpEnd.UnixNano()}, conn.RecordedArgs[1])
	require.True(t, entries[0].Start.IsZero())
	require.True(t, entries[0].End.IsZero())
	requireTracesEqual(t, singleSpan, traces)
}

func TestGetTraces_TimestampLookupError(t *testing.T) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectTraceIDTimestamps: {Err: assert.AnError},
			nestedSelectSpansByTraceID: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   singleSpan,
					ScanFn: scanSpanRowFn(),
				},
			},
		},
	}

	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	_, err := jiter.FlattenWithErrors(reader.GetTraces(context.Background(), tracestore.GetTraceParams{
		TraceID: traceID,
	}))

	require.ErrorContains(t, err, "failed to query trace timestamps")
	require.ErrorIs(t, err, assert.AnError)
	// A failed lookup stops the call before any span query runs.
	require.Len(t, conn.RecordedQueries, 1)
}

func TestGetServices(t *testing.T) {
	tests := []struct {
		name        string
		conn        *clickhousetest.Driver
		expected    []string
		expectError string
	}{
		{
			name: "successfully returns services",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectServices: {
						Rows: &clickhousetest.Rows[dbmodel.Service]{
							Data: []dbmodel.Service{
								{Name: "serviceA"},
								{Name: "serviceB"},
								{Name: "serviceC"},
							},
							ScanFn: func(dest any, src dbmodel.Service) error {
								svc, ok := dest.(*dbmodel.Service)
								if !ok {
									return errors.New("dest is not *dbmodel.Service")
								}
								*svc = src
								return nil
							},
						},
						Err: nil,
					},
				},
			},
			expected: []string{"serviceA", "serviceB", "serviceC"},
		},
		{
			name: "query error",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectServices: {
						Rows: nil,
						Err:  assert.AnError,
					},
				},
			},
			expectError: "failed to query services",
		},
		{
			name: "scan error",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectServices: {
						Rows: &clickhousetest.Rows[dbmodel.Service]{
							Data: []dbmodel.Service{
								{Name: "serviceA"},
								{Name: "serviceB"},
								{Name: "serviceC"},
							},
							ScanErr: assert.AnError,
						},
						Err: nil,
					},
				},
			},
			expectError: "failed to scan row",
		},
		{
			name: "rows error",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectServices: {
						Rows: &clickhousetest.Rows[dbmodel.Service]{
							RowsErr: assert.AnError,
						},
					},
				},
			},
			expectError: "failed to read service rows",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			telset, _, spans := recordingTelemetry(t)
			reader := NewReader(test.conn, NestedLayout{}, testReaderConfig, telset)

			result, err := reader.GetServices(context.Background())

			assert.Equal(t, []string{"services"}, endedSpanNames(spans))
			if test.expectError != "" {
				require.ErrorContains(t, err, test.expectError)
			} else {
				require.NoError(t, err)
				require.Len(t, test.conn.RecordedQueries, 1)
				clickhousetest.VerifyQuerySnapshot(t, test.conn.RecordedQueries...)
				require.Equal(t, test.expected, result)
			}
		})
	}
}

func TestGetOperations(t *testing.T) {
	tests := []struct {
		name        string
		conn        *clickhousetest.Driver
		query       tracestore.OperationQueryParams
		expected    []tracestore.Operation
		expectError string
	}{
		{
			name: "successfully returns operations for all kinds",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectOperationsAllKinds: {
						Rows: &clickhousetest.Rows[dbmodel.Operation]{
							Data: []dbmodel.Operation{
								{Name: "operationA"},
								{Name: "operationB"},
								{Name: "operationC"},
							},
							ScanFn: func(dest any, src dbmodel.Operation) error {
								svc, ok := dest.(*dbmodel.Operation)
								if !ok {
									return errors.New("dest is not *dbmodel.Operation")
								}
								*svc = src
								return nil
							},
						},
						Err: nil,
					},
				},
			},
			query: tracestore.OperationQueryParams{
				ServiceName: "serviceA",
			},
			expected: []tracestore.Operation{
				{
					Name: "operationA",
				},
				{
					Name: "operationB",
				},
				{
					Name: "operationC",
				},
			},
		},
		{
			name: "successfully returns operations by kind",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectOperationsByKind: {
						Rows: &clickhousetest.Rows[dbmodel.Operation]{
							Data: []dbmodel.Operation{
								{Name: "operationA", SpanKind: "server"},
								{Name: "operationB", SpanKind: "server"},
								{Name: "operationC", SpanKind: "server"},
							},
							ScanFn: func(dest any, src dbmodel.Operation) error {
								svc, ok := dest.(*dbmodel.Operation)
								if !ok {
									return errors.New("dest is not *dbmodel.Operation")
								}
								*svc = src
								return nil
							},
						},
						Err: nil,
					},
				},
			},
			query: tracestore.OperationQueryParams{
				ServiceName: "serviceA",
				SpanKind:    "server",
			},
			expected: []tracestore.Operation{
				{
					Name:     "operationA",
					SpanKind: "server",
				},
				{
					Name:     "operationB",
					SpanKind: "server",
				},
				{
					Name:     "operationC",
					SpanKind: "server",
				},
			},
		},
		{
			name: "query error",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectOperationsAllKinds: {
						Rows: nil,
						Err:  assert.AnError,
					},
				},
			},
			expectError: "failed to query operations",
		},
		{
			name: "scan error",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectOperationsAllKinds: {
						Rows: &clickhousetest.Rows[dbmodel.Operation]{
							Data: []dbmodel.Operation{
								{Name: "operationA"},
								{Name: "operationB"},
								{Name: "operationC"},
							},
							ScanErr: assert.AnError,
						},
						Err: nil,
					},
				},
			},
			expectError: "failed to scan row",
		},
		{
			name: "rows error",
			conn: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectOperationsAllKinds: {
						Rows: &clickhousetest.Rows[dbmodel.Operation]{
							RowsErr: assert.AnError,
						},
					},
				},
			},
			expectError: "failed to read operation rows",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			telset, _, spans := recordingTelemetry(t)
			reader := NewReader(test.conn, NestedLayout{}, testReaderConfig, telset)

			result, err := reader.GetOperations(context.Background(), test.query)

			assert.Equal(t, []string{"operations"}, endedSpanNames(spans))
			if test.expectError != "" {
				require.ErrorContains(t, err, test.expectError)
			} else {
				require.NoError(t, err)
				require.Len(t, test.conn.RecordedQueries, 1)
				clickhousetest.VerifyQuerySnapshot(t, test.conn.RecordedQueries...)
				require.Equal(t, test.expected, result)
			}
		})
	}
}

func TestFindTraces_Success(t *testing.T) {
	tests := []struct {
		name string
		data []*dbmodel.SpanRow
	}{
		{
			name: "single span",
			data: singleSpan,
		},
		{
			name: "multiple spans",
			data: multipleSpans,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					nestedSelectSpans: {
						Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
							Data:   tt.data,
							ScanFn: scanSpanRowFn(),
						},
						Err: nil,
					},
				},
			}

			addTraceSearchResponses(conn)
			reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
			findTracesIter := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
				Attributes: pcommon.NewMap(),
			})
			traces, err := jiter.FlattenWithErrors(findTracesIter)

			require.NoError(t, err)
			require.Len(t, conn.RecordedQueries, 3)
			clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
			requireTracesEqual(t, tt.data, traces)
		})
	}
}

func TestFindTraces_WithFilters(t *testing.T) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectAttributeMetadata: {
				Rows: &clickhousetest.Rows[dbmodel.AttributeMetadata]{
					Data:   testAttributeMetadata,
					ScanFn: scanAttributeMetadataFn(),
				},
			},
			nestedSelectSpans: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   multipleSpans,
					ScanFn: scanSpanRowFn(),
				},
				Err: nil,
			},
		},
	}

	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	attributes := buildTestAttributes()

	iter := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
		ServiceName:   "serviceA",
		OperationName: "operationA",
		DurationMin:   1 * time.Nanosecond,
		DurationMax:   1 * time.Second,
		StartTimeMin:  now.Add(-1 * time.Hour),
		StartTimeMax:  now,
		Attributes:    attributes,
		SearchDepth:   5,
	})
	traces, err := jiter.FlattenWithErrors(iter)
	require.NoError(t, err)
	require.Len(t, conn.RecordedQueries, 4)
	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
	requireTracesEqual(t, multipleSpans, traces)
}

func TestFindTraces_SearchDepthExceedsMax(t *testing.T) {
	driver := &clickhousetest.Driver{}
	addTraceSearchResponses(driver)
	reader := NewReader(driver, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	iter := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
		SearchDepth: 10000,
		Attributes:  pcommon.NewMap(),
	})
	_, err := jiter.FlattenWithErrors(iter)
	require.ErrorContains(t, err, "search depth 10000 exceeds maximum allowed 1000")
}

func TestBuildFindTraceIDsQuery_DefaultSearchDepthExceedsMax(t *testing.T) {
	config := testReaderConfig
	config.DefaultSearchDepth = config.MaxSearchDepth + 1
	reader := NewReader(&clickhousetest.Driver{}, NestedLayout{}, config, telemetry.NoopSettings())
	_, _, err := reader.buildFindTraceIDsQuery(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})
	require.EqualError(t, err, "search depth 1001 exceeds maximum allowed 1000")
}

func TestFindTraces_YieldFalseOnSuccessStopsIteration(t *testing.T) {
	rows := &clickhousetest.Rows[*dbmodel.SpanRow]{
		Data:   multipleSpans,
		ScanFn: scanSpanRowFn(),
	}
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			nestedSelectSpans: {Rows: rows},
		},
	}

	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	findTracesIter := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})

	var gotTraces []ptrace.Traces
	findTracesIter(func(traces []ptrace.Traces, err error) bool {
		require.NoError(t, err)
		gotTraces = append(gotTraces, traces...)
		return false // stop iteration after the first span
	})

	require.Len(t, gotTraces, 1)
	requireTracesEqual(t, multipleSpans[0:1], gotTraces)
	require.True(t, rows.Closed)
}

func TestFindTraces_YieldFalseSkipsRowsError(t *testing.T) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			nestedSelectSpans: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:    multipleSpans,
					ScanFn:  scanSpanRowFn(),
					RowsErr: assert.AnError,
				},
				Err: nil,
			},
		},
	}

	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	findTracesIter := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})

	called := 0
	findTracesIter(func(_ []ptrace.Traces, err error) bool {
		called++
		require.NoError(t, err)
		return false
	})

	require.Equal(t, 1, called)
}

func TestFindTraces_ScanErrorStopsIteration(t *testing.T) {
	scanCalled := 0

	scanFn := func(dest any, src *dbmodel.SpanRow) error {
		scanCalled++
		if scanCalled == 1 {
			return assert.AnError // simulate scan error on the first row
		}
		return scanSpanRowFn()(dest, src)
	}

	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			nestedSelectSpans: {
				Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
					Data:   multipleSpans,
					ScanFn: scanFn,
				},
				Err: nil,
			},
		},
	}

	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	iter := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})
	_, err := jiter.FlattenWithErrors(iter)
	require.ErrorContains(t, err, "failed to scan span row")
}

func TestFindTraces_ErrorCases(t *testing.T) {
	tests := []struct {
		name        string
		driver      *clickhousetest.Driver
		expectedErr string
	}{
		{
			name: "QueryError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					nestedSelectSpans: {
						Rows: nil,
						Err:  assert.AnError,
					},
				},
			},
			expectedErr: "failed to query traces",
		},
		{
			name: "ScanError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					nestedSelectSpans: {
						Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
							Data:    singleSpan,
							ScanErr: assert.AnError,
						},
						Err: nil,
					},
				},
			},
			expectedErr: "failed to scan span row",
		},
		{
			name: "RowsError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					nestedSelectSpans: {
						Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{
							RowsErr: assert.AnError,
						},
					},
				},
			},
			expectedErr: "failed to read span rows",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			addTraceSearchResponses(test.driver)
			reader := NewReader(test.driver, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
			iter := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
				Attributes: pcommon.NewMap(),
			})
			_, err := jiter.FlattenWithErrors(iter)
			require.ErrorContains(t, err, test.expectedErr)
		})
	}
}

func TestFindTraces_BuildQueryError(t *testing.T) {
	orig := marshalValueForQuery
	t.Cleanup(func() { marshalValueForQuery = orig })

	marshalValueForQuery = func(pcommon.Value) (string, error) {
		return "", assert.AnError
	}

	attrs := pcommon.NewMap()
	attrs.PutEmptySlice("bad_slice").AppendEmpty()

	reader := NewReader(&clickhousetest.Driver{}, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	iter := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes:  attrs,
		SearchDepth: 1,
	})
	_, err := jiter.FlattenWithErrors(iter)
	require.ErrorContains(t, err, "failed to build query")
}

func TestFindTraceIDs(t *testing.T) {
	driver := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectAttributeMetadata: {
				Rows: &clickhousetest.Rows[dbmodel.AttributeMetadata]{
					Data:   testAttributeMetadata,
					ScanFn: scanAttributeMetadataFn(),
				},
			},
			sql.SearchTraceIDsBase: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   testTraceIDsData,
					ScanFn: scanTraceIDFn(),
				},
				Err: nil,
			},
		},
	}
	addTraceSearchResponses(driver)
	telset, _, spans := recordingTelemetry(t)
	reader := NewReader(driver, NestedLayout{}, testReaderConfig, telset)
	attributes := buildTestAttributes()

	iter := reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		ServiceName:   "serviceA",
		OperationName: "operationA",
		DurationMin:   1 * time.Nanosecond,
		DurationMax:   1 * time.Second,
		StartTimeMin:  now.Add(-1 * time.Hour),
		StartTimeMax:  now,
		Attributes:    attributes,
		SearchDepth:   5,
	})
	ids, err := flattenPageChunks(iter)
	require.NoError(t, err)
	assert.Equal(t, []string{"attribute_metadata", "trace_ids", "trace_bounds"}, endedSpanNames(spans))
	require.Len(t, driver.RecordedQueries, 3)
	clickhousetest.VerifyQuerySnapshot(t, driver.RecordedQueries...)
	require.Equal(t, []tracestore.FoundTraceID{
		{
			TraceID: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}),
			Start:   now.Add(-1 * time.Hour),
			End:     now,
		},
		{
			TraceID: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}),
		},
	}, ids)
}

func TestFindTraceIDs_SearchDepthExceedsMax(t *testing.T) {
	driver := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SearchTraceIDsBase: {
				Rows: &clickhousetest.Rows[[]any]{
					Data: [][]any{
						{
							"00000000000000000000000000000001",
							time.Now().Add(-1 * time.Hour),
							time.Now().Add(-1 * time.Minute),
						},
						{
							"00000000000000000000000000000002",
							time.Now().Add(-2 * time.Hour),
							time.Now().Add(-2 * time.Minute),
						},
					},
					ScanFn: scanTraceIDFn(),
				},
				Err: nil,
			},
		},
	}
	addTraceSearchResponses(driver)
	reader := NewReader(driver, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	iter := reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		SearchDepth: 10000,
	})
	_, err := flattenPageChunks(iter)
	require.ErrorContains(t, err, "search depth 10000 exceeds maximum allowed 1000")
}

func TestFindTraceIDs_YieldFalseOnSuccessStopsIteration(t *testing.T) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SearchTraceIDsBase: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   testTraceIDsData,
					ScanFn: scanTraceIDFn(),
				},
				Err: nil,
			},
		},
	}

	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	findTraceIDsIter := reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})

	var gotTraceIDs []tracestore.FoundTraceID
	findTraceIDsIter(func(chunk tracestore.PageChunk[[]tracestore.FoundTraceID], err error) bool {
		require.NoError(t, err)
		gotTraceIDs = append(gotTraceIDs, chunk.Results...)
		return false // stop iteration after the first trace ID
	})

	require.Len(t, gotTraceIDs, 1)
	require.Equal(t, []tracestore.FoundTraceID{
		{
			TraceID: pcommon.TraceID([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}),
			Start:   now.Add(-1 * time.Hour),
			End:     now,
		},
	}, gotTraceIDs)
}

func TestFindTraceIDs_ScanErrorStopsIteration(t *testing.T) {
	scanCalled := 0

	scanFn := func(dest any, src []any) error {
		scanCalled++
		if scanCalled == 1 {
			return assert.AnError // simulate scan error on the first row
		}
		return scanTraceIDFn()(dest, src)
	}

	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SearchTraceIDsBase: {
				Rows: &clickhousetest.Rows[[]any]{
					Data:   testTraceIDsData,
					ScanFn: scanFn,
				},
				Err: nil,
			},
		},
	}

	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	iter := reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})
	_, err := flattenPageChunks(iter)
	require.ErrorContains(t, err, "failed to scan row")
}

func TestFindTraceIDs_DecodeErrorStopsIteration(t *testing.T) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SearchTraceIDsBase: {
				Rows: &clickhousetest.Rows[[]any]{
					Data: [][]any{
						testTraceIDsData[0],
						{
							"0x",
							time.Now().Add(-2 * time.Hour),
							time.Now().Add(-2 * time.Minute),
						},
						{
							"invalid",
							time.Now().Add(-3 * time.Hour),
							time.Now().Add(-3 * time.Minute),
						},
						testTraceIDsData[1],
					},
					ScanFn: scanTraceIDFn(),
				},
				Err: nil,
			},
		},
	}

	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, ReaderConfig{}, telemetry.NoopSettings())
	iter := reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})
	_, err := flattenPageChunks(iter)
	require.ErrorContains(t, err, "failed to decode trace ID")
}

func TestFindTraceIDs_ShortTraceIDIsAnError(t *testing.T) {
	// A trace_id column that is valid hex but shorter than 16 bytes must be
	// reported as a decode error rather than panic in the array conversion.
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SearchTraceIDsBase: {
				Rows: &clickhousetest.Rows[[]any]{
					Data: [][]any{
						{
							"0001",
							time.Now().Add(-2 * time.Hour),
							time.Now().Add(-2 * time.Minute),
						},
					},
					ScanFn: scanTraceIDFn(),
				},
			},
		},
	}

	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, ReaderConfig{}, telemetry.NoopSettings())
	iter := reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})
	_, err := flattenPageChunks(iter)
	require.ErrorContains(t, err, "failed to decode trace ID")
}

func TestFindTraceIDs_ErrorCases(t *testing.T) {
	tests := []struct {
		name        string
		driver      *clickhousetest.Driver
		expectedErr string
	}{
		{
			name: "QueryError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SearchTraceIDsBase: {
						Rows: nil,
						Err:  assert.AnError,
					},
				},
			},
			expectedErr: "failed to query trace IDs",
		},
		{
			name: "ScanError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SearchTraceIDsBase: {
						Rows: &clickhousetest.Rows[[]any]{
							Data:    testTraceIDsData,
							ScanErr: assert.AnError,
						},
						Err: nil,
					},
				},
			},
			expectedErr: "failed to scan row",
		},
		{
			name: "DecodeError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SearchTraceIDsBase: {
						Rows: &clickhousetest.Rows[[]any]{
							Data: [][]any{
								{
									"0x",
									time.Now().Add(-1 * time.Hour),
									time.Now().Add(-1 * time.Minute),
								},
							},
							ScanFn: scanTraceIDFn(),
						},
						Err: nil,
					},
				},
			},
			expectedErr: "failed to decode trace ID",
		},
		{
			name: "RowsError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SearchTraceIDsBase: {
						Rows: &clickhousetest.Rows[[]any]{
							RowsErr: assert.AnError,
						},
					},
				},
			},
			expectedErr: "failed to read trace ID rows",
		},
		{
			name: "CloseError",
			driver: &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SearchTraceIDsBase: {
						Rows: &clickhousetest.Rows[[]any]{
							CloseErr: assert.AnError,
						},
					},
				},
			},
			expectedErr: "failed to close rows",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			addTraceSearchResponses(test.driver)
			reader := NewReader(test.driver, NestedLayout{}, ReaderConfig{}, telemetry.NoopSettings())
			iter := reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
				Attributes: pcommon.NewMap(),
			})
			_, err := flattenPageChunks(iter)
			require.ErrorContains(t, err, test.expectedErr)
			// A failed candidate search stops the pipeline before the bounds lookup.
			require.Len(t, test.driver.RecordedQueries, 1)
		})
	}
}

func TestFindTraceIDs_BuildQueryError(t *testing.T) {
	orig := marshalValueForQuery
	t.Cleanup(func() { marshalValueForQuery = orig })

	marshalValueForQuery = func(pcommon.Value) (string, error) {
		return "", assert.AnError
	}

	attrs := pcommon.NewMap()
	attrs.PutEmptyMap("bad_map").PutEmpty("key")

	reader := NewReader(&clickhousetest.Driver{}, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	iter := reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes:  attrs,
		SearchDepth: 1,
	})
	_, err := flattenPageChunks(iter)
	require.ErrorContains(t, err, "failed to build query")
}

// The search SQL appends every predicate conditionally, so ClickHouse answers a query
// that omits the service name (RFC 0013).
// TestFindTraceIDs_Pagination covers the fold of RFC 0014 §6.2 inside the reader: the page size
// bounds the search as its depth and the page is the last one, while a token is refused.
func TestFindTraceIDs_Pagination(t *testing.T) {
	driver := &clickhousetest.Driver{}
	addTraceSearchResponses(driver)
	reader := NewReader(driver, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())

	traceIDs, err := flattenPageChunks(reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
		Pagination: &tracestore.Pagination{PageSize: 7},
	}))
	require.NoError(t, err)
	require.Len(t, traceIDs, 1)
	require.Len(t, driver.RecordedArgs, 2)
	assert.Equal(t, []any{uint32(7)}, driver.RecordedArgs[0], "the page size bounds the candidate search")

	_, err = flattenPageChunks(reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
		Pagination: &tracestore.Pagination{PageSize: 7, PageToken: "token"},
	}))
	require.ErrorIs(t, err, tracestore.ErrPaginationUnsupported)
}

func addTraceSearchResponses(conn *clickhousetest.Driver) {
	if conn.QueryResponses == nil {
		conn.QueryResponses = make(map[string]*clickhousetest.QueryResponse)
	}
	if conn.QueryResponses[sql.SearchTraceIDsBase] == nil {
		conn.QueryResponses[sql.SearchTraceIDsBase] = &clickhousetest.QueryResponse{
			Rows: &clickhousetest.Rows[[]any]{Data: testTraceIDsData[:1], ScanFn: scanTraceIDFn()},
		}
	}
	conn.QueryResponses[sql.SelectTraceIDTimestamps] = &clickhousetest.QueryResponse{
		Rows: &clickhousetest.Rows[[]any]{Data: testTraceIDsData, ScanFn: scanTraceIDFn()},
	}
}

// TestFindTraces_StagedQueries checks the arguments of the three search statements: the
// candidate search, the bounds lookup over exactly the candidate IDs, and the span fetch with
// each trace's own bounds in candidate order. The statement text is covered by the snapshots.
func TestFindTraces_StagedQueries(t *testing.T) {
	start := time.Unix(1700000000, 123456789)
	end := start.Add(3*time.Second + 987654321*time.Nanosecond)
	candidates := &clickhousetest.Rows[[]any]{Data: [][]any{{traceIDHex1}, {traceIDHex2}}, ScanFn: scanTraceIDFn()}
	timestamps := &clickhousetest.Rows[[]any]{
		// Bounds rows need not arrive in candidate order.
		Data:   [][]any{{traceIDHex2, start.Add(time.Second), end}, {traceIDHex1, start, end.Add(-time.Second)}},
		ScanFn: scanTraceIDFn(),
	}
	spans := &clickhousetest.Rows[*dbmodel.SpanRow]{Data: multipleSpans, ScanFn: scanSpanRowFn()}
	conn := &clickhousetest.Driver{QueryResponses: map[string]*clickhousetest.QueryResponse{
		sql.SearchTraceIDsBase:      {Rows: candidates},
		sql.SelectTraceIDTimestamps: {Rows: timestamps},
		nestedSelectSpans:           {Rows: spans},
	}}
	query := tracestore.TraceQueryParams{
		ServiceName:  "serviceA",
		Attributes:   pcommon.NewMap(),
		SearchDepth:  2,
		StartTimeMin: start.Add(time.Second),
		StartTimeMax: end.Add(-time.Second),
	}
	telset, _, recordedSpans := recordingTelemetry(t)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)
	traces, err := jiter.FlattenWithErrors(reader.FindTraces(t.Context(), query))
	require.NoError(t, err)
	requireTracesEqual(t, multipleSpans, traces)
	assert.Equal(t, []string{"trace_ids", "trace_bounds", "trace_spans"}, endedSpanNames(recordedSpans))
	require.Equal(t, [][]any{
		{"serviceA", query.StartTimeMin.UnixNano(), query.StartTimeMax.UnixNano(), uint32(2)},
		{[]string{traceIDHex1, traceIDHex2}},
		{
			traceIDHex1, start.UnixNano(), end.Add(-time.Second).UnixNano(),
			traceIDHex2, start.Add(time.Second).UnixNano(), end.UnixNano(),
		},
	}, conn.RecordedArgs)
	require.True(t, candidates.Closed)
	require.True(t, timestamps.Closed)
	require.True(t, spans.Closed)
}

func TestFindTraces_NoCandidates(t *testing.T) {
	for _, method := range []string{"FindTraces", "FindTraceIDs"} {
		t.Run(method, func(t *testing.T) {
			rows := &clickhousetest.Rows[[]any]{}
			conn := &clickhousetest.Driver{QueryResponses: map[string]*clickhousetest.QueryResponse{
				sql.SearchTraceIDsBase: {Rows: rows},
			}}
			reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
			query := tracestore.TraceQueryParams{Attributes: pcommon.NewMap()}
			if method == "FindTraces" {
				traces, err := jiter.FlattenWithErrors(reader.FindTraces(t.Context(), query))
				require.NoError(t, err)
				require.Empty(t, traces)
			} else {
				ids, err := flattenPageChunks(reader.FindTraceIDs(t.Context(), query))
				require.NoError(t, err)
				require.Empty(t, ids)
			}
			require.Len(t, conn.RecordedQueries, 1)
			require.True(t, rows.Closed)
		})
	}
}

// TestFindTraceIDs_MissingTimestamps checks that a candidate without a bounds row keeps zero
// bounds and that a bounds row for an unknown ID is ignored.
func TestFindTraceIDs_MissingTimestamps(t *testing.T) {
	candidates := &clickhousetest.Rows[[]any]{Data: [][]any{{traceIDHex1}, {traceIDHex2}}, ScanFn: scanTraceIDFn()}
	timestamps := &clickhousetest.Rows[[]any]{
		Data:   [][]any{{traceIDHex2, now.Add(-time.Hour), now}, {"00000000000000000000000000000003", now, now}},
		ScanFn: scanTraceIDFn(),
	}
	conn := &clickhousetest.Driver{QueryResponses: map[string]*clickhousetest.QueryResponse{
		sql.SearchTraceIDsBase: {Rows: candidates}, sql.SelectTraceIDTimestamps: {Rows: timestamps},
	}}
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	ids, err := flattenPageChunks(reader.FindTraceIDs(t.Context(), tracestore.TraceQueryParams{Attributes: pcommon.NewMap()}))
	require.NoError(t, err)
	require.Equal(t, []tracestore.FoundTraceID{
		{TraceID: pcommon.TraceID{15: 1}},
		{TraceID: pcommon.TraceID{15: 2}, Start: now.Add(-time.Hour), End: now},
	}, ids)
}

func TestFindTraceIDs_TimestampStageErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rows     *clickhousetest.Rows[[]any]
		queryErr error
		expected string
	}{
		{name: "query", queryErr: assert.AnError, expected: "failed to query trace timestamps"},
		{name: "canceled", queryErr: context.Canceled, expected: "failed to query trace timestamps"},
		{name: "scan", rows: &clickhousetest.Rows[[]any]{Data: testTraceIDsData, ScanErr: assert.AnError}, expected: "failed to scan row"},
		{name: "decode", rows: &clickhousetest.Rows[[]any]{Data: [][]any{{"invalid", now, now}}, ScanFn: scanTraceIDFn()}, expected: "failed to decode trace ID"},
		{name: "iteration", rows: &clickhousetest.Rows[[]any]{RowsErr: assert.AnError}, expected: "failed to read trace timestamp rows"},
		{name: "close", rows: &clickhousetest.Rows[[]any]{CloseErr: assert.AnError}, expected: "failed to close rows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidates := &clickhousetest.Rows[[]any]{Data: testTraceIDsData, ScanFn: scanTraceIDFn()}
			conn := &clickhousetest.Driver{QueryResponses: map[string]*clickhousetest.QueryResponse{
				sql.SearchTraceIDsBase: {Rows: candidates},
			}}
			if tc.rows != nil {
				conn.QueryResponses[sql.SelectTraceIDTimestamps] = &clickhousetest.QueryResponse{Rows: tc.rows}
			} else {
				conn.QueryResponses[sql.SelectTraceIDTimestamps] = &clickhousetest.QueryResponse{Err: tc.queryErr}
			}
			reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
			_, err := flattenPageChunks(reader.FindTraceIDs(t.Context(), tracestore.TraceQueryParams{Attributes: pcommon.NewMap()}))
			require.ErrorContains(t, err, tc.expected)
			if tc.queryErr != nil {
				require.ErrorIs(t, err, tc.queryErr)
			}
			require.Len(t, conn.RecordedQueries, 2)
			require.True(t, candidates.Closed)
			if tc.rows != nil {
				require.True(t, tc.rows.Closed)
			}
		})
	}
}

func TestFindTraces_CloseError(t *testing.T) {
	conn := &clickhousetest.Driver{QueryResponses: map[string]*clickhousetest.QueryResponse{
		nestedSelectSpans: {Rows: &clickhousetest.Rows[*dbmodel.SpanRow]{CloseErr: assert.AnError}},
	}}
	addTraceSearchResponses(conn)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	_, err := jiter.FlattenWithErrors(reader.FindTraces(t.Context(), tracestore.TraceQueryParams{Attributes: pcommon.NewMap()}))
	require.ErrorContains(t, err, "failed to close rows")
	require.ErrorIs(t, err, assert.AnError)
}

func TestReadRows(t *testing.T) {
	scanErr := errors.New("scan failed")
	for _, tc := range []struct {
		name     string
		rows     *clickhousetest.Rows[string]
		scan     func(chdriver.Rows) error
		scanned  int
		expected []error
	}{
		{
			name:    "every row scanned",
			rows:    &clickhousetest.Rows[string]{Data: []string{"a", "b"}},
			scanned: 2,
		},
		{
			name:     "scan error stops the loop and joins the close error",
			rows:     &clickhousetest.Rows[string]{Data: []string{"a", "b"}, CloseErr: assert.AnError},
			scan:     func(chdriver.Rows) error { return scanErr },
			scanned:  1,
			expected: []error{scanErr, assert.AnError},
		},
		{
			name:     "iteration error",
			rows:     &clickhousetest.Rows[string]{RowsErr: assert.AnError},
			expected: []error{assert.AnError},
		},
		{
			name:     "stop reading closes the rows and returns only the stop signal",
			rows:     &clickhousetest.Rows[string]{Data: []string{"a", "b"}, RowsErr: assert.AnError, CloseErr: assert.AnError},
			scan:     func(chdriver.Rows) error { return errStopReading },
			scanned:  1,
			expected: []error{errStopReading},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanned := 0
			err := readRows(tc.rows, "test", func(rows chdriver.Rows) error {
				scanned++
				if tc.scan != nil {
					return tc.scan(rows)
				}
				return nil
			})
			require.Equal(t, tc.scanned, scanned)
			require.True(t, tc.rows.Closed)
			if len(tc.expected) == 0 {
				require.NoError(t, err)
				return
			}
			for _, expected := range tc.expected {
				require.ErrorIs(t, err, expected)
			}
			if errors.Is(err, errStopReading) {
				require.Equal(t, errStopReading, err, "the stop signal carries no other error")
			}
			if tc.rows.RowsErr != nil && tc.scan == nil {
				require.ErrorContains(t, err, "failed to read test rows")
			}
		})
	}
}

// recordingTelemetry returns telemetry settings whose metrics and spans a test can inspect.
func recordingTelemetry(t *testing.T) (telemetry.Settings, *metricstest.Factory, *tracetest.SpanRecorder) {
	metricsFactory := metricstest.NewFactory(0)
	t.Cleanup(metricsFactory.Stop)
	spans := tracetest.NewSpanRecorder()
	telset := telemetry.NoopSettings()
	telset.Metrics = metricsFactory
	telset.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	return telset, metricsFactory, spans
}

// endedSpanNames returns the names of the recorded spans in the order in which they ended.
func endedSpanNames(spans *tracetest.SpanRecorder) []string {
	var names []string
	for _, span := range spans.Ended() {
		names = append(names, span.Name())
	}
	return names
}

// spanAttributes returns the attributes of a span by key.
func spanAttributes(span sdktrace.ReadOnlySpan) map[string]any {
	attributes := make(map[string]any)
	for _, attribute := range span.Attributes() {
		attributes[string(attribute.Key)] = attribute.Value.AsInterface()
	}
	return attributes
}

// TestRunStatement_Span runs a statement on a connection that delivers no progress, as an
// HTTP connection does. The statement has a span, and no rows or bytes read are reported.
func TestRunStatement_Span(t *testing.T) {
	const bindValue = "serviceA"
	// The errors of the failed statements quote the bind value, as a server exception can.
	scanErr := errors.New("scan failed at " + bindValue)
	exception := &clickhouse.Exception{
		Code:    62,
		Message: "Syntax error: failed at position 91 ('" + bindValue + "')",
	}
	for _, tc := range []struct {
		name                      string
		response                  *clickhousetest.QueryResponse
		scan                      func(chdriver.Rows) error
		expectedErr               string
		expectedStatus            codes.Code
		expectedStatusDescription string
		// expectedResponseStatusCode is the code of the ClickHouse exception on the span.
		expectedResponseStatusCode string
	}{
		{
			name:           "rows read to the end",
			response:       &clickhousetest.QueryResponse{Rows: &clickhousetest.Rows[string]{Data: []string{"a"}}},
			scan:           func(chdriver.Rows) error { return nil },
			expectedStatus: codes.Unset,
		},
		{
			name:                      "query fails",
			response:                  &clickhousetest.QueryResponse{Err: assert.AnError},
			expectedErr:               "failed to query operations: " + assert.AnError.Error(),
			expectedStatus:            codes.Error,
			expectedStatusDescription: "failed to query operations",
		},
		{
			name:                       "server rejects the statement",
			response:                   &clickhousetest.QueryResponse{Err: exception},
			expectedErr:                "failed to query operations: " + exception.Error(),
			expectedStatus:             codes.Error,
			expectedStatusDescription:  "failed to query operations",
			expectedResponseStatusCode: "62",
		},
		{
			name:                      "scan fails",
			response:                  &clickhousetest.QueryResponse{Rows: &clickhousetest.Rows[string]{Data: []string{"a"}}},
			scan:                      func(chdriver.Rows) error { return scanErr },
			expectedErr:               scanErr.Error(),
			expectedStatus:            codes.Error,
			expectedStatusDescription: "failed to query operations",
		},
		{
			name:           "consumer wants no more rows",
			response:       &clickhousetest.QueryResponse{Rows: &clickhousetest.Rows[string]{Data: []string{"a", "b"}}},
			scan:           func(chdriver.Rows) error { return errStopReading },
			expectedErr:    errStopReading.Error(),
			expectedStatus: codes.Unset,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{sql.SelectOperationsAllKinds: tc.response},
			}
			telset, metricsFactory, spans := recordingTelemetry(t)
			reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)

			err := reader.runStatement(context.Background(), statementOperations, sql.SelectOperationsAllKinds, []any{bindValue}, nil, tc.scan)

			if tc.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.expectedErr)
			}
			require.Len(t, spans.Ended(), 1)
			span := spans.Ended()[0]
			assert.Equal(t, "operations", span.Name())
			assert.Equal(t, "chtracestore.Reader", span.InstrumentationScope().Name)
			assert.Equal(t, tc.expectedStatus, span.Status().Code)
			assert.Equal(t, tc.expectedStatusDescription, span.Status().Description)
			assert.Equal(t, oteltrace.SpanKindClient, span.SpanKind())
			assert.Empty(t, span.Events(), "the error is not recorded as an event, because its text can quote a bind value")
			attributes := spanAttributes(span)
			expectedAttributes := map[string]any{
				"db.system.name": "clickhouse",
				"db.query.text":  sql.SelectOperationsAllKinds,
			}
			if tc.expectedResponseStatusCode != "" {
				expectedAttributes["db.response.status_code"] = tc.expectedResponseStatusCode
			}
			assert.Equal(t, expectedAttributes, attributes, "the span carries the statement text and no rows read")
			assert.Contains(t, attributes["db.query.text"], "service_name = ?", "the placeholder stays in the statement text")
			for key, value := range attributes {
				assert.NotContains(t, value, bindValue, "the bind value stays off the attribute %s", key)
			}
			assert.NotContains(t, span.Status().Description, bindValue, "the bind value stays off the status")
			_, histograms := metricsFactory.Snapshot()
			assert.Empty(t, histograms, "no rows or bytes read are recorded without a progress packet")
		})
	}
}

// TestRunStatement_TruncatedQueryText runs statements whose text exceeds the limit of the span
// attribute. The connection receives the whole text, and the span carries its beginning.
func TestRunStatement_TruncatedQueryText(t *testing.T) {
	for _, tc := range []struct {
		name string
		// query is longer than the limit.
		query string
		// expectedText is what the span carries.
		expectedText string
	}{
		{
			name:         "cut at the limit",
			query:        sql.SelectServices + strings.Repeat("-", maxQueryTextBytes),
			expectedText: sql.SelectServices + strings.Repeat("-", maxQueryTextBytes-len(sql.SelectServices)),
		},
		{
			name:         "cut before a character that crosses the limit",
			query:        sql.SelectServices + strings.Repeat("-", maxQueryTextBytes-len(sql.SelectServices)-1) + "é",
			expectedText: sql.SelectServices + strings.Repeat("-", maxQueryTextBytes-len(sql.SelectServices)-1),
		},
		{
			// The text is not valid UTF-8: no byte up to the limit starts a character.
			name:         "cut to nothing when no character starts before the limit",
			query:        strings.Repeat("\x80", maxQueryTextBytes+1) + sql.SelectServices,
			expectedText: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					sql.SelectServices: {Rows: &clickhousetest.Rows[string]{}},
				},
			}
			telset, _, spans := recordingTelemetry(t)
			reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)

			err := reader.runStatement(context.Background(), statementServices, tc.query, nil, nil, func(chdriver.Rows) error { return nil })

			require.NoError(t, err)
			require.Equal(t, []string{tc.query}, conn.RecordedQueries)
			require.Len(t, spans.Ended(), 1)
			queryText, isString := spanAttributes(spans.Ended()[0])["db.query.text"].(string)
			require.True(t, isString)
			assert.Equal(t, tc.expectedText, queryText)
			// An empty text holds no memory, and the pointer of an empty string is unspecified.
			if tc.expectedText != "" {
				assert.NotSame(t, unsafe.StringData(tc.query), unsafe.StringData(queryText),
					"the truncated text is a copy, so that a span does not keep the whole statement text alive")
			}
		})
	}
}

// TestRunStatement_NonRecordingSpan runs a statement on a reader whose
// tracer provider records no spans. A statement text that is one byte over the limit of the
// span attribute costs the same number of allocations as a text at the limit, which is never
// copied.
func TestRunStatement_NonRecordingSpan(t *testing.T) {
	textAtLimit := sql.SelectServices + strings.Repeat("-", maxQueryTextBytes-len(sql.SelectServices))
	allocationsPerStatement := func(query string) int {
		conn := &clickhousetest.Driver{
			QueryResponses: map[string]*clickhousetest.QueryResponse{
				sql.SelectServices: {Rows: &clickhousetest.Rows[string]{}},
			},
		}
		reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
		return int(testing.AllocsPerRun(100, func() {
			err := reader.runStatement(context.Background(), statementServices, query, nil, nil, func(chdriver.Rows) error { return nil })
			require.NoError(t, err)
		}))
	}

	assert.Equal(t, allocationsPerStatement(textAtLimit), allocationsPerStatement(textAtLimit+"-"))
}

// serveNativeQuery starts a server that speaks enough of the ClickHouse native protocol to
// answer one query on one connection: it sends one row with the service name, then the given
// progress packets. It returns the address of the server.
func serveNativeQuery(t *testing.T, service string, progressPackets []clickhouse.Progress) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	const revision = chproto.DBMS_MIN_REVISION_WITH_SERVER_TIMEZONE
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		request := make([]byte, 4096)
		// The requests are not decoded: the first is the client hello and the second the query.
		if _, err := conn.Read(request); err != nil {
			return
		}
		var hello chbuffer.Buffer
		hello.PutByte(chproto.ServerHello)
		hello.PutString("fake")
		hello.PutUVarInt(1)
		hello.PutUVarInt(0)
		hello.PutUVarInt(revision)
		hello.PutString("UTC")
		if _, err := conn.Write(hello.Buf); err != nil {
			return
		}
		if _, err := conn.Read(request); err != nil {
			return
		}
		var response chbuffer.Buffer
		response.PutByte(chproto.ServerData)
		response.PutString("")
		block := chproto.NewBlock()
		_ = block.AddColumn("name", "String")
		_ = block.Append(service)
		_ = block.Encode(&response, revision)
		for _, packet := range progressPackets {
			response.PutByte(chproto.ServerProgress)
			response.PutUVarInt(packet.Rows)
			response.PutUVarInt(packet.Bytes)
			response.PutUVarInt(packet.TotalRows)
		}
		response.PutByte(chproto.ServerEndOfStream)
		if _, err := conn.Write(response.Buf); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, conn)
	}()
	return listener.Addr().String()
}

// TestRunStatement_ReadRowsAndBytes runs a statement through the driver over the native
// protocol. The progress packets of the server are summed into the histograms of the
// statement and the attributes of its span.
func TestRunStatement_ReadRowsAndBytes(t *testing.T) {
	address := serveNativeQuery(t, "serviceA", []clickhouse.Progress{
		{Rows: 1000, Bytes: 40000},
		{Rows: 234, Bytes: 5678},
	})
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr:     []string{address},
		Protocol: clickhouse.Native,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	telset, metricsFactory, spans := recordingTelemetry(t)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)

	services, err := reader.GetServices(context.Background())

	require.NoError(t, err)
	require.Equal(t, []string{"serviceA"}, services)
	_, histograms := metricsFactory.Snapshot()
	assert.Equal(t, map[string]int64{
		"read_rows|statement=services.P50":   1234,
		"read_rows|statement=services.P75":   1234,
		"read_rows|statement=services.P90":   1234,
		"read_rows|statement=services.P95":   1234,
		"read_rows|statement=services.P99":   1234,
		"read_rows|statement=services.P999":  1234,
		"read_bytes|statement=services.P50":  45678,
		"read_bytes|statement=services.P75":  45678,
		"read_bytes|statement=services.P90":  45678,
		"read_bytes|statement=services.P95":  45678,
		"read_bytes|statement=services.P99":  45678,
		"read_bytes|statement=services.P999": 45678,
	}, histograms)
	require.Len(t, spans.Ended(), 1)
	span := spans.Ended()[0]
	assert.Equal(t, "services", span.Name())
	assert.Equal(t, map[string]any{
		"db.system.name":        "clickhouse",
		"db.query.text":         sql.SelectServices,
		"clickhouse.read_rows":  int64(1234),
		"clickhouse.read_bytes": int64(45678),
	}, spanAttributes(span))
}

func endedSpan(t *testing.T, spans *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	var matchingSpans []sdktrace.ReadOnlySpan
	for _, span := range spans.Ended() {
		if span.Name() == name {
			matchingSpans = append(matchingSpans, span)
		}
	}
	require.Len(t, matchingSpans, 1, "spans named %s", name)
	return matchingSpans[0]
}

func TestReportAttributeComparisons(t *testing.T) {
	filter := p.And(
		p.Span().Attr("prompt").Fulltext("tell", "me"),
		p.Attr("answer").Fulltext("yes"),
	)
	expectedEntries := []string{
		"level=span operator=fulltext storage=hoisted_column text_index=true key=prompt",
		"level=span operator=fulltext storage=attribute_group text_index=false key=answer",
		"level=resource operator=fulltext storage=attribute_group text_index=false key=answer",
	}
	const (
		onTextIndexCounter = "attribute_comparisons|level=span|operator=fulltext|storage=hoisted_column|text_index=true"
		spanGroupCounter   = "attribute_comparisons|level=span|operator=fulltext|storage=attribute_group|text_index=false"
		resourceCounter    = "attribute_comparisons|level=resource|operator=fulltext|storage=attribute_group|text_index=false"
	)
	for _, tc := range []struct {
		name         string
		logLevel     zapcore.Level
		expectedLogs int
	}{
		{
			name:         "debug level",
			logLevel:     zapcore.DebugLevel,
			expectedLogs: 2,
		},
		{
			name:         "info level",
			logLevel:     zapcore.InfoLevel,
			expectedLogs: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, _ := spanSearchConn(spanSearchRow("a", "0000000000000001", now))
			addTraceSearchResponses(conn)
			telset, metricsFactory, spans := recordingTelemetry(t)
			logCore, logs := observer.New(tc.logLevel)
			telset.Logger = zap.New(logCore)
			config := testReaderConfig
			config.HoistedColumns = testHoistedColumns
			reader := NewReader(conn, NestedLayout{}, config, telset)

			for _, err := range reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{Filter: filter}) {
				require.NoError(t, err)
			}
			spanQuery := spanSearchQuery(1, "")
			spanQuery.Filter = filter
			require.NoError(t, findSpansError(reader, spanQuery))

			counters, _ := metricsFactory.Snapshot()
			assert.Equal(t, map[string]int64{
				onTextIndexCounter: 2,
				spanGroupCounter:   2,
				resourceCounter:    2,
			}, counters, "each of the two searches counts its three comparisons, without the key")
			for _, statement := range []string{"trace_ids", "spans"} {
				attributes := spanAttributes(endedSpan(t, spans, statement))
				assert.Equal(t, expectedEntries, attributes["clickhouse.attribute_comparisons"], statement)
			}
			assert.NotContains(t, spanAttributes(endedSpan(t, spans, "trace_bounds")), "clickhouse.attribute_comparisons",
				"a statement without a filter has no comparisons")
			require.Equal(t, tc.expectedLogs, logs.Len())
			for _, entry := range logs.All() {
				assert.Equal(t, zapcore.DebugLevel, entry.Level)
				assert.Equal(t, "attribute comparisons of a search", entry.Message)
				assert.Equal(t, map[string]any{
					"comparisons": []any{expectedEntries[0], expectedEntries[1], expectedEntries[2]},
				}, entry.ContextMap())
			}
		})
	}
}

func TestReportAttributeComparisons_ListsFirstComparisons(t *testing.T) {
	const comparisonCount = maxListedComparisons + 1
	var comparisons []attributeComparison
	for i := range comparisonCount {
		key := fmt.Sprintf("attribute-%d", i)
		comparisons = append(comparisons,
			newAttributeComparison(expression.LevelSpan, key, expression.OpIn, attributeStorageAttributeGroup, false))
	}
	const (
		firstEntry      = "level=span operator=in storage=attribute_group text_index=false key=attribute-0"
		lastListedEntry = "level=span operator=in storage=attribute_group text_index=false key=attribute-99"
	)
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			sql.SelectServices: {Rows: &clickhousetest.Rows[string]{}},
		},
	}
	telset, metricsFactory, spans := recordingTelemetry(t)
	logCore, logs := observer.New(zapcore.DebugLevel)
	telset.Logger = zap.New(logCore)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)

	err := reader.runStatement(context.Background(), statementServices, sql.SelectServices, nil, comparisons,
		func(chdriver.Rows) error { return nil })

	require.NoError(t, err)
	counters, _ := metricsFactory.Snapshot()
	assert.Equal(t, map[string]int64{
		"attribute_comparisons|level=span|operator=in|storage=attribute_group|text_index=false": comparisonCount,
	}, counters, "the counter counts the comparisons that are not listed as well")
	listedOnSpan := spanAttributes(endedSpan(t, spans, "services"))["clickhouse.attribute_comparisons"]
	require.Len(t, listedOnSpan, maxListedComparisons)
	entries := listedOnSpan.([]string)
	assert.Equal(t, firstEntry, entries[0])
	assert.Equal(t, lastListedEntry, entries[maxListedComparisons-1])
	require.Equal(t, 1, logs.Len())
	listedInLog := logs.All()[0].ContextMap()["comparisons"]
	require.Len(t, listedInLog, maxListedComparisons)
	assert.Equal(t, firstEntry, listedInLog.([]any)[0])
	assert.Equal(t, lastListedEntry, listedInLog.([]any)[maxListedComparisons-1])
}

func TestCountAttributeComparisons_Concurrent(t *testing.T) {
	metricsFactory := metricstest.NewFactory(0)
	t.Cleanup(metricsFactory.Stop)
	readerMetrics := newReaderMetrics(metricsFactory)
	comparisons := []attributeComparison{
		newAttributeComparison(expression.LevelSpan, "prompt", expression.OpEq, attributeStorageAttributeGroup, false),
	}
	const searches = 50
	var group sync.WaitGroup
	for range searches {
		group.Go(func() {
			readerMetrics.countAttributeComparisons(comparisons)
		})
	}
	group.Wait()

	counters, _ := metricsFactory.Snapshot()
	assert.Equal(t, map[string]int64{
		"attribute_comparisons|level=span|operator=eq|storage=attribute_group|text_index=false": searches,
	}, counters)
}

// blockingCounterFactory is a metrics factory whose counter with the level blockedLevel
// blocks in Inc until release is closed. Every other counter does nothing.
type blockingCounterFactory struct {
	metrics.Factory
	blockedLevel string
	// entered is closed when the blocked counter enters Inc.
	entered chan struct{}
	release chan struct{}
}

func (f *blockingCounterFactory) Counter(options metrics.Options) metrics.Counter {
	if options.Tags["level"] != f.blockedLevel {
		return metrics.NullCounter
	}
	return blockingCounter{entered: f.entered, release: f.release}
}

type blockingCounter struct {
	entered chan struct{}
	release chan struct{}
}

func (c blockingCounter) Inc(int64) {
	close(c.entered)
	<-c.release
}

func TestCountAttributeComparisons_IncrementDoesNotHoldLock(t *testing.T) {
	metricsFactory := &blockingCounterFactory{
		Factory:      metrics.NullFactory,
		blockedLevel: string(expression.LevelResource),
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	readerMetrics := newReaderMetrics(metricsFactory)
	blockedSearch := make(chan struct{})
	go func() {
		defer close(blockedSearch)
		readerMetrics.countAttributeComparisons([]attributeComparison{
			newAttributeComparison(expression.LevelResource, "prompt", expression.OpEq, attributeStorageAttributeGroup, false),
		})
	}()
	<-metricsFactory.entered

	otherSearch := make(chan struct{})
	go func() {
		defer close(otherSearch)
		readerMetrics.countAttributeComparisons([]attributeComparison{
			newAttributeComparison(expression.LevelSpan, "prompt", expression.OpEq, attributeStorageAttributeGroup, false),
		})
	}()
	select {
	case <-otherSearch:
	case <-time.After(5 * time.Second):
		t.Error("a search on another label set waited for an increment that was still running")
	}

	close(metricsFactory.release)
	<-blockedSearch
	<-otherSearch
}
