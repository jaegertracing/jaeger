// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	esquery "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
)

const (
	traceIDAggregation   = "traceIDs"
	indexPrefixSeparator = "-"

	traceIDField           = "traceID"
	spanIDField            = "spanID"
	durationField          = "duration"
	startTimeField         = "startTime"
	startTimeMillisField   = "startTimeMillis"
	serviceNameField       = "process.serviceName"
	operationNameField     = "operationName"
	parentSpanIDField      = "parentSpanID"
	objectTagsField        = "tag"
	objectProcessTagsField = "process.tag"
	nestedTagsField        = "tags"
	nestedProcessTagsField = "process.tags"
	nestedLogFieldsField   = "logs.fields"
	tagKeyField            = "key"
	tagValueField          = "value"
	// numberSubField is the sub-field the typed-attribute mapping indexes a numeric
	// attribute value in, beside the keyword the same value is indexed as (RFC 0015).
	numberSubField = "number"
	errorTag       = "error"

	defaultSearchDepth = 100

	DawnOfTimeSpanAge = time.Hour * 24 * 365 * 50
)

var (
	// ErrStartTimeMinGreaterThanMax occurs when start time min is above start time max
	ErrStartTimeMinGreaterThanMax = errors.New("start Time Minimum is above Maximum")

	// ErrDurationMinGreaterThanMax occurs when duration min is above duration max
	ErrDurationMinGreaterThanMax = errors.New("duration Minimum is above Maximum")

	// ErrMalformedRequestObject occurs when a request object is nil
	ErrMalformedRequestObject = errors.New("malformed request object")

	// ErrStartAndEndTimeNotSet occurs when start time and end time are not set
	ErrStartAndEndTimeNotSet = errors.New("start and End Time must be set")

	// ErrUnableToFindTraceIDAggregation occurs when an aggregation query for TraceIDs fail.
	ErrUnableToFindTraceIDAggregation = errors.New("could not find aggregation of traceIDs")

	defaultMaxDuration = model.DurationAsMicroseconds(time.Hour * 24)

	objectTagFieldList = []string{objectTagsField, objectProcessTagsField}

	nestedTagFieldList = []string{nestedTagsField, nestedProcessTagsField, nestedLogFieldsField}

	_ Reader = (*SpanReader)(nil) // check API conformance
)

// Time-range design (referenced as "timeRangeDesign" in comments below):
//
// There are two read operations with different time-range semantics:
//
//  1. FindTraceIDs: the user always supplies [StartTimeMin, StartTimeMax]. No adjustment needed.
//
//  2. GetTraces (by trace ID): the caller may supply a start time and an end time with each
//     trace ID, and it may name one trace ID several times, each time with another time range.
//     A start time that is not set stands for now-maxSpanAge, and an end time that is not set
//     stands for now, so a lookup without a time range uses [now-maxSpanAge, now].
//     A start time before now-maxSpanAge is moved to now-maxSpanAge, so the index list
//     never covers more than maxSpanAge and maxTraceDuration on both sides.
//     - Periodic indices: maxSpanAge should match data retention (e.g., 7d). ReadTargets generates
//       only existing indices within that window.
//     - Alias indices: a single alias covers all data. The factory overrides maxSpanAge to
//       DawnOfTimeSpanAge (50 years) so the time-range filter doesn't exclude old traces.
//
// multiRead loads the traces for GetTraces and for FindTraces. For FindTraces every trace has
// one time range, the user's search window. For GetTraces a trace has one time range for each
// time that the caller named its ID, and a span is loaded when it starts in any of them.
//
// multiRead widens every time range by maxTraceDuration on both sides, because a trace may
// extend beyond the range that the caller knows: the search window of FindTraces has to hold
// only one matching span of the trace. The index list of a trace covers the time from the
// earliest start to the latest end of its widened time ranges.
//
// multiRead always adds the widened time ranges to the ES query as a filter for shard pruning
// (helps ES skip irrelevant shards). This is harmless for periodic indices and essential for
// aliases.
//
// TODO: future improvement:
//   - With data streams, store a materialized view of (traceID, minStartTime, maxEndTime) to
//     enable precise time-range scoping for GetTraces (similar to ClickHouse approach).

// SpanReader can query for and load traces from ElasticSearch
type SpanReader struct {
	searcher esclient.Searcher
	// numericAttributes says the span indices map attribute values as numbers beside the
	// keyword, which is what an ordering predicate on an attribute ranges over (RFC 0015).
	numericAttributes bool
	// maxSpanAge is how far back (in terms of timestamped indices)
	// we look when loading trace by ID without a start time.
	maxSpanAge time.Duration
	// servicesMaxLookback bounds GetServices/GetOperations independently from maxSpanAge,
	// which may be widened to DawnOfTimeSpanAge for trace reads through an alias or data stream.
	servicesMaxLookback     time.Duration
	maxTraceDuration        time.Duration
	serviceOperationStorage *ServiceOperationStorage
	spanRotation            indices.Rotation
	serviceRotation         indices.Rotation
	maxDocCount             int
	spanSearchTieBreakByID  bool
	logger                  *zap.Logger
	tracer                  trace.Tracer
	dotReplacer             dbmodel.DotReplacer
}

// SpanReaderParams holds constructor params for NewSpanReader
type SpanReaderParams struct {
	// Searcher is the esclient data-plane search client backing every read path:
	// service/operation reads, trace-ID and trace lookups, and native summaries.
	Searcher esclient.Searcher
	// NumericAttributes is indices.spans.numeric_attributes: whether the span indices carry
	// the numeric sub-field an ordering predicate on an attribute ranges over.
	NumericAttributes bool
	MaxSpanAge        time.Duration
	// ServicesMaxLookback bounds GetServices/GetOperations.
	ServicesMaxLookback time.Duration
	MaxTraceDuration    time.Duration
	MaxDocCount         int
	// SpanSearchTieBreakByID sorts a span search on _id after the ordering terms; see the
	// configuration field of the same name.
	SpanSearchTieBreakByID bool
	TagDotReplacement      string
	Logger                 *zap.Logger
	Tracer                 trace.Tracer
	SpanRotation           indices.Rotation
	ServiceRotation        indices.Rotation
}

// NewSpanReader returns a new SpanReader with a metrics.
func NewSpanReader(p SpanReaderParams) *SpanReader {
	return &SpanReader{
		searcher:                p.Searcher,
		numericAttributes:       p.NumericAttributes,
		maxSpanAge:              p.MaxSpanAge,
		servicesMaxLookback:     p.ServicesMaxLookback,
		maxTraceDuration:        p.MaxTraceDuration,
		serviceOperationStorage: NewServiceOperationStorage(p.Searcher, p.Logger, 0), // read-only; the decorator takes care of metrics
		spanRotation:            p.SpanRotation,
		serviceRotation:         p.ServiceRotation,
		maxDocCount:             p.MaxDocCount,
		spanSearchTieBreakByID:  p.SpanSearchTieBreakByID,
		logger:                  p.Logger,
		tracer:                  p.Tracer,
		dotReplacer:             dbmodel.NewDotReplacer(p.TagDotReplacement),
	}
}

// traceReadCursor is the search_after pagination cursor for the per-trace read:
// the (startTime, spanID) pair of the last span of the previous page. spanID is
// the tie-breaker startTime alone cannot provide — spans routinely share a
// startTime (it has microsecond granularity, and SDKs that batch at millisecond
// precision emit many spans at the same instant), and search_after resumes
// strictly after the cursor, so paging on startTime alone silently drops every
// span that shares the boundary timestamp. Elasticsearch/OpenSearch require a
// unique tie-breaker field for a correct search_after; spanID is unique within a
// trace and stored as a sortable keyword.
type traceReadCursor struct {
	startTime uint64
	spanID    string
}

// TimeRange bounds the start times of the spans that a lookup loads. In GetTraces a
// Start that is zero or earlier than now minus maxSpanAge stands for now minus
// maxSpanAge, and a zero End stands for now.
type TimeRange struct {
	Start time.Time
	End   time.Time
}

// TraceLookup is a trace ID with the time ranges that are searched for the spans of
// the trace. GetTraces searches a lookup without a time range as if it had one
// time range whose Start and End are zero.
type TraceLookup struct {
	TraceID    dbmodel.TraceID
	TimeRanges []TimeRange
}

// traceBatch is the spans of one trace that one search returned. totalSpanCount is
// the number of spans of the trace that the search matched, and it is larger than
// the number of returned spans when the search was limited to fewer.
type traceBatch struct {
	spans          []dbmodel.Span
	totalSpanCount int
}

// unfinishedTrace is a trace whose first batch holds only a part of its spans.
// missingSpanCount is the number of spans that the first batch lacks.
type unfinishedTrace struct {
	lookup           TraceLookup
	firstBatch       traceBatch
	missingSpanCount int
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

// GetTraces loads the traces of the given lookups and yields their spans in batches,
// as multiRead does. See timeRangeDesign above for the time ranges of a lookup.
func (s *SpanReader) GetTraces(ctx context.Context, lookups []TraceLookup) iter.Seq2[[]dbmodel.Span, error] {
	return func(yield func([]dbmodel.Span, error) bool) {
		ctx, span := s.tracer.Start(ctx, "GetTrace")
		defer span.End()
		s.multiRead(ctx, s.mergeLookupsByTraceID(lookups, time.Now()))(yield)
	}
}

// mergeLookupsByTraceID returns one lookup for each trace ID, with the time ranges of
// all the lookups that name the ID. Two searches for one trace would yield its spans
// twice, and not consecutively when another trace comes between them.
func (s *SpanReader) mergeLookupsByTraceID(lookups []TraceLookup, now time.Time) []TraceLookup {
	earliestStart := now.Add(-s.maxSpanAge)
	mergedLookups := make([]TraceLookup, 0, len(lookups))
	mergedIndexByTraceID := make(map[dbmodel.TraceID]int, len(lookups))
	for _, lookup := range lookups {
		mergedIndex, isRepeated := mergedIndexByTraceID[lookup.TraceID]
		if !isRepeated {
			mergedIndex = len(mergedLookups)
			mergedIndexByTraceID[lookup.TraceID] = mergedIndex
			mergedLookups = append(mergedLookups, TraceLookup{TraceID: lookup.TraceID})
		}
		timeRanges := lookup.TimeRanges
		if len(timeRanges) == 0 {
			timeRanges = []TimeRange{{}}
		}
		for _, timeRange := range timeRanges {
			// A zero start time is before earliestStart as well. An earlier start time
			// would add an index name to the search for every day that it goes back.
			if timeRange.Start.Before(earliestStart) {
				timeRange.Start = earliestStart
			}
			if timeRange.End.IsZero() {
				timeRange.End = now
			}
			mergedLookups[mergedIndex].TimeRanges = append(mergedLookups[mergedIndex].TimeRanges, timeRange)
		}
	}
	return mergedLookups
}

func (s *SpanReader) collectSpans(esSpansRaw []esclient.SearchHit) ([]dbmodel.Span, error) {
	spans := make([]dbmodel.Span, len(esSpansRaw))

	for i, esSpanRaw := range esSpansRaw {
		dbSpan, err := s.unmarshalJSONSpan(esSpanRaw)
		if err != nil {
			return nil, fmt.Errorf("marshalling JSON to span object failed: %w", err)
		}
		s.mergeAllNestedAndElevatedTagsOfSpan(&dbSpan)
		spans[i] = dbSpan
	}
	return spans, nil
}

func (*SpanReader) unmarshalJSONSpan(esSpanRaw esclient.SearchHit) (dbmodel.Span, error) {
	esSpanInByteArray := esSpanRaw.Source

	var jsonSpan dbmodel.Span

	d := json.NewDecoder(bytes.NewReader(esSpanInByteArray))
	d.UseNumber()
	if err := d.Decode(&jsonSpan); err != nil {
		return dbmodel.Span{}, err
	}
	return jsonSpan, nil
}

// GetServices returns all services traced by Jaeger, ordered by frequency
func (s *SpanReader) GetServices(ctx context.Context) ([]string, error) {
	ctx, span := s.tracer.Start(ctx, "GetService")
	defer span.End()
	currentTime := time.Now()
	jaegerIndices := s.serviceRotation.ReadTargets(currentTime.Add(-s.servicesMaxLookback), currentTime)
	return s.serviceOperationStorage.getServices(ctx, jaegerIndices, s.maxDocCount)
}

// GetOperations returns all operations for a specific service traced by Jaeger
func (s *SpanReader) GetOperations(
	ctx context.Context,
	query dbmodel.OperationQueryParameters,
) ([]dbmodel.Operation, error) {
	ctx, span := s.tracer.Start(ctx, "GetOperations")
	defer span.End()
	currentTime := time.Now()
	jaegerIndices := s.serviceRotation.ReadTargets(currentTime.Add(-s.servicesMaxLookback), currentTime)
	operations, err := s.serviceOperationStorage.getOperations(ctx, jaegerIndices, query.ServiceName, s.maxDocCount)
	if err != nil {
		return nil, err
	}

	// TODO: https://github.com/jaegertracing/jaeger/issues/1923
	// 	- return the operations with actual span kind that meet requirement
	var result []dbmodel.Operation
	for _, operation := range operations {
		result = append(result, dbmodel.Operation{
			Name: operation,
		})
	}
	return result, err
}

// FindTraces finds the traces that match the traceQuery and yields their spans in
// batches, as multiRead does.
func (s *SpanReader) FindTraces(ctx context.Context, traceQuery dbmodel.TraceQueryParameters) iter.Seq2[[]dbmodel.Span, error] {
	return func(yield func([]dbmodel.Span, error) bool) {
		ctx, span := s.tracer.Start(ctx, "FindTraces")
		defer span.End()

		uniqueTraceIDs, err := s.FindTraceIDs(ctx, traceQuery)
		if err != nil {
			yield(nil, err)
			return
		}
		lookups := make([]TraceLookup, len(uniqueTraceIDs))
		for i, traceID := range uniqueTraceIDs {
			lookups[i] = TraceLookup{
				TraceID: traceID,
				TimeRanges: []TimeRange{
					{
						Start: traceQuery.StartTimeMin,
						End:   traceQuery.StartTimeMax,
					},
				},
			}
		}
		s.multiRead(ctx, lookups)(yield)
	}
}

// FindTraceIDs retrieves traces IDs that match the traceQuery
func (s *SpanReader) FindTraceIDs(ctx context.Context, traceQuery dbmodel.TraceQueryParameters) ([]dbmodel.TraceID, error) {
	ctx, span := s.tracer.Start(ctx, "FindTraceIDs")
	defer span.End()

	if err := validateQuery(traceQuery); err != nil {
		return nil, err
	}
	if traceQuery.SearchDepth == 0 {
		traceQuery.SearchDepth = defaultSearchDepth
	}

	esTraceIDs, err := s.findTraceIDsFromQuery(ctx, traceQuery)
	if err != nil {
		return nil, err
	}

	return esTraceIDs, nil
}

// multiRead loads the traces of the given lookups, one lookup for each trace, and
// yields their spans in batches. A batch is the spans of one trace that one search
// returned. maxDocCount is the limit on the number of spans that one search may
// return, so a trace with more spans than that takes several searches. One _msearch
// request holds one or more searches. multiRead limits the searches of one request
// so that together they return at most maxDocCount spans, which bounds the memory
// that the lookup of many large traces takes.
//
// multiRead takes these steps, in this order:
//
//  1. It sends the first _msearch request, which holds one search for each trace.
//     With N traces, each search returns at most maxDocCount / N spans. When N is
//     larger than maxDocCount, each search returns at most one span, and the
//     request returns up to N spans. The spans that this request returned for a
//     trace are the first batch of the trace.
//  2. It yields every trace whose first batch holds all the spans of the trace.
//     It keeps the first batches of the other traces in memory.
//  3. It finishes the other traces in the order of the number of spans that each
//     of them still lacks, starting with the smallest number. Traces that together
//     lack at most maxDocCount spans share one _msearch request, which holds one
//     search for each of them. Each search returns the spans that its trace lacks,
//     which are the spans after the last span of the first batch. Each trace of
//     the request is yielded as two batches: the first batch, then the batch that
//     this request returned.
//  4. A trace that lacks more than maxDocCount spans gets _msearch requests of its
//     own. Each of them holds one search that returns the next maxDocCount spans,
//     and multiRead yields that batch before it sends the next request. A trace of
//     step 3 is finished the same way when it received more spans after the first
//     request, which happens to a trace that is still being written.
//
// The batches of one trace are consecutive, and no batch is empty. The traces are
// not yielded in the order of the lookups. In memory multiRead holds the first
// batches that it has not yielded and the batches of one later request. While it
// finishes a trace that received more spans, it also holds the batches of the
// request that the trace shared with other traces. A request or a search that fails
// ends the iteration with the error, after the batches that were yielded before it.
// After the consumer stops, multiRead sends no request.
func (s *SpanReader) multiRead(ctx context.Context, lookups []TraceLookup) iter.Seq2[[]dbmodel.Span, error] {
	return func(yield func([]dbmodel.Span, error) bool) {
		ctx, childSpan := s.tracer.Start(ctx, "multiRead")
		defer childSpan.End()

		if childSpan.IsRecording() {
			tracesIDs := make([]string, len(lookups))
			for i, lookup := range lookups {
				tracesIDs[i] = string(lookup.TraceID)
			}
			childSpan.SetAttributes(attribute.Key("trace_ids").StringSlice(tracesIDs))
		}

		if len(lookups) == 0 {
			return
		}

		yieldAndLogError := func(spans []dbmodel.Span, err error) bool {
			if err != nil {
				logErrorToSpan(childSpan, err)
			}
			return yield(spans, err)
		}

		firstBatchSize := max(s.maxDocCount/len(lookups), 1)
		firstSearches := make([]esclient.MultiSearchRequest, len(lookups))
		for i, lookup := range lookups {
			firstSearches[i] = s.buildTraceSearch(lookup, firstBatchSize, nil)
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
					lookup:           lookups[i],
					firstBatch:       batch,
					missingSpanCount: missingSpanCount,
				})
			default:
				if !yieldAndLogError(batch.spans, nil) {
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

// finishTraces loads the spans that the given traces lack with one _msearch request
// for all of them, and yields each trace: its first batch, then the batch of this
// request. A trace that still lacks spans after that is finished with requests of
// its own before the next trace is yielded. finishTraces returns false when the
// iteration has to end, because the consumer stopped or a request failed.
func (s *SpanReader) finishTraces(ctx context.Context, traces []unfinishedTrace, yield func([]dbmodel.Span, error) bool) bool {
	searches := make([]esclient.MultiSearchRequest, len(traces))
	for i, unfinishedTrace := range traces {
		searches[i] = s.buildTraceSearch(unfinishedTrace.lookup, min(unfinishedTrace.missingSpanCount, s.maxDocCount), unfinishedTrace.firstBatch.spans)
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
				s.buildTraceSearch(unfinishedTrace.lookup, s.maxDocCount, batch.spans),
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

// searchTraceBatches sends the searches in one _msearch request and returns the
// batch of each search, in the order of the searches.
func (s *SpanReader) searchTraceBatches(ctx context.Context, searches []esclient.MultiSearchRequest) ([]traceBatch, error) {
	responses, err := s.searcher.MultiSearch(ctx, searches)
	if err != nil {
		return nil, err
	}
	// A search without a response keeps an empty batch, as a trace without spans does.
	batches := make([]traceBatch, len(searches))
	for i := range min(len(searches), len(responses)) {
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

// buildTraceSearch builds the search that returns at most size spans of the trace of
// the lookup, starting after the last span of loadedSpans. See timeRangeDesign above
// for the index list and the time filter.
func (s *SpanReader) buildTraceSearch(lookup TraceLookup, size int, loadedSpans []dbmodel.Span) esclient.MultiSearchRequest {
	earliestStart := lookup.TimeRanges[0].Start
	latestEnd := lookup.TimeRanges[0].End
	timeRangeQueries := make([]esquery.Query, len(lookup.TimeRanges))
	for i, timeRange := range lookup.TimeRanges {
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
		Must(buildTraceByIDQuery(lookup.TraceID)).
		Must(timeFilter)
	return esclient.MultiSearchRequest{
		Indices: s.spanRotation.ReadTargets(earliestStart.Add(-s.maxTraceDuration), latestEnd.Add(s.maxTraceDuration)),
		Search:  s.buildTraceReadRequest(query, size, cursor),
	}
}

func buildTraceByIDQuery(traceID dbmodel.TraceID) esquery.Query {
	return esquery.NewTermQuery(traceIDField, string(traceID))
}

func validateQuery(p dbmodel.TraceQueryParameters) error {
	if p.StartTimeMin.IsZero() || p.StartTimeMax.IsZero() {
		return ErrStartAndEndTimeNotSet
	}
	if p.StartTimeMax.Before(p.StartTimeMin) {
		return ErrStartTimeMinGreaterThanMax
	}
	if p.DurationMin != 0 && p.DurationMax != 0 && p.DurationMin > p.DurationMax {
		return ErrDurationMinGreaterThanMax
	}
	return nil
}

func (s *SpanReader) findTraceIDsFromQuery(ctx context.Context, traceQuery dbmodel.TraceQueryParameters) ([]dbmodel.TraceID, error) {
	ctx, childSpan := s.tracer.Start(ctx, "findTraceIDs")
	defer childSpan.End()
	//  Below is the JSON body to our HTTP GET request to ElasticSearch. This function creates this.
	// {
	//      "size": 0,
	//      "query": {
	//        "bool": {
	//          "must": [
	//            { "match": { "operationName":   "op1"      }},
	//            { "match": { "process.serviceName": "service1" }},
	//            { "range":  { "startTime": { "gte": 0, "lte": 90000000000000000 }}},
	//            { "range":  { "duration": { "gte": 0, "lte": 90000000000000000 }}},
	//            { "should": [
	//                   { "nested" : {
	//                      "path" : "tags",
	//                      "query" : {
	//                          "bool" : {
	//                              "must" : [
	//                              { "match" : {"tags.key" : "tag3"} },
	//                              { "match" : {"tags.value" : "xyz"} }
	//                              ]
	//                          }}}},
	//                   { "nested" : {
	//                          "path" : "process.tags",
	//                          "query" : {
	//                              "bool" : {
	//                                  "must" : [
	//                                  { "match" : {"tags.key" : "tag3"} },
	//                                  { "match" : {"tags.value" : "xyz"} }
	//                                  ]
	//                              }}}},
	//                   { "nested" : {
	//                          "path" : "logs.fields",
	//                          "query" : {
	//                              "bool" : {
	//                                  "must" : [
	//                                  { "match" : {"tags.key" : "tag3"} },
	//                                  { "match" : {"tags.value" : "xyz"} }
	//                                  ]
	//                              }}}},
	//                   { "bool":{
	//                           "must": {
	//                               "match":{ "tags.bat":{ "query":"spook" }}
	//                           }}},
	//                   { "bool":{
	//                           "must": {
	//                               "match":{ "tag.bat":{ "query":"spook" }}
	//                           }}}
	//                ]
	//              }
	//          ]
	//        }
	//      },
	//      "aggs": { "traceIDs" : { "terms" : {"size": 100,"field": "traceID" }}}
	//  }
	aggregation := s.buildTraceIDAggregation(traceQuery.SearchDepth)
	boolQuery, err := s.buildFindTraceIDsQuery(traceQuery)
	if err != nil {
		return nil, err
	}
	jaegerIndices := s.spanRotation.ReadTargets(traceQuery.StartTimeMin, traceQuery.StartTimeMax)

	searchResult, err := s.searcher.Search(ctx, jaegerIndices, esclient.SearchRequest{
		Size:  0, // set to 0 because we don't want actual documents.
		Query: boolQuery,
		Aggregations: map[string]esquery.Aggregation{
			traceIDAggregation: aggregation,
		},
	})
	if err != nil {
		s.logger.Info("es search services failed", zap.Any("traceQuery", traceQuery), zap.Error(err))
		return nil, fmt.Errorf("search services failed: %w", err)
	}
	if searchResult.Aggregations == nil {
		return []dbmodel.TraceID{}, nil
	}
	bucket, found := searchResult.Aggregations.Terms(traceIDAggregation)
	if !found {
		return nil, ErrUnableToFindTraceIDAggregation
	}

	traceIDs := make([]dbmodel.TraceID, len(bucket.Buckets))
	for i, b := range bucket.Buckets {
		traceIDs[i] = dbmodel.TraceID(b.Key)
	}
	return traceIDs, nil
}

func (s *SpanReader) buildTraceIDAggregation(numOfTraces uint32) esquery.Aggregation {
	return esquery.NewTermsAggregation(traceIDField).
		Size(uint64(numOfTraces)).
		Order(startTimeField, esquery.Descending).
		SubAggregation(startTimeField, s.buildTraceIDSubAggregation())
}

func (*SpanReader) buildTraceIDSubAggregation() esquery.Aggregation {
	return esquery.NewMaxAggregation(startTimeField)
}

func (s *SpanReader) buildFindTraceIDsQuery(traceQuery dbmodel.TraceQueryParameters) (esquery.Query, error) {
	boolQuery := esquery.NewBoolQuery()

	// add duration query
	if traceQuery.DurationMax != 0 || traceQuery.DurationMin != 0 {
		durationQuery := s.buildDurationQuery(traceQuery.DurationMin, traceQuery.DurationMax)
		boolQuery.Must(durationQuery)
	}

	// add startTime query
	startTimeQuery := s.buildStartTimeQuery(traceQuery.StartTimeMin, traceQuery.StartTimeMax)
	boolQuery.Must(startTimeQuery)

	// add process.serviceName query
	if traceQuery.ServiceName != "" {
		serviceNameQuery := s.buildServiceNameQuery(traceQuery.ServiceName)
		boolQuery.Must(serviceNameQuery)
	}

	// add operationName query
	if traceQuery.OperationName != "" {
		operationNameQuery := s.buildOperationNameQuery(traceQuery.OperationName)
		boolQuery.Must(operationNameQuery)
	}

	for k, v := range traceQuery.Tags {
		// The error tag is only written for error spans (error=true; see
		// getTagFromStatusCode in to_dbmodel.go). A non-error span carries no error
		// tag at all, so a literal error=false tag match returns nothing. Treat
		// error=false as the complement of error=true — every non-error span — by
		// excluding error=true instead, mirroring the in-memory store (#9096).
		if k == errorTag {
			if isError, parseErr := strconv.ParseBool(v); parseErr == nil {
				if isError {
					boolQuery.Must(s.buildTagQuery(errorTag, "true"))
				} else {
					boolQuery.MustNot(s.buildTagQuery(errorTag, "true"))
				}
				continue
			}
		}
		tagQuery := s.buildTagQuery(k, v)
		boolQuery.Must(tagQuery)
	}

	// The structured filter carries the same kinds of predicate as the fields above and the
	// query service keeps the two mutually exclusive, so at most one of them contributes
	// clauses to this query.
	if traceQuery.Filter != nil {
		filterQuery, err := s.buildFilterQuery(traceQuery.Filter)
		if err != nil {
			return nil, err
		}
		boolQuery.Must(filterQuery)
	}
	return boolQuery, nil
}

func (*SpanReader) buildDurationQuery(durationMin time.Duration, durationMax time.Duration) esquery.Query {
	minDurationMicros := model.DurationAsMicroseconds(durationMin)
	maxDurationMicros := defaultMaxDuration
	if durationMax != 0 {
		maxDurationMicros = model.DurationAsMicroseconds(durationMax)
	}
	return esquery.NewRangeQuery(durationField).Gte(minDurationMicros).Lte(maxDurationMicros)
}

func (*SpanReader) buildStartTimeQuery(startTimeMin time.Time, startTimeMax time.Time) esquery.Query {
	minStartTimeMicros := model.TimeAsEpochMicroseconds(startTimeMin)
	maxStartTimeMicros := model.TimeAsEpochMicroseconds(startTimeMax)
	// startTimeMillisField is date field in ES mapping.
	// Using date field in range queries helps to skip search on unnecessary shards at Elasticsearch side.
	// https://discuss.elastic.co/t/timeline-query-on-timestamped-indices/129328/2
	return esquery.NewRangeQuery(startTimeMillisField).Gte(minStartTimeMicros / 1000).Lte(maxStartTimeMicros / 1000)
}

func (*SpanReader) buildServiceNameQuery(serviceName string) esquery.Query {
	return esquery.NewMatchQuery(serviceNameField, serviceName)
}

func (*SpanReader) buildOperationNameQuery(operationName string) esquery.Query {
	return esquery.NewMatchQuery(operationNameField, operationName)
}

func (s *SpanReader) buildTagQuery(k string, v string) esquery.Query {
	objectTagListLen := len(objectTagFieldList)
	queries := make([]esquery.Query, len(nestedTagFieldList)+objectTagListLen)
	kd := s.dotReplacer.ReplaceDot(k)
	for i := range objectTagFieldList {
		queries[i] = s.buildObjectQuery(objectTagFieldList[i], kd, v)
	}
	for i := range nestedTagFieldList {
		queries[i+objectTagListLen] = s.buildNestedQuery(nestedTagFieldList[i], k, v)
	}

	// but configuration can change over time
	return esquery.NewBoolQuery().Should(queries...)
}

func (*SpanReader) buildNestedQuery(field string, k string, v string) esquery.Query {
	keyField := fmt.Sprintf("%s.%s", field, tagKeyField)
	valueField := fmt.Sprintf("%s.%s", field, tagValueField)
	keyQuery := esquery.NewMatchQuery(keyField, k)
	valueQuery := esquery.NewRegexpQuery(valueField, v).Flags("NONE")
	tagBoolQuery := esquery.NewBoolQuery().Must(keyQuery, valueQuery)
	return esquery.NewNestedQuery(field, tagBoolQuery)
}

func (*SpanReader) buildObjectQuery(field string, k string, v string) esquery.Query {
	keyField := fmt.Sprintf("%s.%s", field, k)
	keyQuery := esquery.NewRegexpQuery(keyField, v).Flags("NONE")
	return esquery.NewBoolQuery().Must(keyQuery)
}

func (s *SpanReader) mergeAllNestedAndElevatedTagsOfSpan(span *dbmodel.Span) {
	processTags := s.mergeNestedAndElevatedTags(span.Process.Tags, span.Process.Tag)
	span.Process.Tags = processTags
	spanTags := s.mergeNestedAndElevatedTags(span.Tags, span.Tag)
	span.Tags = spanTags
}

func (s *SpanReader) mergeNestedAndElevatedTags(nestedTags []dbmodel.KeyValue, elevatedTags map[string]any) []dbmodel.KeyValue {
	mergedTags := make([]dbmodel.KeyValue, 0, len(nestedTags)+len(elevatedTags))
	mergedTags = append(mergedTags, nestedTags...)
	for k, v := range elevatedTags {
		kv := s.convertTagField(k, v)
		mergedTags = append(mergedTags, kv)
		delete(elevatedTags, k)
	}
	return mergedTags
}

func (s *SpanReader) convertTagField(k string, v any) dbmodel.KeyValue {
	dKey := s.dotReplacer.ReplaceDotReplacement(k)
	kv := dbmodel.KeyValue{
		Key:   dKey,
		Value: v,
	}
	switch val := v.(type) {
	case int64:
		kv.Type = dbmodel.Int64Type
	case float64:
		kv.Type = dbmodel.Float64Type
	case bool:
		kv.Type = dbmodel.BoolType
	case string:
		kv.Type = dbmodel.StringType
	// the binary is never returned, ES returns it as string with base64 encoding
	case []byte:
		kv.Type = dbmodel.BinaryType
	// in spans are decoded using json.UseNumber() to preserve the type
	// however note that float(1) will be parsed as int as ES does not store decimal point
	case json.Number:
		n, err := val.Int64()
		if err == nil {
			kv.Value = n
			kv.Type = dbmodel.Int64Type
		} else {
			f, err := val.Float64()
			if err != nil {
				return dbmodel.KeyValue{
					Key:   dKey,
					Value: fmt.Sprintf("invalid tag type in %+v: %s", v, err.Error()),
					Type:  dbmodel.StringType,
				}
			}
			kv.Value = f
			kv.Type = dbmodel.Float64Type
		}
	default:
		return dbmodel.KeyValue{
			Key:   dKey,
			Value: fmt.Sprintf("invalid tag type in %+v", v),
			Type:  dbmodel.StringType,
		}
	}
	return kv
}

func logErrorToSpan(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}
