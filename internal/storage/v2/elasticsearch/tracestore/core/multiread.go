// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"slices"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	esquery "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
)

// traceBatch is the spans of one trace that one search returned. A search returns
// a limited number of spans, and also reports how many spans of the trace exist in
// storage. totalSpanCount is that number. When it is larger than len(spans), the
// trace has spans that are not loaded yet.
type traceBatch struct {
	spans          []dbmodel.Span
	totalSpanCount int
}

// traceTimeRanges is a trace ID with all the time ranges that are searched for the
// spans of the trace. It is the grouped form of the lookups of one trace ID, and
// one search is built from it.
type traceTimeRanges struct {
	traceID    dbmodel.TraceID
	timeRanges []TimeRange
}

// unfinishedTrace is a trace whose first batch holds only a part of its spans.
// missingSpanCount is the number of spans that the first batch lacks.
type unfinishedTrace struct {
	searchedRanges   traceTimeRanges
	firstBatch       traceBatch
	missingSpanCount int
}

// multiRead loads traces and yields their spans in batches. Each traceTimeRanges in the
// input names one trace ID and the time ranges in which to search for it. A batch is
// the spans of one trace that one search returned, and maxDocCount limits the spans
// that one search returns.
//
// The first _msearch request holds one search for each trace, and the searches share
// maxDocCount between them. Traces that came back whole are yielded first. The others
// are finished starting with the one that lacks the fewest spans: several share one
// request while the spans that they lack fit in maxDocCount, and a trace that lacks
// more than that gets requests of its own.
//
// The memory held is therefore bounded, however large the traces are: at most
// maxDocCount spans in the first batches that are not yielded yet, and at most
// maxDocCount spans in the batches of one later request. Two cases exceed that. With
// more traces than maxDocCount, the first request returns one span for each trace.
// While multiRead finishes a trace that grew after the first request, it also holds
// the batches of the request that the trace shared with other traces.
//
// The batches of one trace are consecutive, no batch is empty, and the traces are not
// yielded in the order in which they were requested. A request or a search that fails
// ends the iteration with the error, after the batches that were yielded before it.
// No request is sent after the consumer stops.
func (s *SpanReader) multiRead(ctx context.Context, requestedTraces []traceTimeRanges) iter.Seq2[[]dbmodel.Span, error] {
	return func(yield func([]dbmodel.Span, error) bool) {
		ctx, childSpan := s.tracer.Start(ctx, "multiRead")
		defer childSpan.End()
		logTraceIDs(childSpan, requestedTraces)

		if len(requestedTraces) == 0 {
			return
		}

		yieldAndLogError := func(spans []dbmodel.Span, err error) bool {
			if err != nil {
				logErrorToSpan(childSpan, err)
			}
			return yield(spans, err)
		}

		firstBatchSize := max(s.maxDocCount/len(requestedTraces), 1)
		firstSearches := make([]esclient.MultiSearchRequest, len(requestedTraces))
		for i, requestedTrace := range requestedTraces {
			firstSearches[i] = s.buildTraceSearch(requestedTrace, firstBatchSize, nil)
		}
		firstBatches, err := s.searchTraceBatches(ctx, firstSearches)
		if err != nil {
			yieldAndLogError(nil, err)
			return
		}

		var unfinishedTraces []unfinishedTrace
		for i, batch := range firstBatches {
			missingSpanCount := batch.totalSpanCount - len(batch.spans)
			switch {
			case len(batch.spans) == 0:
				// The trace was not found.
			case missingSpanCount > 0:
				unfinishedTraces = append(unfinishedTraces, unfinishedTrace{
					searchedRanges:   requestedTraces[i],
					firstBatch:       batch,
					missingSpanCount: missingSpanCount,
				})
			default:
				// The first search loaded the whole trace.
				if !yield(batch.spans, nil) {
					return
				}
			}
		}

		// The trace that lacks the fewest spans goes first, because the most traces then
		// share a request, and their first batches leave the memory soonest.
		slices.SortStableFunc(unfinishedTraces, func(a, b unfinishedTrace) int {
			return cmp.Compare(a.missingSpanCount, b.missingSpanCount)
		})
		for start := 0; start < len(unfinishedTraces); {
			end := start + 1
			requestSpanCount := unfinishedTraces[start].missingSpanCount
			for end < len(unfinishedTraces) && requestSpanCount+unfinishedTraces[end].missingSpanCount <= s.maxDocCount {
				requestSpanCount += unfinishedTraces[end].missingSpanCount
				end++
			}
			if !s.finishTraces(ctx, unfinishedTraces[start:end], yieldAndLogError) {
				return
			}
			start = end
		}
	}
}

// buildTraceSearch builds the search that returns at most size spans of the requested
// trace, starting after the last span of loadedSpans. See timeRangeDesign in reader.go
// for the index list and the time filter.
func (s *SpanReader) buildTraceSearch(requestedTrace traceTimeRanges, size int, loadedSpans []dbmodel.Span) esclient.MultiSearchRequest {
	earliestStart := requestedTrace.timeRanges[0].Start
	latestEnd := requestedTrace.timeRanges[0].End
	timeRangeQueries := make([]esquery.Query, len(requestedTrace.timeRanges))
	for i, timeRange := range requestedTrace.timeRanges {
		if timeRange.Start.Before(earliestStart) {
			earliestStart = timeRange.Start
		}
		if timeRange.End.After(latestEnd) {
			latestEnd = timeRange.End
		}
		timeRangeQueries[i] = s.buildStartTimeQuery(timeRange.Start.Add(-s.maxTraceDuration), timeRange.End.Add(s.maxTraceDuration))
	}
	timeFilter := timeRangeQueries[0]
	if len(timeRangeQueries) > 1 {
		timeFilter = esquery.NewBoolQuery().Should(timeRangeQueries...)
	}
	var cursor *traceReadCursor
	if len(loadedSpans) > 0 {
		lastSpan := loadedSpans[len(loadedSpans)-1]
		cursor = &traceReadCursor{
			startTime: lastSpan.StartTime,
			spanID:    string(lastSpan.SpanID),
		}
	}
	query := esquery.NewBoolQuery().
		Must(buildTraceByIDQuery(requestedTrace.traceID)).
		Must(timeFilter)
	return esclient.MultiSearchRequest{
		Indices: s.spanRotation.ReadTargets(earliestStart.Add(-s.maxTraceDuration), latestEnd.Add(s.maxTraceDuration)),
		Search:  s.buildTraceReadRequest(query, size, cursor),
	}
}

// buildTraceReadRequest builds the search body for one batch of a trace: the trace's
// query, limited to size spans, ordered by (startTime, spanID) ascending, with
// track_total_hits so multiRead knows when a trace is fully fetched. The first
// search of a trace passes a nil cursor and omits search_after — the startTime range
// filter already bounds the lower end; a later search passes the (startTime, spanID)
// of the last span that was loaded to resume after it. See traceReadCursor for why
// the spanID tie-breaker is required.
func (*SpanReader) buildTraceReadRequest(q esquery.Query, size int, cursor *traceReadCursor) esclient.SearchRequest {
	req := esclient.SearchRequest{
		Query: q,
		Size:  size,
		Sort: []esclient.SortOrder{
			{Field: startTimeField, Order: esquery.Ascending},
			{Field: spanIDField, Order: esquery.Ascending},
		},
		TrackTotalHits: true,
	}
	if cursor != nil {
		req.SearchAfter = []any{cursor.startTime, cursor.spanID}
	}
	return req
}

// searchTraceBatches sends the searches in one _msearch request and returns the
// batch of each search, in the order of the searches.
func (s *SpanReader) searchTraceBatches(ctx context.Context, searches []esclient.MultiSearchRequest) ([]traceBatch, error) {
	responses, err := s.searcher.MultiSearch(ctx, searches)
	if err != nil {
		return nil, err
	}
	// A response that lacks the item of a search is malformed. Taking the missing
	// item for an empty result would report a trace as not found, or end it after
	// the batches that were already yielded.
	if len(responses) != len(searches) {
		return nil, fmt.Errorf("multi-search returned %d responses for %d searches", len(responses), len(searches))
	}
	batches := make([]traceBatch, len(searches))
	for i := range responses {
		// A failed _msearch item carries an error payload and no hits; taking it for
		// an empty result would silently drop the trace, or truncate it when a later
		// search of the trace fails.
		if itemErr := responses[i].Err(); itemErr != nil {
			return nil, fmt.Errorf("multi-search item failed: %w", itemErr)
		}
		spans, err := s.collectSpans(responses[i].Hits.Hits)
		if err != nil {
			return nil, err
		}
		batches[i] = traceBatch{
			spans:          spans,
			totalSpanCount: responses[i].Hits.Total.Value,
		}
	}
	return batches, nil
}

// finishTraces loads the spans that the given traces lack with one _msearch request
// for all of them, and yields each trace: its first batch, then the batch of this
// request. A trace that still lacks spans after that is finished with requests of
// its own before the next trace is yielded. finishTraces returns false when the
// iteration has to end, because the consumer stopped or a request failed.
func (s *SpanReader) finishTraces(ctx context.Context, traces []unfinishedTrace, yield func([]dbmodel.Span, error) bool) bool {
	searches := make([]esclient.MultiSearchRequest, len(traces))
	for i, unfinishedTrace := range traces {
		searches[i] = s.buildTraceSearch(unfinishedTrace.searchedRanges, min(unfinishedTrace.missingSpanCount, s.maxDocCount), unfinishedTrace.firstBatch.spans)
	}
	// The first trace is the next one to be yielded, so its first batch does not
	// have to wait for the request, and a consumer that stops here saves the request.
	if !yield(traces[0].firstBatch.spans, nil) {
		return false
	}
	// A batch that was yielded is dropped, here and below, so that the reader does
	// not keep its spans in memory while it loads the batches that follow.
	traces[0].firstBatch.spans = nil
	batches, err := s.searchTraceBatches(ctx, searches)
	if err != nil {
		yield(nil, err)
		return false
	}
	for i := range traces {
		unfinishedTrace := &traces[i]
		if i > 0 && !yield(unfinishedTrace.firstBatch.spans, nil) {
			return false
		}
		unfinishedTrace.firstBatch.spans = nil
		loadedSpanCount := unfinishedTrace.firstBatch.totalSpanCount - unfinishedTrace.missingSpanCount
		batch := batches[i]
		batches[i] = traceBatch{}
		for len(batch.spans) > 0 {
			if !yield(batch.spans, nil) {
				return false
			}
			loadedSpanCount += len(batch.spans)
			if loadedSpanCount >= batch.totalSpanCount {
				break
			}
			nextBatches, err := s.searchTraceBatches(ctx, []esclient.MultiSearchRequest{
				s.buildTraceSearch(unfinishedTrace.searchedRanges, s.maxDocCount, batch.spans),
			})
			if err != nil {
				yield(nil, err)
				return false
			}
			batch = nextBatches[0]
		}
	}
	return true
}

// logTraceIDs records the IDs of the requested traces on the reader's own
// tracing span. It builds the list only when the span is recorded.
func logTraceIDs(span trace.Span, requestedTraces []traceTimeRanges) {
	if !span.IsRecording() {
		return
	}
	traceIDs := make([]string, len(requestedTraces))
	for i, requestedTrace := range requestedTraces {
		traceIDs[i] = string(requestedTrace.traceID)
	}
	span.SetAttributes(attribute.Key("trace_ids").StringSlice(traceIDs))
}
