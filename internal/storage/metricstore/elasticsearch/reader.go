// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"errors"
	"fmt"
	"math"

	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	esquery "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
)

// MetricsReader orchestrates metrics queries by:
// 1. Calculating time ranges from query parameters.
// 2. Delegating query construction and execution to Query.
// 3. Using Translator to convert raw results to the domain model.
// 4. Applying metric-specific processing to get desired metrics.
type MetricsReader struct {
	queryLogger  *QueryLogger
	queryBuilder *QueryBuilder
}

// TimeRange represents a time range for metrics queries.
type TimeRange struct {
	startTimeMillis int64
	endTimeMillis   int64
	// extendedStartTimeMillis is an extended start time used for lookback periods
	// in rate calculations where data prior to startTimeMillis is needed to compute
	// metrics accurately within the primary time range.
	extendedStartTimeMillis int64
}

// MetricsQueryParams contains parameters for Elasticsearch metrics queries.
type MetricsQueryParams struct {
	metricstore.BaseQueryParameters
	metricName string
	metricDesc string
	boolQuery  *esquery.BoolQuery
	aggQuery   esquery.Aggregation
}

// Pair represents a timestamp-value pair for metrics.
type Pair struct {
	TimeStamp int64
	Value     float64
}

// NewMetricsReader initializes a new MetricsReader.
func NewMetricsReader(searcher esclient.Searcher, cfg config.Configuration, logger *zap.Logger, tracer trace.TracerProvider, spanRotation indices.Rotation) *MetricsReader {
	tr := tracer.Tracer("elasticsearch-metricstore")
	return &MetricsReader{
		queryLogger:  NewQueryLogger(logger, tr),
		queryBuilder: NewQueryBuilder(searcher, cfg, spanRotation),
	}
}

// GetLatencies retrieves latency metrics
func (r MetricsReader) GetLatencies(ctx context.Context, params *metricstore.LatenciesQueryParameters) (*metrics.MetricFamily, error) {
	if len(params.Filters) > 0 {
		return nil, fmt.Errorf("dimension filtering: %w", errors.ErrUnsupported)
	}
	timeRange, err := calculateTimeRange(&params.BaseQueryParameters)
	if err != nil {
		return nil, err
	}

	metricsParams := MetricsQueryParams{
		BaseQueryParameters: params.BaseQueryParameters,
		metricName:          "service_latencies",
		metricDesc:          fmt.Sprintf("%.2fth quantile latency, grouped by service", params.Quantile),
		boolQuery:           r.queryBuilder.BuildBoolQuery(params.BaseQueryParameters, timeRange),
		aggQuery:            r.queryBuilder.BuildLatenciesAggQuery(params, timeRange),
	}

	searchResult, err := r.executeSearch(ctx, metricsParams, timeRange)
	if err != nil {
		return nil, err
	}

	translator := NewTranslator(func(
		buckets []esclient.HistogramBucket,
	) []*Pair {
		return bucketsToLatencies(buckets, params.Quantile*100)
	})
	rawMetricFamily, err := translator.ToDomainMetricsFamily(metricsParams, searchResult)
	if err != nil {
		return nil, err
	}

	// Process the raw aggregation value to calculate latencies (ms)
	return ScaleAndRoundLatencies(rawMetricFamily), nil
}

// GetCallRates retrieves call rate metrics
func (r MetricsReader) GetCallRates(ctx context.Context, params *metricstore.CallRateQueryParameters) (*metrics.MetricFamily, error) {
	if len(params.Filters) > 0 {
		return nil, fmt.Errorf("dimension filtering: %w", errors.ErrUnsupported)
	}
	timeRange, err := calculateRateTimeRange(&params.BaseQueryParameters)
	if err != nil {
		return nil, err
	}

	metricsParams := MetricsQueryParams{
		BaseQueryParameters: params.BaseQueryParameters,
		metricName:          "service_call_rate",
		metricDesc:          "calls/sec, grouped by service",
		boolQuery:           r.queryBuilder.BuildBoolQuery(params.BaseQueryParameters, timeRange),
		aggQuery:            r.queryBuilder.BuildCallRateAggQuery(params.BaseQueryParameters, timeRange),
	}

	searchResult, err := r.executeSearch(ctx, metricsParams, timeRange)
	if err != nil {
		return nil, err
	}
	// Convert search results into raw metric family using translator
	translator := NewTranslator(bucketsToCallRate)
	rawMetricFamily, err := translator.ToDomainMetricsFamily(metricsParams, searchResult)
	if err != nil {
		return nil, err
	}

	return CalculateCallRates(rawMetricFamily, params.BaseQueryParameters, timeRange), nil
}

// GetErrorRates retrieves error rate metrics
func (r MetricsReader) GetErrorRates(ctx context.Context, params *metricstore.ErrorRateQueryParameters) (*metrics.MetricFamily, error) {
	if len(params.Filters) > 0 {
		return nil, fmt.Errorf("dimension filtering: %w", errors.ErrUnsupported)
	}
	timeRange, err := calculateRateTimeRange(&params.BaseQueryParameters)
	if err != nil {
		return nil, err
	}

	metricsParams := MetricsQueryParams{
		BaseQueryParameters: params.BaseQueryParameters,
		metricName:          "service_error_rate",
		metricDesc:          "error rate, computed as a fraction of errors/sec over calls/sec, grouped by service",
		boolQuery:           r.queryBuilder.BuildErrorBoolQuery(params.BaseQueryParameters, timeRange),
		aggQuery:            r.queryBuilder.BuildCallRateAggQuery(params.BaseQueryParameters, timeRange), // Use the same aggQuery as GetCallRates
	}

	searchResult, err := r.executeSearch(ctx, metricsParams, timeRange)
	if err != nil {
		return nil, err
	}
	// Convert search results into raw metric family using translator
	translator := NewTranslator(bucketsToCallRate)
	rawErrorsMetrics, err := translator.ToDomainMetricsFamily(metricsParams, searchResult)
	if err != nil {
		return nil, err
	}

	callRateMetrics, err := r.GetCallRates(ctx, &metricstore.CallRateQueryParameters{BaseQueryParameters: params.BaseQueryParameters})
	if err != nil {
		return nil, err
	}

	return CalculateErrorRates(rawErrorsMetrics, callRateMetrics, params.BaseQueryParameters, timeRange), nil
}

// GetDimensions returns the set of pre-configured filterable dimensions.
// TODO(#7433): the Elasticsearch metricstore does not yet support dimension
// filtering. Returning an empty slice tells the UI to hide the dropdowns.
func (MetricsReader) GetDimensions(context.Context) ([]metricstore.Dimension, error) {
	return nil, nil
}

// bucketsToPoints is a helper function for getting points value from ES AGG bucket
func bucketsToPoints(buckets []esclient.HistogramBucket, valueExtractor func(esclient.HistogramBucket) float64) []*Pair {
	var points []*Pair

	for _, bucket := range buckets {
		var value float64
		// If there is no data (doc_count = 0), we return NaN()
		if bucket.DocCount == 0 {
			value = math.NaN()
		} else {
			// Else extract the value and return it
			value = valueExtractor(bucket)
		}

		points = append(points, &Pair{
			TimeStamp: bucket.Key,
			Value:     value,
		})
	}
	return points
}

// bucketsToCallRate converts cumulative-sum buckets to points. The
// cumulative aggregation is unchanged on an empty bucket (no new
// documents in that minute), so an empty bucket after data has started
// carries the last cumulative value forward instead of NaN (#10657);
// replacing it with NaN made error bursts vanish from the rolling rate
// as soon as one error-free minute passed. A leading empty bucket, for
// which no cumulative value exists yet, stays NaN.
func bucketsToCallRate(buckets []esclient.HistogramBucket) []*Pair {
	var points []*Pair
	var lastValue float64
	hasLast := false
	for _, bucket := range buckets {
		var value float64
		if bucket.DocCount == 0 {
			if hasLast {
				value = lastValue
			} else {
				value = math.NaN()
			}
		} else if aggValue, ok := bucket.Metric(culmuAggName); !ok || aggValue == nil {
			value = math.NaN()
		} else {
			value = *aggValue
			lastValue = *aggValue
			hasLast = true
		}
		points = append(points, &Pair{
			TimeStamp: bucket.Key,
			Value:     value,
		})
	}
	return points
}

func bucketsToLatencies(buckets []esclient.HistogramBucket, percentileValue float64) []*Pair {
	valueExtractor := func(bucket esclient.HistogramBucket) float64 {
		percentiles, ok := bucket.Percentiles(percentilesAggName)
		if !ok {
			return math.NaN()
		}
		percentileKey := fmt.Sprintf("%.1f", percentileValue)
		aggMapValue, ok := percentiles.Values[percentileKey]
		if !ok {
			return math.NaN()
		}
		return aggMapValue
	}
	return bucketsToPoints(buckets, valueExtractor)
}

// executeSearch performs the Elasticsearch search.
func (r MetricsReader) executeSearch(ctx context.Context, p MetricsQueryParams, timeRange TimeRange) (*esclient.SearchResponse, error) {
	span := r.queryLogger.TraceQuery(ctx, p.metricName)
	defer span.End()

	searchResult, err := r.queryBuilder.Execute(ctx, p.boolQuery, p.aggQuery, timeRange)
	if err != nil {
		err = fmt.Errorf("failed executing metrics query: %w", err)
		r.queryLogger.LogErrorToSpan(span, err)
		return nil, err
	}

	r.queryLogger.LogAndTraceResult(span, searchResult)

	// Return raw search result
	return searchResult, nil
}

func calculateTimeRange(params *metricstore.BaseQueryParameters) (TimeRange, error) {
	if params == nil || params.EndTime == nil || params.Lookback == nil {
		return TimeRange{}, errors.New("invalid parameters: EndTime and Lookback are required")
	}
	endTime := *params.EndTime
	startTime := endTime.Add(-*params.Lookback)

	return TimeRange{
		startTimeMillis:         startTime.UnixMilli(),
		endTimeMillis:           endTime.UnixMilli(),
		extendedStartTimeMillis: startTime.UnixMilli(),
	}, nil
}

func calculateRateTimeRange(params *metricstore.BaseQueryParameters) (TimeRange, error) {
	timeRange, err := calculateTimeRange(params)
	if err != nil {
		return TimeRange{}, err
	}
	if params.RatePer == nil {
		return TimeRange{}, errors.New("invalid parameters: RatePer is required")
	}
	timeRange.extendedStartTimeMillis -= params.RatePer.Milliseconds()
	return timeRange, nil
}
