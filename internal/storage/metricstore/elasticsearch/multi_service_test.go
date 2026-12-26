// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	esclientmocks "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
)

func TestMultiServiceAggregation(t *testing.T) {
	qb := setupTestQB()
	var services, buckets []string
	var want []measurement
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("service-%d", i)
		services = append(services, name)
		buckets = append(buckets, serviceBucket(name, "", latencyBucket(i*1000)))
		want = append(want, measurement{name, "", float64(i)})
	}

	params := multiServiceParams(services, false)
	latencies := &metricstore.LatenciesQueryParameters{BaseQueryParameters: params, Quantile: 0.95}
	src, err := qb.BuildLatenciesAggQuery(latencies, commonTimeRange).Source()
	require.NoError(t, err)
	latencies.ServiceNames = services[:1]
	single, err := qb.BuildLatenciesAggQuery(latencies, commonTimeRange).Source()
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"terms":        map[string]any{"field": "process.serviceName", "size": uint64(len(services))},
		"aggregations": map[string]any{"service_metrics": single},
	}, src)

	latencies.ServiceNames = services
	reader := multiServiceReader(t, serviceResponse(buckets...))
	got, err := reader.GetLatencies(t.Context(), latencies)
	require.NoError(t, err)
	checkMeasurements(t, got, want...)
}

func TestMultiServiceLatencies(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%t", grouped), func(t *testing.T) {
			driverOp, frontendOp := "", ""
			if grouped {
				driverOp, frontendOp = "dispatch", "render"
			}
			reader := multiServiceReader(t, serviceResponse(
				serviceBucket("frontend", frontendOp, latencyBucket(90000)),
				serviceBucket("driver", driverOp, latencyBucket(10000)),
			))
			got, err := reader.GetLatencies(t.Context(), &metricstore.LatenciesQueryParameters{
				BaseQueryParameters: multiServiceParams([]string{"driver", "frontend", "absent"}, grouped),
				Quantile:            0.95,
			})
			require.NoError(t, err)
			checkMeasurements(t, got, measurement{"driver", driverOp, 10}, measurement{"frontend", frontendOp, 90})
		})
	}
}

func TestMultiServiceRates(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%t", grouped), func(t *testing.T) {
			op := ""
			if grouped {
				op = "GET /checkout"
			}
			params := multiServiceParams([]string{"a", "b", "healthy"}, grouped)
			calls := serviceResponse(
				serviceBucket("a", op, countBuckets(8)),
				serviceBucket("b", op, countBuckets(4)),
				serviceBucket("healthy", op, countBuckets(2)),
			)
			// The error search orders services differently and omits the healthy service.
			failures := serviceResponse(
				serviceBucket("b", op, countBuckets(3)),
				serviceBucket("a", op, countBuckets(2)),
			)
			reader := multiServiceReader(t, calls, failures, calls)
			rates, err := reader.GetCallRates(t.Context(), &metricstore.CallRateQueryParameters{BaseQueryParameters: params})
			require.NoError(t, err)
			checkMeasurements(t, rates, measurement{"a", op, 8}, measurement{"b", op, 4}, measurement{"healthy", op, 2})

			fractions, err := reader.GetErrorRates(t.Context(), &metricstore.ErrorRateQueryParameters{BaseQueryParameters: params})
			require.NoError(t, err)
			checkMeasurements(t, fractions, measurement{"a", op, 0.25}, measurement{"b", op, 0.75}, measurement{"healthy", op, 0})
		})
	}
}

func TestMultiServiceErrorRatesWithLabelDelimiters(t *testing.T) {
	// Joining unquoted labels makes both series look like
	// operation=GET /x,service_name=a,service_name=b.
	const (
		service   = "a,service_name=b"
		operation = "GET /x,service_name=a"
	)
	params := multiServiceParams([]string{"b", service}, true)
	failures := serviceResponse(
		serviceBucket("b", operation, countBuckets(2)),
		serviceBucket(service, "GET /x", countBuckets(3)),
	)
	calls := serviceResponse(
		serviceBucket(service, "GET /x", countBuckets(4)),
		serviceBucket("b", operation, countBuckets(8)),
	)
	reader := multiServiceReader(t, failures, calls)
	got, err := reader.GetErrorRates(t.Context(), &metricstore.ErrorRateQueryParameters{BaseQueryParameters: params})
	require.NoError(t, err)
	checkMeasurements(t, got, measurement{"b", operation, 0.25}, measurement{service, "GET /x", 0.75})
}

func TestMultiServiceBuckets(t *testing.T) {
	tr := mockTranslator()
	params := mockMetricsQueryParams([]string{"a", "b"}, false)
	got, err := tr.toDomainMetrics(params, serviceResponse())
	require.NoError(t, err)
	require.Empty(t, got)

	_, err = tr.toDomainMetrics(params, &esclient.SearchResponse{})
	require.ErrorContains(t, err, "results_buckets aggregation not found")
	_, err = tr.toDomainMetrics(params, serviceResponse(`{"key":"a"}`))
	require.ErrorContains(t, err, `service "a": service_metrics aggregation not found`)
}

func multiServiceParams(services []string, grouped bool) metricstore.BaseQueryParameters {
	return metricstore.BaseQueryParameters{
		ServiceNames:     services,
		GroupByOperation: grouped,
		EndTime:          new(time.UnixMilli(1999)),
		Lookback:         new(time.Second),
		Step:             new(time.Second),
		RatePer:          new(time.Second),
	}
}

func multiServiceReader(t *testing.T, responses ...*esclient.SearchResponse) *MetricsReader {
	t.Helper()
	searcher := esclientmocks.NewSearcher(t)
	for _, response := range responses {
		searcher.EXPECT().Search(mock.Anything, mock.Anything, mock.Anything).Return(response, nil).Once()
	}
	return NewMetricsReader(searcher, config.Configuration{}, zap.NewNop(), noop.NewTracerProvider(), testSpanRotation())
}

func serviceResponse(buckets ...string) *esclient.SearchResponse {
	return &esclient.SearchResponse{Aggregations: esclient.Aggregations{
		"results_buckets": json.RawMessage(`{"buckets":[` + strings.Join(buckets, ",") + `]}`),
	}}
}

func serviceBucket(service, operation, histogram string) string {
	if operation != "" {
		histogram = fmt.Sprintf(`{"buckets":[{"key":%q,"date_histogram":%s}]}`, operation, histogram)
	}
	return fmt.Sprintf(`{"key":%q,"service_metrics":%s}`, service, histogram)
}

func latencyBucket(micros int) string {
	return fmt.Sprintf(`{"buckets":[{"key":1000,"doc_count":1,"percentiles_of_bucket":{"values":{"95.0":%d}}}]}`, micros)
}

func countBuckets(count int) string {
	return fmt.Sprintf(`{"buckets":[
		{"key":0,"doc_count":1,"cumulative_requests":{"value":1}},
		{"key":1000,"doc_count":%d,"cumulative_requests":{"value":%d}}
	]}`, count, count+1)
}

type measurement struct {
	service, operation string
	value              float64
}

func checkMeasurements(t *testing.T, family *metrics.MetricFamily, want ...measurement) {
	t.Helper()
	var got []measurement
	for _, metric := range family.Metrics {
		labels := make(map[string]string)
		for _, label := range metric.Labels {
			require.NotContains(t, labels, label.Name)
			labels[label.Name] = label.Value
		}
		require.Contains(t, labels, "service_name")
		require.Len(t, metric.MetricPoints, 1)
		point := metric.MetricPoints[0]
		require.Equal(t, mustTimestampProto(time.Unix(1, 0)), point.Timestamp)
		got = append(got, measurement{labels["service_name"], labels["operation"], point.GetGaugeValue().GetDoubleValue()})
	}
	require.ElementsMatch(t, want, got)
}
