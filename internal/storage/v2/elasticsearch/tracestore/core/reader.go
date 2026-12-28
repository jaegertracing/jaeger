// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"time"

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
//     stands for now, so a lookup with a zero time range uses [now-maxSpanAge, now].
//     - Periodic indices: maxSpanAge should match data retention (e.g., 7d). ReadTargets generates
//       only existing indices within that window.
//     - Alias indices: a single alias covers all data. The factory overrides maxSpanAge to
//       DawnOfTimeSpanAge (50 years) so the time-range filter doesn't exclude old traces.
//
// multiRead loads the traces for GetTraces and for FindTraces. For FindTraces every trace has
// one time range, the user's search window. For GetTraces the caller may list the same trace
// ID more than once, each entry with its own time range. The trace then has all of those time
// ranges, and multiRead loads a span that starts in any of them.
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

// buildTraceReadRequest builds the per-trace search body multiRead pages through:
// the trace's query, ordered by (startTime, spanID) ascending, with track_total_hits
// so the loop knows when a trace is fully fetched. The first page passes a nil
// cursor and omits search_after — the startTime range filter already bounds the
// lower end; follow-up pages pass the previous page's last (startTime, spanID) to
// resume. See traceReadCursor for why the spanID tie-breaker is required.
// The search returns at most size spans.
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
// as multiRead does. See timeRangeDesign above for the time range of a lookup.
func (s *SpanReader) GetTraces(ctx context.Context, lookups []TraceLookup) iter.Seq2[[]dbmodel.Span, error] {
	return func(yield func([]dbmodel.Span, error) bool) {
		ctx, span := s.tracer.Start(ctx, "GetTrace")
		defer span.End()
		s.multiRead(ctx, s.groupLookupsByTraceID(lookups, time.Now()))(yield)
	}
}

// groupLookupsByTraceID returns one traceTimeRanges for each trace ID. A caller that
// knows a trace was active in several periods lists its ID once for each period. The
// traceTimeRanges of the ID holds all of those time ranges, so that one search loads
// the trace and it is yielded once. Time ranges that overlap are left as they are,
// because the search returns a span once however many of its ranges the span starts in.
func (s *SpanReader) groupLookupsByTraceID(lookups []TraceLookup, now time.Time) []traceTimeRanges {
	groups := make([]traceTimeRanges, 0, len(lookups))
	groupIndexByTraceID := make(map[dbmodel.TraceID]int, len(lookups))
	for _, lookup := range lookups {
		groupIndex, ok := groupIndexByTraceID[lookup.TraceID]
		if !ok {
			groupIndex = len(groups)
			groupIndexByTraceID[lookup.TraceID] = groupIndex
			groups = append(groups, traceTimeRanges{traceID: lookup.TraceID})
		}
		timeRange := lookup.TimeRange
		if timeRange.Start.IsZero() {
			timeRange.Start = now.Add(-s.maxSpanAge)
		}
		if timeRange.End.IsZero() {
			timeRange.End = now
		}
		groups[groupIndex].timeRanges = append(groups[groupIndex].timeRanges, timeRange)
	}
	return groups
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
		foundTraces := make([]traceTimeRanges, len(uniqueTraceIDs))
		for i, traceID := range uniqueTraceIDs {
			foundTraces[i] = traceTimeRanges{
				traceID: traceID,
				timeRanges: []TimeRange{
					{
						Start: traceQuery.StartTimeMin,
						End:   traceQuery.StartTimeMax,
					},
				},
			}
		}
		s.multiRead(ctx, foundTraces)(yield)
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
	query := esquery.NewRangeQuery(durationField).Gte(model.DurationAsMicroseconds(durationMin))
	if durationMax != 0 {
		query.Lte(model.DurationAsMicroseconds(durationMax))
	}
	return query
}

func (*SpanReader) buildStartTimeQuery(startTimeMin time.Time, startTimeMax time.Time) esquery.Query {
	// startTimeMillisField is date field in ES mapping.
	// Using date field in range queries helps to skip search on unnecessary shards at Elasticsearch side.
	// https://discuss.elastic.co/t/timeline-query-on-timestamped-indices/129328/2
	return buildStartTimeMillisQuery(startTimeMin).Lt(ceilEpochMilliseconds(startTimeMax))
}

func (*SpanReader) buildInclusiveStartTimeQuery(startTimeMin time.Time, startTimeMax time.Time) esquery.Query {
	return buildStartTimeMillisQuery(startTimeMin).Lte(model.TimeAsEpochMicroseconds(startTimeMax) / 1000)
}

func buildStartTimeMillisQuery(startTimeMin time.Time) *esquery.RangeQuery {
	minStartTimeMicros := model.TimeAsEpochMicroseconds(startTimeMin)
	return esquery.NewRangeQuery(startTimeMillisField).Gte(minStartTimeMicros / 1000)
}

func ceilEpochMicroseconds(t time.Time) uint64 {
	micros := model.TimeAsEpochMicroseconds(t)
	if t.Nanosecond()%int(time.Microsecond) != 0 {
		micros++
	}
	return micros
}

func ceilEpochMilliseconds(t time.Time) uint64 {
	millis := model.TimeAsEpochMicroseconds(t) / 1000
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		millis++
	}
	return millis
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
