// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestoremetrics

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

func TestSuccessfulUnderlyingCalls(t *testing.T) {
	mf := metricstest.NewFactory(0)

	mockReader := mocks.Reader{}
	mrs := NewReaderDecorator(&mockReader, mf)
	traces := []ptrace.Traces{ptrace.NewTraces(), ptrace.NewTraces()}
	mockReader.On("GetServices", context.Background()).Return([]string{"service-x"}, nil)
	mrs.GetServices(context.Background())
	operationQuery := tracestore.OperationQueryParams{ServiceName: "something"}
	mockReader.On("GetOperations", context.Background(), operationQuery).
		Return([]tracestore.Operation{{}}, nil)
	mrs.GetOperations(context.Background(), operationQuery)
	mockReader.On("GetTraces", context.Background(), []tracestore.GetTraceParams{{}}).Return(emptyIter[ptrace.Traces](traces, nil))
	count := 0
	for range mrs.GetTraces(context.Background(), tracestore.GetTraceParams{}) {
		if count != 0 {
			break
		}
		count++
	}
	mockReader.On("FindTraces", context.Background(), tracestore.TraceQueryParams{}).
		Return(emptyIter[ptrace.Traces](traces, nil))
	count = 0
	for range mrs.FindTraces(context.Background(), tracestore.TraceQueryParams{}) {
		if count != 0 {
			break
		}
		count++
	}
	mockReader.On("FindTraceIDs", context.Background(), tracestore.TraceQueryParams{}).
		Return(pageChunkIter([]tracestore.PageChunk[[]tracestore.FoundTraceID]{{Results: []tracestore.FoundTraceID{{TraceID: [16]byte{}}, {TraceID: [16]byte{}}}}}, nil))
	count = 0
	for range mrs.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{}) {
		if count != 0 {
			break
		}
		count++
	}
	counters, gauges := mf.Snapshot()
	expected := map[string]int64{
		"requests|operation=get_operations|result=ok":  1,
		"requests|operation=get_operations|result=err": 0,
		"requests|operation=get_trace|result=ok":       1,
		"requests|operation=get_trace|result=err":      0,
		"requests|operation=find_traces|result=ok":     1,
		"requests|operation=find_traces|result=err":    0,
		"requests|operation=find_trace_ids|result=ok":  1,
		"requests|operation=find_trace_ids|result=err": 0,
		"requests|operation=get_services|result=ok":    1,
		"requests|operation=get_services|result=err":   0,
		"responses|operation=get_trace":                2,
		"responses|operation=find_traces":              2,
		"responses|operation=find_trace_ids":           2,
		"responses|operation=get_operations":           1,
		"responses|operation=get_services":             1,
	}

	existingKeys := []string{
		"latency|operation=get_operations|result=ok.P50",
		"latency|operation=find_traces|result=ok.P50", // this is not exhaustive
	}
	nonExistentKeys := []string{
		"latency|operation=get_operations|result=err.P50",
	}

	checkExpectedExistingAndNonExistentCounters(t, counters, expected, gauges, existingKeys, nonExistentKeys)
}

func checkExpectedExistingAndNonExistentCounters(t *testing.T,
	actualCounters,
	expectedCounters,
	actualGauges map[string]int64,
	existingKeys,
	nonExistentKeys []string,
) {
	for k, v := range expectedCounters {
		assert.Equal(t, v, actualCounters[k], k)
	}

	for _, k := range existingKeys {
		_, ok := actualGauges[k]
		assert.True(t, ok, k)
	}

	for _, k := range nonExistentKeys {
		_, ok := actualGauges[k]
		assert.False(t, ok, k)
	}
}

func TestFailingUnderlyingCalls(t *testing.T) {
	mf := metricstest.NewFactory(0)

	mockReader := mocks.Reader{}
	mrs := NewReaderDecorator(&mockReader, mf)
	returningErr := assert.AnError
	mockReader.On("GetServices", context.Background()).
		Return(nil, returningErr)
	mrs.GetServices(context.Background())
	operationQuery := tracestore.OperationQueryParams{ServiceName: "something"}
	mockReader.On("GetOperations", context.Background(), operationQuery).
		Return(nil, returningErr)
	mrs.GetOperations(context.Background(), operationQuery)
	mockReader.On("GetTraces", context.Background(), []tracestore.GetTraceParams{{}}).
		Return(emptyIter[ptrace.Traces](nil, returningErr))
	for range mrs.GetTraces(context.Background(), tracestore.GetTraceParams{}) {
		t.Log("GetTraces iteration")
	}
	mockReader.On("FindTraces", context.Background(), tracestore.TraceQueryParams{}).
		Return(emptyIter[ptrace.Traces](nil, returningErr))
	for range mrs.FindTraces(context.Background(), tracestore.TraceQueryParams{}) {
		t.Log("FindTraces iteration")
	}
	mockReader.On("FindTraceIDs", context.Background(), tracestore.TraceQueryParams{}).
		Return(pageChunkIter[[]tracestore.FoundTraceID](nil, returningErr))
	for range mrs.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{}) {
		t.Log("FindTraceIDs iteration")
	}
	counters, gauges := mf.Snapshot()
	expecteds := map[string]int64{
		"requests|operation=get_operations|result=ok":  0,
		"requests|operation=get_operations|result=err": 1,
		"requests|operation=get_trace|result=ok":       0,
		"requests|operation=get_trace|result=err":      1,
		"requests|operation=find_traces|result=ok":     0,
		"requests|operation=find_traces|result=err":    1,
		"requests|operation=find_trace_ids|result=ok":  0,
		"requests|operation=find_trace_ids|result=err": 1,
		"requests|operation=get_services|result=ok":    0,
		"requests|operation=get_services|result=err":   1,
	}

	existingKeys := []string{
		"latency|operation=get_operations|result=err.P50",
	}

	nonExistentKeys := []string{
		"latency|operation=get_operations|result=ok.P50",
		"latency|operation=query|result=ok.P50", // this is not exhaustive
	}

	checkExpectedExistingAndNonExistentCounters(t, counters, expecteds, gauges, existingKeys, nonExistentKeys)
}

func emptyIter[T any](td []T, err error) iter.Seq2[[]T, error] {
	return func(yield func([]T, error) bool) {
		if err != nil {
			yield(nil, err)
			return
		}
		for _, t := range td {
			if !yield([]T{t}, nil) {
				return
			}
		}
	}
}

func pageChunkIter[T any](chunks []tracestore.PageChunk[T], err error) iter.Seq2[tracestore.PageChunk[T], error] {
	return func(yield func(tracestore.PageChunk[T], error) bool) {
		if err != nil {
			yield(tracestore.PageChunk[T]{}, err)
			return
		}
		for _, chunk := range chunks {
			if !yield(chunk, nil) {
				return
			}
		}
	}
}

func TestReadMetricsDecorator_FindTraceSummaries(t *testing.T) {
	mf := metricstest.NewFactory(0)

	inner := &mocks.Reader{}
	summaries := []tracestore.TraceSummary{{RootServiceName: "svc-a"}, {RootServiceName: "svc-b"}}
	inner.On("FindTraceSummaries", context.Background(), tracestore.TraceQueryParams{}).
		Return(pageChunkIter([]tracestore.PageChunk[[]tracestore.TraceSummary]{{
			Results:       summaries,
			NextPageToken: "next-page",
		}}, nil))

	d := NewReaderDecorator(inner, mf)

	var got []tracestore.TraceSummary
	for chunk, err := range d.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{}) {
		require.NoError(t, err)
		got = append(got, chunk.Results...)
		assert.Equal(t, tracestore.PageToken("next-page"), chunk.NextPageToken)
	}
	assert.Len(t, got, len(summaries))

	counters, _ := mf.Snapshot()
	assert.Equal(t, int64(1), counters["requests|operation=find_trace_summaries|result=ok"])
	assert.Equal(t, int64(int64(len(summaries))), counters["responses|operation=find_trace_summaries"])
}

func TestReadMetricsDecorator_FindTraceIDsPreservesNextPageToken(t *testing.T) {
	mf := metricstest.NewFactory(0)
	inner := &mocks.Reader{}
	inner.On("FindTraceIDs", context.Background(), tracestore.TraceQueryParams{}).
		Return(pageChunkIter([]tracestore.PageChunk[[]tracestore.FoundTraceID]{{
			NextPageToken: "next-page",
		}}, nil))

	d := NewReaderDecorator(inner, mf)
	chunks := []tracestore.PageChunk[[]tracestore.FoundTraceID]{}
	for chunk, err := range d.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{}) {
		require.NoError(t, err)
		chunks = append(chunks, chunk)
	}

	require.Len(t, chunks, 1)
	assert.Equal(t, tracestore.PageToken("next-page"), chunks[0].NextPageToken)
}

func TestReadMetricsDecorator_FindTraceSummaries_Error(t *testing.T) {
	mf := metricstest.NewFactory(0)

	inner := &mocks.Reader{}
	inner.On("FindTraceSummaries", context.Background(), tracestore.TraceQueryParams{}).
		Return(pageChunkIter[[]tracestore.TraceSummary](nil, assert.AnError))

	d := NewReaderDecorator(inner, mf)
	for range d.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{}) {
		t.Log("FindTraceSummaries error iteration")
	}

	counters, _ := mf.Snapshot()
	assert.Equal(t, int64(1), counters["requests|operation=find_trace_summaries|result=err"])
}

func TestReadMetricsDecorator_FindTraceSummaries_Unsupported(t *testing.T) {
	tests := []struct {
		name       string
		summaries  iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error]
		wantErr    error
		wantErrors int64
	}{
		{
			// A search on a reader without native summaries does not count as a failed request.
			name:      "reader without native summaries",
			summaries: tracestore.UnsupportedTraceSummaries{}.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{}),
			wantErr:   errors.ErrUnsupported,
		},
		{
			name:       "query the reader cannot serve",
			summaries:  pageChunkIter[[]tracestore.TraceSummary](nil, tracestore.ErrFilterUnsupported),
			wantErr:    tracestore.ErrFilterUnsupported,
			wantErrors: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mf := metricstest.NewFactory(0)
			inner := &mocks.Reader{}
			inner.On("FindTraceSummaries", context.Background(), tracestore.TraceQueryParams{}).Return(tt.summaries)

			d := NewReaderDecorator(inner, mf)
			for _, err := range d.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{}) {
				require.ErrorIs(t, err, tt.wantErr)
			}

			counters, _ := mf.Snapshot()
			assert.Equal(t, tt.wantErrors, counters["requests|operation=find_trace_summaries|result=err"])
			assert.Zero(t, counters["requests|operation=find_trace_summaries|result=ok"])
		})
	}
}

func TestReadMetricsDecorator_FindTraceSummaries_EarlyExit(t *testing.T) {
	mf := metricstest.NewFactory(0)

	inner := &mocks.Reader{}
	// emptyIter yields each summary as its own batch. The consumer stops after the
	// second batch, exercising the !yield early-exit path inside FindTraceSummaries:
	// the third summary must never be delivered.
	summaries := []tracestore.TraceSummary{
		{RootServiceName: "svc-a"},
		{RootServiceName: "svc-b"},
		{RootServiceName: "svc-c"},
	}
	inner.On("FindTraceSummaries", context.Background(), tracestore.TraceQueryParams{}).
		Return(pageChunkIter([]tracestore.PageChunk[[]tracestore.TraceSummary]{
			{Results: summaries[:1]},
			{Results: summaries[1:2]},
			{Results: summaries[2:]},
		}, nil))

	d := NewReaderDecorator(inner, mf)
	var got []tracestore.TraceSummary
	for chunk, err := range d.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{}) {
		require.NoError(t, err)
		got = append(got, chunk.Results...)
		if len(got) == 2 {
			break
		}
	}

	// The consumer received exactly the first two summaries; the third was never yielded.
	require.Len(t, got, 2)
	assert.Equal(t, "svc-a", got[0].RootServiceName)
	assert.Equal(t, "svc-b", got[1].RootServiceName)

	// The deferred metrics emit still runs on early exit, counting the batches
	// delivered before the break as a successful operation.
	counters, _ := mf.Snapshot()
	assert.Equal(t, int64(1), counters["requests|operation=find_trace_summaries|result=ok"])
	assert.Equal(t, int64(2), counters["responses|operation=find_trace_summaries"])
}

// TestReadMetricsDecorator_SearchCapabilities pins that the decorator forwards the
// backend's declaration rather than answering for itself. This decorator wraps every
// reader the factories build, so answering here would hide a capability the backend has
// from everything downstream (RFC 0013 §3.1).
//
// The cases enumerate every permutation of SearchCapabilities, so forwarding is proven
// per field rather than for one value that happens to pass;
// TestSearchCapabilities_FieldCount fails when a field is added without extending this
// table.
func TestReadMetricsDecorator_SearchCapabilities(t *testing.T) {
	for _, caps := range []tracestore.SearchCapabilities{
		{WithoutServiceName: false},
		{WithoutServiceName: true},
		{SameSpanConjunction: true},
		{Paginated: false},
		{Paginated: true},
		{SpanSearch: false},
		{SpanSearch: true},
		{SpanSorting: false},
		{SpanSorting: true},
	} {
		t.Run(fmt.Sprintf("%+v", caps), func(t *testing.T) {
			inner := &mocks.Reader{}
			inner.On("SearchCapabilities", mock.Anything).Return(caps, nil)

			d := NewReaderDecorator(inner, metricstest.NewFactory(0))

			got, err := d.SearchCapabilities(context.Background())
			require.NoError(t, err)
			assert.Equal(t, caps, got)
		})
	}
}

func TestReadMetricsDecorator_FindSpans(t *testing.T) {
	mf := metricstest.NewFactory(0)

	inner := &mocks.Reader{}
	pages := []tracestore.PageChunk[ptrace.Traces]{{}, {NextPageToken: "next-page"}}
	inner.On("FindSpans", context.Background(), tracestore.SpanQueryParams{}).
		Return(pageChunkIter(pages, nil))

	d := NewReaderDecorator(inner, mf)

	var got []tracestore.PageChunk[ptrace.Traces]
	for chunk, err := range d.FindSpans(context.Background(), tracestore.SpanQueryParams{}) {
		require.NoError(t, err)
		got = append(got, chunk)
	}
	require.Len(t, got, len(pages))
	assert.Empty(t, got[0].NextPageToken)
	assert.Equal(t, tracestore.PageToken("next-page"), got[1].NextPageToken)

	counters, _ := mf.Snapshot()
	assert.Equal(t, int64(1), counters["requests|operation=find_spans|result=ok"])
	assert.Equal(t, int64(len(pages)), counters["responses|operation=find_spans"])
}

func TestReadMetricsDecorator_FindSpans_Error(t *testing.T) {
	mf := metricstest.NewFactory(0)

	inner := &mocks.Reader{}
	inner.On("FindSpans", context.Background(), tracestore.SpanQueryParams{}).
		Return(pageChunkIter[ptrace.Traces](nil, assert.AnError))

	d := NewReaderDecorator(inner, mf)
	for range d.FindSpans(context.Background(), tracestore.SpanQueryParams{}) {
		t.Log("FindSpans error iteration")
	}

	counters, _ := mf.Snapshot()
	assert.Equal(t, int64(1), counters["requests|operation=find_spans|result=err"])
}

func TestReadMetricsDecorator_FindSpans_EarlyExit(t *testing.T) {
	mf := metricstest.NewFactory(0)

	inner := &mocks.Reader{}
	// emptyIter yields each page as its own batch. The consumer stops after the
	// second batch, so the third page must never be delivered.
	pages := []tracestore.PageChunk[ptrace.Traces]{{}, {}, {NextPageToken: "next-page"}}
	inner.On("FindSpans", context.Background(), tracestore.SpanQueryParams{}).
		Return(pageChunkIter(pages, nil))

	d := NewReaderDecorator(inner, mf)
	var got []tracestore.PageChunk[ptrace.Traces]
	for chunk, err := range d.FindSpans(context.Background(), tracestore.SpanQueryParams{}) {
		require.NoError(t, err)
		got = append(got, chunk)
		if len(got) == 2 {
			break
		}
	}

	require.Len(t, got, 2)
	assert.Empty(t, got[0].NextPageToken)
	assert.Empty(t, got[1].NextPageToken)

	counters, _ := mf.Snapshot()
	assert.Equal(t, int64(1), counters["requests|operation=find_spans|result=ok"])
	assert.Equal(t, int64(2), counters["responses|operation=find_spans"])
}
