// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// queryServiceWithChunks is a query service whose GetTraces returns these batches of chunks.
type queryServiceWithChunks [][]tracestore.TraceChunk

func (q queryServiceWithChunks) GetTraces(context.Context, querysvc.GetTraceParams) iter.Seq2[[]tracestore.TraceChunk, error] {
	return func(yield func([]tracestore.TraceChunk, error) bool) {
		for _, chunks := range q {
			if !yield(chunks, nil) {
				return
			}
		}
	}
}

// makeSplitTrace returns one trace in two parts. The first part has the root and its child, and
// the second part has two failed spans whose parents are in the first part. Of the two failed spans,
// the one with the higher ID is deeper, so a tool that misses the parents returns them in the wrong
// order.
func makeSplitTrace() (first, second ptrace.Traces) {
	traceStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	addSpan := func(spans ptrace.SpanSlice, id, parentID byte, startMs, endMs int, code ptrace.StatusCode) {
		span := spans.AppendEmpty()
		span.SetTraceID(pcommon.TraceID{15: 1})
		span.SetSpanID(pcommon.SpanID{7: id})
		span.SetParentSpanID(pcommon.SpanID{7: parentID})
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(traceStart.Add(time.Duration(startMs) * time.Millisecond)))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(traceStart.Add(time.Duration(endMs) * time.Millisecond)))
		span.Status().SetCode(code)
	}
	first, second = ptrace.NewTraces(), ptrace.NewTraces()
	firstSpans := first.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	addSpan(firstSpans, 1, 0, 0, 100, ptrace.StatusCodeOk)
	addSpan(firstSpans, 2, 1, 10, 60, ptrace.StatusCodeOk)
	secondSpans := second.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	addSpan(secondSpans, 3, 1, 70, 90, ptrace.StatusCodeError)
	addSpan(secondSpans, 4, 2, 20, 50, ptrace.StatusCodeError)
	return first, second
}

// TestTools_SplitTrace covers a truncated trace that the query service returns as several chunks, of
// which only the last one is marked as truncated. The result of each tool must be the same as for the
// trace in one chunk.
func TestTools_SplitTrace(t *testing.T) {
	const (
		traceID  = "00000000000000000000000000000001"
		maxSpans = 10
	)
	tools := []struct {
		name string
		call func(queryService queryServiceGetTracesInterface) (output any, isTruncated bool, err error)
	}{
		{
			name: "get_critical_path",
			call: func(queryService queryServiceGetTracesInterface) (any, bool, error) {
				h := &getCriticalPathHandler{queryService: queryService}
				_, output, err := h.handle(t.Context(), nil, types.GetCriticalPathInput{TraceID: traceID})
				return output, output.TraceTruncated, err
			},
		},
		{
			name: "get_trace_errors",
			call: func(queryService queryServiceGetTracesInterface) (any, bool, error) {
				h := &getTraceErrorsHandler{queryService: queryService, maxSpanDetailsPerRequest: maxSpans}
				_, output, err := h.handle(t.Context(), nil, types.GetTraceErrorsInput{TraceID: traceID})
				return output, output.TraceTruncated, err
			},
		},
		{
			name: "get_span_details",
			call: func(queryService queryServiceGetTracesInterface) (any, bool, error) {
				h := &getSpanDetailsHandler{queryService: queryService, maxSpanDetailsPerRequest: maxSpans}
				_, output, err := h.handle(t.Context(), nil, types.GetSpanDetailsInput{
					TraceID: traceID,
					SpanIDs: []string{"0000000000000001", "0000000000000004"},
				})
				return output, output.TraceTruncated, err
			},
		},
		{
			name: "get_trace_topology",
			call: func(queryService queryServiceGetTracesInterface) (any, bool, error) {
				h := &getTraceTopologyHandler{queryService: queryService, maxSpanDetailsPerRequest: maxSpans}
				_, output, err := h.handle(t.Context(), nil, types.GetTraceTopologyInput{TraceID: traceID})
				return output, output.TraceTruncated, err
			},
		},
	}
	splits := []struct {
		name             string
		groupIntoBatches func(first, second tracestore.TraceChunk) queryServiceWithChunks
	}{
		{
			name: "in one batch",
			groupIntoBatches: func(first, second tracestore.TraceChunk) queryServiceWithChunks {
				return queryServiceWithChunks{{first, second}}
			},
		},
		{
			name: "in two batches",
			groupIntoBatches: func(first, second tracestore.TraceChunk) queryServiceWithChunks {
				return queryServiceWithChunks{{first}, {second}}
			},
		},
	}
	newChunk := func(spans ptrace.Traces, isTruncated bool) tracestore.TraceChunk {
		return tracestore.TraceChunk{TraceID: jptrace.GetTraceID(spans), Spans: spans, Truncated: isTruncated}
	}
	for _, tool := range tools {
		first, second := makeSplitTrace()
		wholeTrace := ptrace.NewTraces()
		jptrace.MergeTraces(wholeTrace, first)
		jptrace.MergeTraces(wholeTrace, second)
		want, _, err := tool.call(queryServiceWithChunks{{newChunk(wholeTrace, true)}})
		require.NoError(t, err)
		for _, tt := range splits {
			t.Run(tool.name+" "+tt.name, func(t *testing.T) {
				first, second := makeSplitTrace() // loadTrace merges the second part into the first one
				got, isTruncated, err := tool.call(tt.groupIntoBatches(newChunk(first, false), newChunk(second, true)))
				require.NoError(t, err)
				assert.Equal(t, want, got)
				assert.True(t, isTruncated)
			})
		}
	}
}

// testMaxSpansPerTrace is the limit that truncationTestCases are written for.
const testMaxSpansPerTrace = 3

var truncationTestCases = []struct {
	name            string
	storedSpans     int
	loadedSpans     int
	expectTruncated bool
}{
	{
		name:            "below the limit",
		storedSpans:     2,
		loadedSpans:     2,
		expectTruncated: false,
	},
	{
		name:            "at the limit",
		storedSpans:     3,
		loadedSpans:     3,
		expectTruncated: false,
	},
	{
		name:            "above the limit",
		storedSpans:     4,
		loadedSpans:     3,
		expectTruncated: true,
	},
}

// batchReader is a storage that returns its batches one at a time, and then err if it is set.
type batchReader struct {
	tracestore.Reader
	batches []ptrace.Traces
	err     error
}

func (r *batchReader) GetTraces(context.Context, ...tracestore.GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		for _, batch := range r.batches {
			if !yield([]ptrace.Traces{batch}, nil) {
				return
			}
		}
		if r.err != nil {
			yield(nil, r.err)
		}
	}
}

// newQueryServiceWithBatches creates a query service whose storage returns one trace in batches.
func newQueryServiceWithBatches(batches ...ptrace.Traces) *querysvc.QueryService {
	return querysvc.NewQueryService(
		&batchReader{batches: batches},
		nil,
		querysvc.QueryServiceOptions{MaxSpansPerTrace: testMaxSpansPerTrace},
	)
}

// makeSpanBatches creates a trace of failed spans, one span per batch. The first span is the
// root, and the other spans are its children and run one after another.
func makeSpanBatches(spanCount int) []ptrace.Traces {
	traceStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	batches := make([]ptrace.Traces, 0, spanCount)
	for i := range spanCount {
		batch := ptrace.NewTraces()
		span := batch.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(testTraceIDBytes)
		span.SetSpanID(testSpanID(i))
		span.SetName(fmt.Sprintf("span-%d", i))
		span.Status().SetCode(ptrace.StatusCodeError)
		start, end := traceStart, traceStart.Add(time.Second)
		if i > 0 {
			span.SetParentSpanID(testSpanID(0))
			start = traceStart.Add(time.Duration(i) * 10 * time.Millisecond)
			end = start.Add(5 * time.Millisecond)
		}
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(end))
		batches = append(batches, batch)
	}
	return batches
}

// testSpanID returns the ID of the span that makeSpanBatches puts into the batch with this index.
func testSpanID(index int) pcommon.SpanID {
	return pcommon.SpanID{7: byte(index + 1)}
}

func TestLoadTrace_Errors(t *testing.T) {
	storageErr := errors.New("database connection failed")
	tests := []struct {
		name      string
		reader    *batchReader
		expectErr string
	}{
		{
			name:      "missing trace",
			reader:    &batchReader{},
			expectErr: "trace not found",
		},
		{
			name:      "storage error",
			reader:    &batchReader{err: storageErr},
			expectErr: "failed to get trace: database connection failed",
		},
		{
			name:      "storage error after a part of the trace",
			reader:    &batchReader{batches: makeSpanBatches(2), err: storageErr},
			expectErr: "failed to get trace: database connection failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queryService := querysvc.NewQueryService(tt.reader, nil, querysvc.QueryServiceOptions{})
			trace, err := loadTrace(context.Background(), queryService, querysvc.GetTraceParams{
				TraceIDs: []tracestore.GetTraceParams{{TraceID: testTraceIDBytes}},
			})
			require.EqualError(t, err, tt.expectErr)
			assert.Equal(t, tracestore.TraceChunk{}, trace)
		})
	}
}
