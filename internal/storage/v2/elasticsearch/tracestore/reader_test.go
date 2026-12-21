// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/mocks"
)

// TestTraceReader_SearchCapabilities pins the declaration the query service reads before it
// dispatches: the search query adds its process.serviceName clause only when the query
// carries a service name, so Elasticsearch/OpenSearch answers a query that omits it (RFC
// 0013), and it declares the part of the structured filter model it lowers (RFC 0005 §7).
func TestTraceReader_SearchCapabilities(t *testing.T) {
	caps, err := (&TraceReader{}).SearchCapabilities(context.Background())
	require.NoError(t, err)
	filter := core.FilterCapabilities()
	assert.Equal(t, tracestore.SearchCapabilities{
		WithoutServiceName:  true,
		SameSpanConjunction: true,
		Filter:              &filter,
		SpanSearch:          true,
		SpanSorting:         true,
		Paginated:           true,
	}, caps)
}

func TestTraceReader_GetServices(t *testing.T) {
	coreReader := &mocks.Reader{}
	reader := TraceReader{spanReader: coreReader}
	services := []string{"service1", "service2"}
	coreReader.On("GetServices", mock.Anything).Return(services, nil)
	actual, err := reader.GetServices(context.Background())
	require.NoError(t, err)
	require.Equal(t, services, actual)
}

func TestTraceReader_GetOperations(t *testing.T) {
	coreReader := &mocks.Reader{}
	reader := TraceReader{spanReader: coreReader}
	operations := []dbmodel.Operation{
		{
			Name:     "op-1",
			SpanKind: "kind--1",
		},
		{
			Name:     "op-2",
			SpanKind: "kind--2",
		},
	}
	coreReader.On("GetOperations", mock.Anything, mock.Anything).Return(operations, nil)
	expected := []tracestore.Operation{
		{
			Name:     "op-1",
			SpanKind: "kind--1",
		},
		{
			Name:     "op-2",
			SpanKind: "kind--2",
		},
	}
	actual, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{})
	require.NoError(t, err)
	require.Equal(t, expected, actual)
}

func TestTraceReader_GetOperations_Error(t *testing.T) {
	coreReader := &mocks.Reader{}
	reader := TraceReader{spanReader: coreReader}
	coreReader.On("GetOperations", mock.Anything, mock.Anything).Return(nil, errors.New("error"))
	operations, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{})
	require.EqualError(t, err, "error")
	require.Nil(t, operations)
}

func TestTraceReader_GetTraces(t *testing.T) {
	coreReader := &mocks.Reader{}
	reader := TraceReader{spanReader: coreReader}
	tracesStr, spanStr := loadFixtures(t, 1)
	var span dbmodel.Span
	require.NoError(t, json.Unmarshal(spanStr, &span))
	batch := []dbmodel.Span{span}
	span.TraceID = "00000000000000020000000000000000"
	batch2 := []dbmodel.Span{span}
	coreReader.On("GetTraces", mock.Anything, mock.Anything).Return(spanBatches(nil, batch, batch2))
	traces := reader.GetTraces(context.Background(), tracestore.GetTraceParams{})
	for td, err := range traces {
		require.NoError(t, err)
		assert.Len(t, td, 1)
		testTraces(t, tracesStr, td[0])
		break
	}
}

// The reader passes the start and the end of each parameter to the core reader with its trace
// ID, also when two parameters name the same trace.
func TestTraceReader_GetTraces_PassesTimeRanges(t *testing.T) {
	start := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	coreReader := &mocks.Reader{}
	coreReader.On("GetTraces", mock.Anything, []core.TraceLookup{
		{
			TraceID: "00000000000000010000000000000000",
			TimeRange: core.TimeRange{
				Start: start,
				End:   start.Add(time.Hour),
			},
		},
		{
			TraceID: "00000000000000020000000000000000",
		},
		{
			TraceID: "00000000000000010000000000000000",
			TimeRange: core.TimeRange{
				Start: start.Add(48 * time.Hour),
			},
		},
	}).Return(spanBatches(nil))
	reader := TraceReader{spanReader: coreReader}

	for _, err := range reader.GetTraces(context.Background(),
		tracestore.GetTraceParams{
			TraceID: pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 1},
			Start:   start,
			End:     start.Add(time.Hour),
		},
		tracestore.GetTraceParams{
			TraceID: pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 2},
		},
		tracestore.GetTraceParams{
			TraceID: pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 1},
			Start:   start.Add(48 * time.Hour),
		},
	) {
		require.NoError(t, err)
	}
	coreReader.AssertExpectations(t)
}

// TestTraceReader_YieldsEachBatchAsChunk checks that the reader passes on every batch of the
// core reader as one chunk, and asks for a batch only after the consumer took the one before
// it.
func TestTraceReader_YieldsEachBatchAsChunk(t *testing.T) {
	const traceID = "00000000000000010000000000000000"
	batches := [][]dbmodel.Span{
		{{TraceID: traceID, SpanID: "0000000000000001"}, {TraceID: traceID, SpanID: "0000000000000002"}},
		{{TraceID: traceID, SpanID: "0000000000000003"}},
	}
	tests := []struct {
		coreMethod   string
		actualTraces func(r TraceReader) iter.Seq2[[]ptrace.Traces, error]
	}{
		{
			coreMethod: "GetTraces",
			actualTraces: func(r TraceReader) iter.Seq2[[]ptrace.Traces, error] {
				return r.GetTraces(context.Background(), tracestore.GetTraceParams{})
			},
		},
		{
			coreMethod: "FindTraces",
			actualTraces: func(r TraceReader) iter.Seq2[[]ptrace.Traces, error] {
				return r.FindTraces(context.Background(), tracestore.TraceQueryParams{
					Attributes: pcommon.NewMap(),
				})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.coreMethod, func(t *testing.T) {
			batchesYielded := 0
			coreReader := &mocks.Reader{}
			coreReader.On(test.coreMethod, mock.Anything, mock.Anything).Return(iter.Seq2[[]dbmodel.Span, error](
				func(yield func([]dbmodel.Span, error) bool) {
					for _, batch := range batches {
						batchesYielded++
						if !yield(batch, nil) {
							return
						}
					}
				},
			))
			reader := TraceReader{spanReader: coreReader}

			var spanCounts []int
			for chunk, err := range test.actualTraces(reader) {
				require.NoError(t, err)
				require.Len(t, chunk, 1)
				spanCounts = append(spanCounts, chunk[0].SpanCount())
			}
			assert.Equal(t, []int{2, 1}, spanCounts)

			batchesYielded = 0
			for _, err := range test.actualTraces(reader) {
				require.NoError(t, err)
				break
			}
			assert.Equal(t, 1, batchesYielded, "the second batch must not be requested after the consumer stopped")
		})
	}
}

func spanBatches(err error, batches ...[]dbmodel.Span) iter.Seq2[[]dbmodel.Span, error] {
	return func(yield func([]dbmodel.Span, error) bool) {
		for _, batch := range batches {
			if !yield(batch, nil) {
				return
			}
		}
		if err != nil {
			yield(nil, err)
		}
	}
}

// testTraceReaderGetTracesAndFindTracesErrors runs the error cases that GetTraces and FindTraces
// share. mockResult makes the core reader answer the tested method with the given spans or error,
// in the form that the method returns.
func testTraceReaderGetTracesAndFindTracesErrors(
	t *testing.T,
	mockResult func(m *mocks.Reader, spans []dbmodel.Span, err error),
	actualTraces func(r TraceReader) iter.Seq2[[]ptrace.Traces, error],
) {
	tests := []struct {
		name        string
		expectedErr string
		spans       []dbmodel.Span
		err         error
	}{
		{
			name:        "some error from core reader",
			expectedErr: "some error",
			err:         errors.New("some error"),
		},
		{
			name: "conversion error",
			spans: []dbmodel.Span{
				{
					TraceID: "wrong-trace-id",
				},
			},
			expectedErr: "encoding/hex: invalid byte: U+0077 'w'",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			coreReader := &mocks.Reader{}
			reader := TraceReader{spanReader: coreReader}
			mockResult(coreReader, tt.spans, tt.err)
			traces := actualTraces(reader)
			for trace, err := range traces {
				require.Nil(t, trace)
				require.ErrorContains(t, err, tt.expectedErr)
			}
		})
	}
}

func TestTraceReader_GetTraces_Errors(t *testing.T) {
	mockResult := func(m *mocks.Reader, spans []dbmodel.Span, err error) {
		if err != nil {
			m.On("GetTraces", mock.Anything, mock.Anything).Return(spanBatches(err))
			return
		}
		m.On("GetTraces", mock.Anything, mock.Anything).Return(spanBatches(nil, spans))
	}
	testTraceReaderGetTracesAndFindTracesErrors(t, mockResult, func(r TraceReader) iter.Seq2[[]ptrace.Traces, error] {
		return r.GetTraces(context.Background(), tracestore.GetTraceParams{})
	})
}

func TestTraceReader_FindTraces(t *testing.T) {
	coreReader := &mocks.Reader{}
	reader := TraceReader{spanReader: coreReader}
	tracesStr, spanStr := loadFixtures(t, 1)
	var span dbmodel.Span
	require.NoError(t, json.Unmarshal(spanStr, &span))
	batch := []dbmodel.Span{span}
	span.TraceID = "00000000000000020000000000000000"
	batch2 := []dbmodel.Span{span}
	coreReader.On("FindTraces", mock.Anything, mock.Anything).Return(spanBatches(nil, batch, batch2))
	traces := reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	})
	for td, err := range traces {
		require.NoError(t, err)
		assert.Len(t, td, 1)
		testTraces(t, tracesStr, td[0])
		break
	}
}

func TestTraceReader_FindTraces_Errors(t *testing.T) {
	mockResult := func(m *mocks.Reader, spans []dbmodel.Span, err error) {
		if err != nil {
			m.On("FindTraces", mock.Anything, mock.Anything).Return(spanBatches(err))
			return
		}
		m.On("FindTraces", mock.Anything, mock.Anything).Return(spanBatches(nil, spans))
	}
	testTraceReaderGetTracesAndFindTracesErrors(t, mockResult, func(r TraceReader) iter.Seq2[[]ptrace.Traces, error] {
		return r.FindTraces(context.Background(), tracestore.TraceQueryParams{
			Attributes: pcommon.NewMap(),
		})
	})
}

func TestTraceReader_FindTraceIDs(t *testing.T) {
	coreReader := &mocks.Reader{}
	reader := TraceReader{spanReader: coreReader}
	dbTraceIDs := []dbmodel.TraceID{
		"00000000000000010000000000000000",
		"00000000000000020000000000000000",
		"00000000000000030000000000000000",
	}
	expected := make([]tracestore.FoundTraceID, 0, len(dbTraceIDs))
	for _, dbTraceID := range dbTraceIDs {
		expected = append(expected, fromDBTraceId(t, dbTraceID))
	}
	coreReader.On("FindTraceIDs", mock.Anything, mock.Anything).Return(dbTraceIDs, nil)
	for chunk, err := range reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes: pcommon.NewMap(),
	}) {
		require.NoError(t, err)
		require.Empty(t, chunk.NextPageToken)
		require.Equal(t, expected, chunk.Results)
	}
}

// A found trace ID carries the search window of the query as its time range, so that a
// lookup of the found ID covers the time in which the search matched the trace.
func TestTraceReader_FindTraceIDs_ReturnsSearchWindow(t *testing.T) {
	windowStart := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	windowEnd := windowStart.Add(time.Hour)
	coreReader := &mocks.Reader{}
	coreReader.On("FindTraceIDs", mock.Anything, mock.Anything).Return([]dbmodel.TraceID{
		"00000000000000010000000000000000",
		"00000000000000020000000000000000",
	}, nil)
	reader := TraceReader{spanReader: coreReader}

	var foundTraceIDs []tracestore.FoundTraceID
	for chunk, err := range reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes:   pcommon.NewMap(),
		StartTimeMin: windowStart,
		StartTimeMax: windowEnd,
	}) {
		require.NoError(t, err)
		foundTraceIDs = append(foundTraceIDs, chunk.Results...)
	}
	require.Equal(t, []tracestore.FoundTraceID{
		{
			TraceID: pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 1},
			Start:   windowStart,
			End:     windowEnd,
		},
		{
			TraceID: pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 2},
			Start:   windowStart,
			End:     windowEnd,
		},
	}, foundTraceIDs)
}

func TestTraceReader_FindTraceIDs_Error(t *testing.T) {
	tests := []struct {
		name                   string
		errFromCoreReader      error
		traceIdsFromCoreReader []dbmodel.TraceID
		expectedErr            string
	}{
		{
			name:              "some error from core reader",
			errFromCoreReader: errors.New("some error from core reader"),
			expectedErr:       "some error from core reader",
		},
		{
			name:                   "wrong trace id sent from core reader",
			traceIdsFromCoreReader: []dbmodel.TraceID{"wrong-id"},
			expectedErr:            "encoding/hex: invalid byte: U+0077 'w'",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			coreReader := &mocks.Reader{}
			attrs := pcommon.NewMap()
			attrs.PutStr("key1", "val1")
			ts := time.Now()
			traceQueryParams := tracestore.TraceQueryParams{
				Attributes:    attrs,
				StartTimeMin:  ts,
				ServiceName:   "testing-service-name",
				OperationName: "testing-operation-name",
				StartTimeMax:  ts.Add(1 * time.Hour),
				DurationMin:   1 * time.Hour,
				DurationMax:   1 * time.Hour,
				SearchDepth:   10,
			}
			dbTraceQueryParams := dbmodel.TraceQueryParameters{
				Tags:          map[string]string{"key1": "val1"},
				StartTimeMin:  ts,
				ServiceName:   "testing-service-name",
				OperationName: "testing-operation-name",
				StartTimeMax:  ts.Add(1 * time.Hour),
				DurationMin:   1 * time.Hour,
				DurationMax:   1 * time.Hour,
				SearchDepth:   10,
			}
			coreReader.On("FindTraceIDs", mock.Anything, dbTraceQueryParams).Return(test.traceIdsFromCoreReader, test.errFromCoreReader)
			reader := TraceReader{spanReader: coreReader}
			for chunk, err := range reader.FindTraceIDs(context.Background(), traceQueryParams) {
				require.ErrorContains(t, err, test.expectedErr)
				require.Empty(t, chunk.Results)
				require.Empty(t, chunk.NextPageToken)
			}
		})
	}
}

// TestTraceReader_FindTraceIDs_Filter checks that a structured filter reaches the core
// reader as the expression tree it is. The query service keeps it mutually exclusive with
// the legacy predicate fields, so those travel empty alongside it.
func TestTraceReader_FindTraceIDs_Filter(t *testing.T) {
	filter := (builder.Predicate{}).Span().Duration.Gt("2s")
	ts := time.Now()
	coreReader := &mocks.Reader{}
	coreReader.On("FindTraceIDs", mock.Anything, dbmodel.TraceQueryParameters{
		Tags:         map[string]string{},
		StartTimeMin: ts,
		StartTimeMax: ts.Add(time.Hour),
		Filter:       filter,
	}).Return([]dbmodel.TraceID{}, nil)
	reader := TraceReader{spanReader: coreReader}
	for _, err := range reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
		Attributes:   pcommon.NewMap(),
		StartTimeMin: ts,
		StartTimeMax: ts.Add(time.Hour),
		Filter:       filter,
	}) {
		require.NoError(t, err)
	}
	coreReader.AssertExpectations(t)
}

func Test_NewTraceReader(t *testing.T) {
	reader := NewTraceReader(core.SpanReaderParams{
		Logger: zap.NewNop(),
	})
	assert.IsType(t, &core.SpanReader{}, reader.spanReader)
}

func fromDBTraceId(t *testing.T, traceID dbmodel.TraceID) tracestore.FoundTraceID {
	traceId, err := traceID.ToOTEL()
	require.NoError(t, err)
	return tracestore.FoundTraceID{
		TraceID: traceId,
	}
}
