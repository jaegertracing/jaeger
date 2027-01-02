// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"fmt"
	"strings"
	"time"

	"github.com/gogo/protobuf/types"

	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
)

// Translator converts raw Elasticsearch aggregation results into Jaeger's metrics domain model
// (metrics.MetricFamily). It uses a configurable function to extract values from buckets,
// ensuring flexibility across different metric types (e.g., latencies, call rates).
type Translator struct {
	bucketsToPointsFunc func(buckets []esclient.HistogramBucket) []*Pair
}

func NewTranslator(bucketsToPointsFunc func(buckets []esclient.HistogramBucket) []*Pair) Translator {
	return Translator{
		bucketsToPointsFunc: bucketsToPointsFunc,
	}
}

// ToDomainMetricsFamily converts Elasticsearch aggregations to Jaeger's MetricFamily.
func (t *Translator) ToDomainMetricsFamily(m MetricsQueryParams, result *esclient.SearchResponse) (*metrics.MetricFamily, error) {
	domainMetrics, err := t.toDomainMetrics(m, result)
	if err != nil {
		return nil, fmt.Errorf("failed to convert aggregations to metrics: %w", err)
	}

	if m.GroupByOperation {
		m.metricName = strings.Replace(m.metricName, "service", "service_operation", 1)
		m.metricDesc += " & operation"
	}

	return &metrics.MetricFamily{
		Name:    m.metricName,
		Type:    metrics.MetricType_GAUGE,
		Help:    m.metricDesc,
		Metrics: domainMetrics,
	}, nil
}

// toDomainMetrics converts Elasticsearch aggregations to Jaeger metrics.
func (t *Translator) toDomainMetrics(m MetricsQueryParams, result *esclient.SearchResponse) ([]*metrics.Metric, error) {
	if len(m.ServiceNames) <= 1 {
		return t.serviceMetrics(result.Aggregations, aggName, buildServiceLabels(m.ServiceNames), m.GroupByOperation)
	}

	services, found := result.Aggregations.Terms(aggName)
	if !found {
		return nil, fmt.Errorf("%s aggregation not found", aggName)
	}

	var series []*metrics.Metric
	for _, service := range services.Buckets {
		labels := buildServiceLabels([]string{service.Key})
		data, err := t.serviceMetrics(service.Aggregations, serviceMetricsAggName, labels, m.GroupByOperation)
		if err != nil {
			return nil, fmt.Errorf("service %q: %w", service.Key, err)
		}
		series = append(series, data...)
	}
	return series, nil
}

func (t *Translator) serviceMetrics(aggs esclient.Aggregations, name string, labels []*metrics.Label, groupByOperation bool) ([]*metrics.Metric, error) {
	if !groupByOperation {
		histogram, found := aggs.DateHistogram(name)
		if !found {
			return nil, fmt.Errorf("%s aggregation not found", name)
		}
		return []*metrics.Metric{
			{
				Labels:       labels,
				MetricPoints: toDomainMetricPoints(t.bucketsToPointsFunc(histogram.Buckets)),
			},
		}, nil
	}

	agg, found := aggs.Terms(name)
	if !found {
		return nil, fmt.Errorf("%s aggregation not found", name)
	}

	var metricsData []*metrics.Metric
	for _, bucket := range agg.Buckets {
		metric, err := t.processOperationBucket(bucket, labels)
		if err != nil {
			return nil, fmt.Errorf("failed to process bucket: %w", err)
		}
		metricsData = append(metricsData, metric)
	}

	return metricsData, nil
}

func buildServiceLabels(serviceNames []string) []*metrics.Label {
	labels := make([]*metrics.Label, len(serviceNames))
	for i, name := range serviceNames {
		labels[i] = &metrics.Label{Name: "service_name", Value: name}
	}
	return labels
}

func (t *Translator) processOperationBucket(bucket esclient.AggregationBucket, baseLabels []*metrics.Label) (*metrics.Metric, error) {
	key := bucket.Key

	// Extract nested date_histogram buckets
	dateHistAgg, found := bucket.DateHistogram(dateHistAggName)
	if !found {
		return nil, fmt.Errorf("date_histogram aggregation not found in bucket %q", key)
	}

	// Combine base labels with operation label
	labels := append(baseLabels, toDomainLabels(key)...)

	return &metrics.Metric{
		Labels:       labels,
		MetricPoints: toDomainMetricPoints(t.bucketsToPointsFunc(dateHistAgg.Buckets)),
	}, nil
}

// toDomainLabels converts the bucket key to Jaeger metric labels.
func toDomainLabels(key string) []*metrics.Label {
	return []*metrics.Label{
		{
			Name:  "operation",
			Value: key,
		},
	}
}

// toDomainMetricPoints converts Elasticsearch buckets to Jaeger metric points.
func toDomainMetricPoints(rawResult []*Pair) []*metrics.MetricPoint {
	metricPoints := make([]*metrics.MetricPoint, 0, len(rawResult))
	for _, pair := range rawResult {
		mp := toDomainMetricPoint(pair)
		if mp != nil {
			metricPoints = append(metricPoints, mp)
		}
	}

	return metricPoints
}

// toDomainMetricPoint converts a single Pair to a Jaeger metric point.
func toDomainMetricPoint(pair *Pair) *metrics.MetricPoint {
	timestamp := toDomainTimestamp(pair.TimeStamp)
	if timestamp == nil {
		return nil
	}

	return &metrics.MetricPoint{
		Value:     toDomainMetricPointValue(pair.Value),
		Timestamp: timestamp,
	}
}

// toDomainTimestamp converts milliseconds since epoch to protobuf Timestamp.
func toDomainTimestamp(millis int64) *types.Timestamp {
	timestamp := time.Unix(0, millis*int64(time.Millisecond))
	protoTimestamp, _ := types.TimestampProto(timestamp)
	return protoTimestamp
}

// toDomainMetricPointValue converts a float64 value to Jaeger's gauge metric point.
func toDomainMetricPointValue(value float64) *metrics.MetricPoint_GaugeValue {
	return &metrics.MetricPoint_GaugeValue{
		GaugeValue: &metrics.GaugeValue{
			Value: &metrics.GaugeValue_DoubleValue{DoubleValue: value},
		},
	}
}
