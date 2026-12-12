// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/snapshottest"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
)

var mockCallRateQuery = `{
  "query": {
    "bool": {
      "filter": [
        {"terms": {"process.serviceName": ["driver"]}},
        {"terms": {"tag.span@kind": ["server"]}},
        {"range": {
          "startTimeMillis": {
            "gte": 1749894300000,
            "lte": 1749894960000,
            "format": "epoch_millis"
          }
        }}
      ]
    }
  },
  "size": 0,
  "aggregations": {
    "results_buckets": {
      "date_histogram": {
        "field": "startTimeMillis",
        "fixed_interval": "60000ms",
        "min_doc_count": 0,
        "extended_bounds": {
          "min": 1749894900000,
          "max": 1749894960000
        }
      },
      "aggregations": {
        "cumulative_requests": {
          "cumulative_sum": {
            "buckets_path": "_count"}}}}}}
`

var mockLatencyQuery = `
{
  "size": 0,
  "query": {
    "bool": {
      "filter": [
		{"terms": {"process.serviceName": ["driver"]}},
        {"terms": {"tag.span@kind": ["server"]}},
        {"range": {
            "startTimeMillis": {
				"gte": 1749894300000,
				"lte": 1749894960000,
				"format": "epoch_millis"
			}}}]}},
  "aggs": {
    "requests_per_bucket": {
      "date_histogram": {
        "extended_bounds": {
          "min": 1749894900000,
          "max": 1749894960000
        },
        "field": "startTimeMillis",
        "fixed_interval": "60000ms",
        "min_doc_count": 0
      },
      "aggs": {
        "percentiles_of_bucket": {
          "percentiles": {
            "field": "duration",
            "percents": [95]}}}}}}
`

var mockErrorRateQuery = `{
  "query": {
    "bool": {
      "filter": [
        {"terms": {"process.serviceName": ["driver"]}},
        {"terms": {"tag.span@kind": ["server"]}},
		{"term": {"tag.error": true}},
        {"range": {
          "startTimeMillis": {
            "gte": 1749894300000,
            "lte": 1749894960000,
            "format": "epoch_millis"
          }
        }}
      ]
    }
  },
  "size": 0,
  "aggregations": {
    "results_buckets": {
      "date_histogram": {
        "field": "startTimeMillis",
        "fixed_interval": "60000ms",
        "min_doc_count": 0,
        "extended_bounds": {
          "min": 1749894900000,
          "max": 1749894960000
        }
      },
      "aggregations": {
        "cumulative_requests": {
          "cumulative_sum": {
            "buckets_path": "_count"}}}}}}
`

const (
	mockEsValidResponse           = "testdata/output_valid_es.json"
	mockCallRateResponse          = "testdata/output_call_rate.json"
	mockCallRateOperationResponse = "testdata/output_call_rate_operation.json"
	mockEmptyResponse             = "testdata/output_empty.json"
	mockErrorResponse             = "testdata/output_error_es.json"
	mockLatencyResponse           = "testdata/output_latencies.json" // simple case
	mockLatencyOperationResponse  = "testdata/output_latencies_operation.json"
	mockErrorRateResponse         = "testdata/output_errors_rate.json"
	mockErrRateOperationResponse  = "testdata/output_errors_rate_operation.json"
)

type metricsTestCase struct {
	name         string
	serviceNames []string
	spanKinds    []string
	groupByOp    bool
	query        string // Elasticsearch query to validate
	responseFile string
	wantName     string
	wantDesc     string
	wantLabels   []map[string]string
	wantPoints   [][]struct {
		TimestampSec int64
		Value        float64
	}
	wantErr string
}

func tracerProvider(t *testing.T) (trace.TracerProvider, *tracetest.InMemoryExporter) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSyncer(exporter),
	)
	t.Cleanup(func() {
		require.NoError(t, tp.ForceFlush(context.Background()))
		require.NoError(t, tp.Shutdown(context.Background()))
	})
	return tp, exporter
}

func clientProvider(t *testing.T, c *config.Configuration, logger *zap.Logger) esclient.Searcher {
	client, err := esclient.NewClient(context.Background(), c, logger, nil)
	require.NoError(t, err)
	return esclient.SearchClient{Client: client}
}

func assertMetricFamily(t *testing.T, got *metrics.MetricFamily, m metricsTestCase) {
	if got == nil {
		t.Fatal("Expected non-nil MetricFamily")
	}
	assert.Equal(t, m.wantName, got.Name, "Metric name mismatch")
	assert.Equal(t, m.wantDesc, got.Help, "Metric description mismatch")
	assert.Equal(t, metrics.MetricType_GAUGE, got.Type, "Metric type mismatch")

	for i, metric := range got.Metrics {
		currWantLabels := m.wantLabels[i]
		gotLabels := make(map[string]string)
		for _, label := range metric.Labels {
			gotLabels[label.Name] = label.Value
		}
		assert.Equal(t, currWantLabels, gotLabels, "Labels mismatch")

		if len(m.wantPoints) == 0 {
			return
		}
		currWantPoints := m.wantPoints[i]

		if len(currWantPoints) == 0 {
			assert.Empty(t, metric.MetricPoints, "Expected no metric points")
			return
		}

		assert.Len(t, metric.MetricPoints, len(currWantPoints), "Metric points count mismatch")
		for j, point := range metric.MetricPoints {
			assert.Equal(t, currWantPoints[j].TimestampSec, point.Timestamp.GetSeconds(), "Timestamp mismatch for point %d", j)
			actualValue := point.Value.(*metrics.MetricPoint_GaugeValue).GaugeValue.GetDoubleValue()
			assert.InDelta(t, currWantPoints[j].Value, actualValue, 0.01, "Value mismatch for point %d", j)
		}
	}
}

func TestScaleToMillisAndRound_EmptyWindow(t *testing.T) {
	var window []*metrics.MetricPoint
	result := scaleToMillisAndRound(nil, window)
	assert.True(t, math.IsNaN(result))
}

func TestFiltersUnsupported(t *testing.T) {
	// A reader without a searcher must reject filters before touching storage.
	r := MetricsReader{}
	end, lookback, step, rate := time.Now(), time.Hour, time.Minute, time.Minute
	params := metricstore.BaseQueryParameters{
		ServiceNames: []string{"frontend"},
		EndTime:      &end,
		Lookback:     &lookback,
		Step:         &step,
		RatePer:      &rate,
		Filters:      map[string]string{"deployment.environment": "prod"},
	}
	for name, query := range map[string]func() (*metrics.MetricFamily, error){
		"latencies": func() (*metrics.MetricFamily, error) {
			return r.GetLatencies(t.Context(), &metricstore.LatenciesQueryParameters{BaseQueryParameters: params})
		},
		"calls": func() (*metrics.MetricFamily, error) {
			return r.GetCallRates(t.Context(), &metricstore.CallRateQueryParameters{BaseQueryParameters: params})
		},
		"errors": func() (*metrics.MetricFamily, error) {
			return r.GetErrorRates(t.Context(), &metricstore.ErrorRateQueryParameters{BaseQueryParameters: params})
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := query()
			require.ErrorIs(t, err, errors.ErrUnsupported)
			assert.Nil(t, got)
		})
	}
}

func TestGetDimensions(t *testing.T) {
	mockServer := startMockEsServer(t, "", mockEmptyResponse)
	defer mockServer.Close()
	reader, _ := setupMetricsReaderFromServer(t, mockServer)

	dims, err := reader.GetDimensions(context.Background())
	require.NoError(t, err)
	assert.Nil(t, dims)
}

func Test_ErrorCases(t *testing.T) {
	endTime := time.UnixMilli(0)
	tests := []struct {
		name    string
		params  metricstore.BaseQueryParameters
		wantErr string
	}{
		{
			name:    "nil base params",
			wantErr: "invalid parameters",
		},
		{
			name:    "nil end time params",
			params:  metricstore.BaseQueryParameters{},
			wantErr: "invalid parameters",
		},
		{
			name: "nil lookback params",
			params: metricstore.BaseQueryParameters{
				EndTime: &endTime,
			},
			wantErr: "invalid parameters",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockServer := startMockEsServer(t, "", mockEmptyResponse)
			defer mockServer.Close()
			reader, _ := setupMetricsReaderFromServer(t, mockServer)
			callRateMetricFamily, err := reader.GetCallRates(context.Background(), &metricstore.CallRateQueryParameters{BaseQueryParameters: tc.params})
			helperAssertError(t, err, tc.wantErr, callRateMetricFamily)
			latenciesMetricFamily, err := reader.GetLatencies(context.Background(), &metricstore.LatenciesQueryParameters{BaseQueryParameters: tc.params})
			helperAssertError(t, err, tc.wantErr, latenciesMetricFamily)
			errorMetricFamily, err := reader.GetErrorRates(context.Background(), &metricstore.ErrorRateQueryParameters{BaseQueryParameters: tc.params})
			helperAssertError(t, err, tc.wantErr, errorMetricFamily)
		})
	}
}

func TestRateQueriesRequireRatePer(t *testing.T) {
	endTime := time.UnixMilli(0)
	lookback := time.Hour
	params := metricstore.BaseQueryParameters{
		EndTime:  &endTime,
		Lookback: &lookback,
	}
	reader := MetricsReader{}

	callRateMetricFamily, err := reader.GetCallRates(context.Background(), &metricstore.CallRateQueryParameters{BaseQueryParameters: params})
	helperAssertError(t, err, "invalid parameters", callRateMetricFamily)
	errorMetricFamily, err := reader.GetErrorRates(context.Background(), &metricstore.ErrorRateQueryParameters{BaseQueryParameters: params})
	helperAssertError(t, err, "invalid parameters", errorMetricFamily)
}

func helperAssertError(t *testing.T, err error, wantErr string, result *metrics.MetricFamily) {
	require.Error(t, err)
	assert.Contains(t, err.Error(), wantErr)
	require.Nil(t, result)
}

func TestGetCallRates(t *testing.T) {
	expectedPoints := [][]struct {
		TimestampSec int64
		Value        float64
	}{
		{
			{1749894840, math.NaN()},
			{1749894900, math.NaN()},
			{1749894960, math.NaN()},
			{1749895020, math.NaN()},
			{1749895080, math.NaN()},
			{1749895140, math.NaN()},
			{1749895200, math.NaN()},
			{1749895260, math.NaN()},
			{1749895320, math.NaN()},
			{1749895380, math.NaN()},
			{1749895440, 0.92},
			{1749895500, math.NaN()},
		},
	}
	tests := []metricsTestCase{
		{
			name:         "group by service only",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			query:        mockCallRateQuery,
			responseFile: mockCallRateResponse,
			wantName:     "service_call_rate",
			wantDesc:     "calls/sec, grouped by service",
			wantLabels: []map[string]string{
				{"service_name": "driver"},
			},
			wantPoints: expectedPoints,
		},
		{
			name:         "group by service and operation",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    true,
			responseFile: mockCallRateOperationResponse,
			wantName:     "service_operation_call_rate",
			wantDesc:     "calls/sec, grouped by service & operation",
			wantLabels: []map[string]string{
				{
					"service_name": "driver",
					"operation":    "/FindCar",
				},
				{
					"service_name": "driver",
					"operation":    "/FindDriverIDs",
				},
				{
					"service_name": "driver",
					"operation":    "/FindNearest",
				},
			},
			wantPoints: [][]struct {
				TimestampSec int64
				Value        float64
			}{
				{
					{1749894840, math.NaN()},
				},
				{
					{1749894840, math.NaN()},
					{1749894900, math.NaN()},
					{1749894960, math.NaN()},
					{1749895020, math.NaN()},
					{1749895080, math.NaN()},
					{1749895140, math.NaN()},
					{1749895200, math.NaN()},
					{1749895260, math.NaN()},
					{1749895320, math.NaN()},
					{1749895380, math.NaN()},
					{1749895440, 0.92},
				},
				expectedPoints[0],
			},
		},
		{
			name:         "different service names",
			serviceNames: []string{"jaeger"},
			spanKinds:    []string{"SPAN_KIND_SERVER", "SPAN_KIND_CLIENT"},
			groupByOp:    false,
			responseFile: mockCallRateResponse,
			wantName:     "service_call_rate",
			wantDesc:     "calls/sec, grouped by service",
			wantLabels: []map[string]string{
				{"service_name": "jaeger"},
			},
			wantPoints: expectedPoints,
		},
		{
			name:         "empty response",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			responseFile: mockEmptyResponse,
			wantName:     "service_call_rate",
			wantDesc:     "calls/sec, grouped by service",
			wantLabels: []map[string]string{
				{"service_name": "driver"},
			},
			wantPoints: nil,
		},
		{
			name:         "server error",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			responseFile: mockErrorResponse,
			wantErr:      "failed executing metrics query",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockServer := startMockEsServer(t, tc.query, tc.responseFile)
			defer mockServer.Close()
			reader, exporter := setupMetricsReaderFromServer(t, mockServer)

			params := &metricstore.CallRateQueryParameters{
				BaseQueryParameters: buildTestBaseQueryParameters(tc),
			}

			metricFamily, err := reader.GetCallRates(context.Background(), params)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, metricFamily)
			} else {
				require.NoError(t, err)
				assertMetricFamily(t, metricFamily, tc)
			}

			spans := exporter.GetSpans()
			if tc.wantErr == "" {
				assert.Len(t, spans, 1, "Expected one span for the Elasticsearch query")
			}
		})
	}
}

func TestGetLatencies(t *testing.T) {
	tests := []metricsTestCase{
		{
			name:         "group by service only",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			query:        mockLatencyQuery,
			responseFile: mockLatencyResponse,
			wantName:     "service_latencies",
			wantDesc:     "0.95th quantile latency, grouped by service",
			wantLabels: []map[string]string{
				{"service_name": "driver"},
			},
			wantPoints: [][]struct {
				TimestampSec int64
				Value        float64
			}{{
				{1749894900, 0.2},
				{1749894960, 0.21},
				{1749895020, math.NaN()},
			}},
		},
		{
			name:         "group by service and operation",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    true,
			responseFile: mockLatencyOperationResponse,
			wantName:     "service_operation_latencies",
			wantDesc:     "0.95th quantile latency, grouped by service & operation",
			wantLabels: []map[string]string{
				{
					"service_name": "driver",
					"operation":    "/FindNearest",
				},
			},
			wantPoints: [][]struct {
				TimestampSec int64
				Value        float64
			}{{
				{1749894900, 0.2},
				{1749894960, 0.21},
			}},
		},
		{
			name:         "empty response",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			responseFile: mockEmptyResponse,
			wantName:     "service_latencies",
			wantDesc:     "0.95th quantile latency, grouped by service",
			wantLabels: []map[string]string{
				{"service_name": "driver"},
			},
			wantPoints: nil,
		},
		{
			name:         "server error",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			responseFile: mockErrorResponse,
			wantErr:      "failed executing metrics query",
		},
		{
			name:         "convert error",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    true,
			responseFile: "testdata/output_error_latencies.json",
			wantErr:      "failed to convert aggregations to metrics",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockServer := startMockEsServer(t, tc.query, tc.responseFile)
			defer mockServer.Close()
			reader, exporter := setupMetricsReaderFromServer(t, mockServer)

			params := &metricstore.LatenciesQueryParameters{
				BaseQueryParameters: buildTestBaseQueryParameters(tc),
				Quantile:            0.95,
			}

			metricFamily, err := reader.GetLatencies(context.Background(), params)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, metricFamily)
			} else {
				require.NoError(t, err)
				assertMetricFamily(t, metricFamily, tc)
			}

			spans := exporter.GetSpans()
			if tc.wantErr == "" {
				assert.Len(t, spans, 1, "Expected one span for the Elasticsearch query")
			}
		})
	}
}

func TestGetLatencies_WithDifferentQuantiles(t *testing.T) {
	tests := []metricsTestCase{
		{
			name:         "0.5 quantile",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			responseFile: "testdata/output_latencies_50.json",
			wantName:     "service_latencies",
			wantDesc:     "0.50th quantile latency, grouped by service",
			wantLabels: []map[string]string{
				{"service_name": "driver"},
			},
			wantPoints: [][]struct {
				TimestampSec int64
				Value        float64
			}{{
				{1749894840, math.NaN()},
				{1749894900, 0.15},
				{1749894960, 0.16},
				{1749895020, 0.17},
				{1749895080, 0.18},
				{1749895140, 0.19},
				{1749895200, math.NaN()},
				{1749895260, 0.2},
				{1749895320, 0.21},
				{1749895380, 0.22},
				{1749895440, 0.23},
			}},
		},
		{
			name:         "0.75 quantile",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			responseFile: "testdata/output_latencies_75.json",
			wantName:     "service_latencies",
			wantDesc:     "0.75th quantile latency, grouped by service",
			wantLabels: []map[string]string{
				{"service_name": "driver"},
			},
			wantPoints: [][]struct {
				TimestampSec int64
				Value        float64
			}{{
				{1749894840, math.NaN()},
				{1749894900, 0.25},
				{1749894960, 0.26},
				{1749895020, 0.27},
				{1749895080, 0.28},
				{1749895140, 0.29},
				{1749895200, math.NaN()},
				{1749895260, 0.3},
				{1749895320, 0.31},
				{1749895380, 0.32},
				{1749895440, 0.33},
			}},
		},
		{
			name:         "0.95 quantile",
			serviceNames: []string{"driver"},
			spanKinds:    []string{"SPAN_KIND_SERVER"},
			groupByOp:    false,
			responseFile: "testdata/output_latencies_95.json",
			wantName:     "service_latencies",
			wantDesc:     "0.95th quantile latency, grouped by service",
			wantLabels: []map[string]string{
				{"service_name": "driver"},
			},
			wantPoints: [][]struct {
				TimestampSec int64
				Value        float64
			}{{
				{1749894840, math.NaN()},
				{1749894900, 0.45},
				{1749894960, 0.46},
				{1749895020, 0.47},
				{1749895080, 0.48},
				{1749895140, 0.49},
				{1749895200, math.NaN()},
				{1749895260, 0.50},
				{1749895320, 0.51},
				{1749895380, 0.52},
				{1749895440, 0.53},
			}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockServer := startMockEsServer(t, "", tc.responseFile)
			defer mockServer.Close()
			reader, exporter := setupMetricsReaderFromServer(t, mockServer)

			params := &metricstore.LatenciesQueryParameters{
				BaseQueryParameters: buildTestBaseQueryParameters(tc),
				Quantile:            0.95, // Will be adjusted based on test case
			}

			// Set the correct quantile for each test case
			switch tc.name {
			case "0.5 quantile":
				params.Quantile = 0.5
			case "0.75 quantile":
				params.Quantile = 0.75
			case "0.95 quantile":
				params.Quantile = 0.95
			default:
				t.Errorf("Unexpected test case name: %s", tc.name)
			}

			metricFamily, err := reader.GetLatencies(context.Background(), params)
			require.NoError(t, err)
			assertMetricFamily(t, metricFamily, tc)

			spans := exporter.GetSpans()
			assert.Len(t, spans, 1, "Expected one span for the Elasticsearch query")
		})
	}
}

func TestGetLatenciesBucketsToPoints_ErrorCases(t *testing.T) {
	tests := []struct {
		name            string
		buckets         []esclient.HistogramBucket
		percentileValue float64
	}{
		{
			name:            "missing percentiles aggregation",
			percentileValue: 95.0,
			buckets: []esclient.HistogramBucket{
				{
					Key:          1749894900000,
					DocCount:     1,
					Aggregations: esclient.Aggregations{},
				},
			},
		},
		{
			name:            "missing percentile key",
			percentileValue: 95.0,
			buckets: []esclient.HistogramBucket{
				{
					Key:      1749894900000,
					DocCount: 1,
					Aggregations: esclient.Aggregations{
						percentilesAggName: json.RawMessage(`{"values": {"90.0": 200.0}}`),
					},
				},
			},
		},
		{
			name: "nil percentile value",
			buckets: []esclient.HistogramBucket{
				{
					Key:      1749894900000,
					DocCount: 1,
					Aggregations: esclient.Aggregations{
						percentilesAggName: json.RawMessage(`{"values": {"95.0": null}}`),
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := bucketsToLatencies(tt.buckets, tt.percentileValue)
			assert.True(t, math.IsNaN(result[0].Value))
		})
	}
}

func TestGetErrorRates(t *testing.T) {
	expectedPoints := [][]struct {
		TimestampSec int64
		Value        float64
	}{
		{
			{1749894840, math.NaN()},
			{1749894900, math.NaN()},
			{1749894960, math.NaN()},
			{1749895020, math.NaN()},
			{1749895080, math.NaN()},
			{1749895140, math.NaN()},
			{1749895200, math.NaN()},
			{1749895260, math.NaN()},
			{1749895320, math.NaN()},
			{1749895380, math.NaN()},
			{1749895440, 0.75},
			{1749895500, math.NaN()},
		},
	}

	tests := []struct {
		metricsTestCase
		callRateFile string
	}{
		{
			metricsTestCase: metricsTestCase{
				name:         "group by service only - successful",
				serviceNames: []string{"driver"},
				spanKinds:    []string{"SPAN_KIND_SERVER"},
				groupByOp:    false,
				query:        mockErrorRateQuery,
				responseFile: mockErrorRateResponse,
				wantName:     "service_error_rate",
				wantDesc:     "error rate, computed as a fraction of errors/sec over calls/sec, grouped by service",
				wantLabels: []map[string]string{
					{"service_name": "driver"},
				},
				wantPoints: expectedPoints,
			},
			callRateFile: mockCallRateResponse,
		},
		{
			metricsTestCase: metricsTestCase{
				name:         "group by service and operation - successful",
				serviceNames: []string{"driver"},
				spanKinds:    []string{"SPAN_KIND_SERVER"},
				groupByOp:    true,
				responseFile: mockErrRateOperationResponse,
				wantName:     "service_operation_error_rate",
				wantDesc:     "error rate, computed as a fraction of errors/sec over calls/sec, grouped by service & operation",
				wantLabels: []map[string]string{
					{
						"service_name": "driver",
						"operation":    "/FindCar",
					},
					{
						"service_name": "driver",
						"operation":    "/FindDriverIDs",
					},
					{
						"service_name": "driver",
						"operation":    "/FindNearest",
					},
				},
				wantPoints: [][]struct {
					TimestampSec int64
					Value        float64
				}{
					{ // FindCar Expected Points
						{1749894840, math.NaN()},
					},
					{ // FindDriverIDS Expected Points
						{1749894840, math.NaN()},
						{1749894900, math.NaN()},
						{1749894960, math.NaN()},
						{1749895020, math.NaN()},
						{1749895080, math.NaN()},
						{1749895140, math.NaN()},
						{1749895200, math.NaN()},
						{1749895260, math.NaN()},
						{1749895320, math.NaN()},
						{1749895380, math.NaN()},
						{1749895440, 0.8},
					},
					expectedPoints[0], // FindNearest Expected Points
				},
			},
			callRateFile: mockCallRateOperationResponse,
		},
		{
			metricsTestCase: metricsTestCase{
				name:         "empty error response",
				serviceNames: []string{"driver"},
				spanKinds:    []string{"SPAN_KIND_SERVER"},
				groupByOp:    false,
				responseFile: mockEmptyResponse,
				wantName:     "service_error_rate",
				wantDesc:     "error rate, computed as a fraction of errors/sec over calls/sec, grouped by service",
				wantLabels: []map[string]string{
					{"service_name": "driver"},
				},
				wantPoints: nil,
			},
			callRateFile: mockCallRateResponse,
		},
		{
			metricsTestCase: metricsTestCase{
				name:         "empty call rate response",
				serviceNames: []string{"driver"},
				spanKinds:    []string{"SPAN_KIND_SERVER"},
				groupByOp:    false,
				responseFile: mockErrorRateResponse,
				wantName:     "service_error_rate",
				wantDesc:     "error rate, computed as a fraction of errors/sec over calls/sec, grouped by service",
				wantLabels: []map[string]string{
					{"service_name": "driver"},
				},
				wantPoints: nil,
			},
			callRateFile: mockEmptyResponse,
		},
		{
			metricsTestCase: metricsTestCase{
				name:         "error query fails",
				serviceNames: []string{"driver"},
				spanKinds:    []string{"SPAN_KIND_SERVER"},
				groupByOp:    false,
				responseFile: mockErrorResponse,
				wantErr:      "failed executing metrics query",
			},
			callRateFile: mockCallRateResponse,
		},
		{
			metricsTestCase: metricsTestCase{
				name:         "call rate query fails",
				serviceNames: []string{"driver"},
				spanKinds:    []string{"SPAN_KIND_SERVER"},
				groupByOp:    false,
				responseFile: mockErrorRateResponse,
				wantErr:      "failed executing metrics query",
			},
			callRateFile: mockErrorResponse,
		},
		{
			metricsTestCase: metricsTestCase{
				name:         "convert error",
				serviceNames: []string{"driver"},
				spanKinds:    []string{"SPAN_KIND_SERVER"},
				groupByOp:    true,
				responseFile: "testdata/output_error_latencies.json",
				wantErr:      "failed to convert aggregations to metrics",
			},
			callRateFile: mockCallRateResponse,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockServer := startMockEsErrorRateServer(t, tc.query, tc.responseFile, tc.callRateFile)
			defer mockServer.Close()
			reader, exporter := setupMetricsReaderFromServer(t, mockServer)
			params := &metricstore.ErrorRateQueryParameters{
				BaseQueryParameters: buildTestBaseQueryParameters(tc.metricsTestCase),
			}

			metricFamily, err := reader.GetErrorRates(context.Background(), params)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, metricFamily)
			} else {
				require.NoError(t, err)
				assertMetricFamily(t, metricFamily, metricsTestCase{
					wantName:   tc.wantName,
					wantDesc:   tc.wantDesc,
					wantLabels: tc.wantLabels,
					wantPoints: tc.wantPoints,
				})
			}

			spans := exporter.GetSpans()
			if tc.wantErr == "" {
				assert.GreaterOrEqual(t, len(spans), 1, "Expected at least one span for the Elasticsearch queries")
			}
		})
	}
}

func TestGetCallRateBucketsToPoints_ErrorCases(t *testing.T) {
	tests := []struct {
		name    string
		buckets []esclient.HistogramBucket
	}{
		{
			name: "nil cumulative sum value",
			buckets: []esclient.HistogramBucket{
				{
					Key:      1749894900000,
					DocCount: 1,
					Aggregations: esclient.Aggregations{
						culmuAggName: json.RawMessage(`{"value": null}`),
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := bucketsToCallRate(tt.buckets)
			assert.True(t, math.IsNaN(result[0].Value))
		})
	}
}

func isErrorQuery(query map[string]any) bool {
	if q, ok := query["query"].(map[string]any); ok {
		if b, ok := q["bool"].(map[string]any); ok {
			if filters, ok := b["filter"].([]any); ok {
				for _, f := range filters {
					if term, ok := f.(map[string]any); ok {
						if _, ok := term["term"].(map[string]any); ok {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func sendResponse(t *testing.T, w http.ResponseWriter, responseFile string) {
	bytes, err := os.ReadFile(responseFile)
	require.NoError(t, err)

	_, err = w.Write(bytes)
	require.NoError(t, err)
}

// writeSearchResponse serves a canned _search response. The error fixture models a
// server-side failure, so it is returned with a 5xx status that the client surfaces
// as a query execution error; every other fixture is a valid 200 response.
func writeSearchResponse(t *testing.T, w http.ResponseWriter, responseFile string) {
	if responseFile == mockErrorResponse {
		w.WriteHeader(http.StatusInternalServerError)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	sendResponse(t, w, responseFile)
}

func startMockEsErrorRateServer(t *testing.T, wantEsQuery string, responseFile string, callRateResponseFile string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Handle initial ping request
		if r.Method == http.MethodHead || r.URL.Path == "/" {
			w.WriteHeader(http.StatusOK)
			sendResponse(t, w, mockEsValidResponse)
			return
		}

		// Read request body
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err, "Failed to read request body")
		defer r.Body.Close()

		// Determine which response to return based on query content
		var query map[string]any
		json.Unmarshal(body, &query)

		// Check if this is an error query (contains error term filter)
		if isErrorQuery(query) {
			// Validate query if provided
			checkQuery(t, wantEsQuery, body)
			writeSearchResponse(t, w, responseFile)
		} else {
			writeSearchResponse(t, w, callRateResponseFile)
		}
	}))
}

func startMockEsServer(t *testing.T, wantEsQuery string, responseFile string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// Handle initial ping request
		if r.Method == http.MethodHead || r.URL.Path == "/" {
			w.WriteHeader(http.StatusOK)
			sendResponse(t, w, mockEsValidResponse)
			return
		}

		// Read request body
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err, "Failed to read request body")
		defer r.Body.Close()

		// Validate query if provided
		checkQuery(t, wantEsQuery, body)
		writeSearchResponse(t, w, responseFile)
	}))
}

func checkQuery(t *testing.T, wantEsQuery string, body []byte) {
	if wantEsQuery != "" {
		var expected, actual map[string]any
		assert.NoError(t, json.Unmarshal([]byte(wantEsQuery), &expected))
		assert.NoError(t, json.Unmarshal(body, &actual))
		normalizeScripts(expected)
		normalizeScripts(actual)

		compareQueryStructure(t, expected, actual)
	}
}

func normalizeScripts(m any) {
	if m, ok := m.(map[string]any); ok {
		if script, ok := m["script"].(map[string]any); ok {
			if source, ok := script["source"].(string); ok {
				// Remove whitespace and newlines for comparison
				script["source"] = strings.Join(strings.Fields(source), " ")
			}
		}
		for _, v := range m {
			normalizeScripts(v)
		}
	}
}

func compareQueryStructure(t *testing.T, expected, actual map[string]any) {
	// Compare the bool query structure (without time ranges)
	if expectedQuery, ok := expected["query"].(map[string]any); ok {
		actualQuery := actual["query"].(map[string]any)
		compareBoolQuery(t, expectedQuery, actualQuery)
	}

	// Compare aggregations
	if expectedAggs, ok := expected["aggregations"].(map[string]any); ok {
		actualAggs := actual["aggregations"].(map[string]any)
		// For convenience, we remove date_histogram for easier comparison here because date_histogram includes time bounds which can vary by a few milliseconds
		removeHistogramBounds(expectedAggs)
		removeHistogramBounds(actualAggs)

		assert.Equal(t, expectedAggs, actualAggs, "Aggregations mismatch")
	}
}

// Simple helper to remove extended_bounds from any date_histogram
func removeHistogramBounds(aggs map[string]any) {
	for _, agg := range aggs {
		aggMap, ok := agg.(map[string]any)
		if !ok {
			continue
		}

		// Remove from date_histogram if present
		if histo, ok := aggMap["date_histogram"].(map[string]any); ok {
			delete(histo, "extended_bounds")
		}

		// Handle nested aggregations
		if nested, ok := aggMap["aggregations"].(map[string]any); ok {
			removeHistogramBounds(nested)
		}
	}
}

func compareBoolQuery(t *testing.T, expected, actual map[string]any) {
	expectedBool, eok := expected["bool"].(map[string]any)
	actualBool, aok := actual["bool"].(map[string]any)

	if !eok || !aok {
		return
	}

	// Compare filters (excluding time ranges)
	if expectedFilters, ok := expectedBool["filter"].([]any); ok {
		actualFilters := actualBool["filter"].([]any)
		compareFilters(t, expectedFilters, actualFilters)
	}
}

func compareFilters(t *testing.T, expected, actual []any) {
	// We'll compare the same number of filters, but skip time ranges
	assert.Len(t, actual, len(expected), "Different number of filters")

	for i := range expected {
		expectedFilter := expected[i].(map[string]any)
		actualFilter := actual[i].(map[string]any)

		// Skip range queries entirely
		if _, isRange := expectedFilter["range"]; isRange {
			continue
		}

		assert.Equal(t, expectedFilter, actualFilter, "Filter mismatch at index %d", i)
	}
}

func setupMetricsReaderFromServer(t *testing.T, mockServer *httptest.Server) (*MetricsReader, *tracetest.InMemoryExporter) {
	logger, _ := zap.NewDevelopment() // Use development logger for client-side logs
	tracer, exporter := tracerProvider(t)

	cfg := config.Configuration{
		Servers:  []string{mockServer.URL},
		LogLevel: "debug",
		Indices: config.Indices{
			Spans: config.SpanIndexOptions{
				Tags: config.TagsAsFields{
					Include:        "span.kind,error",
					DotReplacement: "@",
				},
			},
		},
	}

	client := clientProvider(t, &cfg, logger)
	spanRotation := indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", config.RolloverFrequencyDuration("day"))
	reader := NewMetricsReader(client, cfg, logger, tracer, spanRotation)
	require.NotNil(t, reader)

	return reader, exporter
}

func buildTestBaseQueryParameters(tc metricsTestCase) metricstore.BaseQueryParameters {
	endTime := time.UnixMilli(1749894900000)
	lookback := 6 * time.Hour
	step := time.Minute
	ratePer := 10 * time.Minute

	return metricstore.BaseQueryParameters{
		ServiceNames:     tc.serviceNames,
		GroupByOperation: tc.groupByOp,
		EndTime:          &endTime,
		Lookback:         &lookback,
		Step:             &step,
		RatePer:          &ratePer,
		SpanKinds:        tc.spanKinds,
	}
}

// newMetricsClient builds a Searcher for the given backend version, pointed at the
// recording server. Version is set explicitly so no ping is issued, and only reads
// happen here so no bulk processor flush is needed.
func newMetricsClient(t *testing.T, url string, version es.BackendVersion) esclient.Searcher {
	cfg := metricsSnapshotConfig(url, version)
	client, err := esclient.NewClient(context.Background(), &cfg, zap.NewNop(), nil)
	require.NoError(t, err)
	return esclient.SearchClient{Client: client}
}

// metricsSnapshotConfig is the fixed configuration shared by the recording client
// and the MetricsReader, so both the request routing and the query building are
// deterministic across versions.
func metricsSnapshotConfig(url string, version es.BackendVersion) config.Configuration {
	return config.Configuration{
		Servers:  []string{url},
		Version:  uint(version),
		LogLevel: "info",
		Indices: config.Indices{
			Spans: config.SpanIndexOptions{
				Tags: config.TagsAsFields{
					DotReplacement: "@",
				},
			},
		},
	}
}

// metricsRecorder answers every _search with an empty-but-valid date-histogram
// aggregation response, so each read operation completes without error while its
// request is captured.
func metricsRecorder() *snapshottest.Recorder {
	return snapshottest.NewRecorder(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"took":0,"hits":{"total":0,"hits":[]},"aggregations":{"results_buckets":{"buckets":[]}}}`))
	})
}

// TestMetricsReaderRequestSnapshots freezes the exact _search wire format that the
// latency, call-rate, and error-rate read paths emit over the esclient searcher. All
// query parameters are fixed and identical across every supported version, so
// snapshots collapse to a single all-versions file.
func TestMetricsReaderRequestSnapshots(t *testing.T) {
	endTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	lookback := time.Hour
	step := time.Minute
	ratePer := 10 * time.Minute
	baseParams := metricstore.BaseQueryParameters{
		ServiceNames: []string{"test-service"},
		SpanKinds:    []string{"SPAN_KIND_SERVER"},
		EndTime:      &endTime,
		Lookback:     &lookback,
		Step:         &step,
		RatePer:      &ratePer,
	}

	getLatencies := map[es.BackendVersion]string{}
	getCallRates := map[es.BackendVersion]string{}
	getErrorRates := map[es.BackendVersion]string{}

	for _, version := range es.AllVersions {
		rec := metricsRecorder()
		server := httptest.NewServer(rec)
		t.Cleanup(server.Close)
		client := newMetricsClient(t, server.URL, version)

		spanRotation := indices.NewAliasedRotation("jaeger-span-write", "jaeger-span-read")
		reader := NewMetricsReader(client, metricsSnapshotConfig(server.URL, version), zap.NewNop(), noop.NewTracerProvider(), spanRotation)
		ctx := context.Background()

		rec.Reset()
		_, err := reader.GetLatencies(ctx, &metricstore.LatenciesQueryParameters{
			BaseQueryParameters: baseParams,
			Quantile:            0.95,
		})
		require.NoError(t, err)
		getLatencies[version] = rec.Marshal(t)

		rec.Reset()
		_, err = reader.GetCallRates(ctx, &metricstore.CallRateQueryParameters{BaseQueryParameters: baseParams})
		require.NoError(t, err)
		getCallRates[version] = rec.Marshal(t)

		rec.Reset()
		_, err = reader.GetErrorRates(ctx, &metricstore.ErrorRateQueryParameters{BaseQueryParameters: baseParams})
		require.NoError(t, err)
		getErrorRates[version] = rec.Marshal(t)
	}

	snapshottest.AssertByVersion(t, "testdata/get_latencies", getLatencies)
	snapshottest.AssertByVersion(t, "testdata/get_call_rates", getCallRates)
	snapshottest.AssertByVersion(t, "testdata/get_error_rates", getErrorRates)
}

func TestBucketsToLatenciesPercentileMatching(t *testing.T) {
	quantile := 0.07
	percentileValue := quantile * 100
	tests := []struct {
		name            string
		key             string
		percentileValue float64
		wantNaN         bool
		missingAgg      bool
	}{
		// Runtime multiplication of this float64 quantile rounds to 7.000000000000001.
		{name: "float error from quantile times 100", key: "7.0", percentileValue: percentileValue},
		// Elasticsearch and OpenSearch key the response by the unrounded rank, so the
		// key itself carries the float error. The old "%.1f" lookup would miss this.
		{name: "response key carries float error", key: "7.000000000000001", percentileValue: percentileValue},
		// A key one part in 1e10 away from the requested rank is a different percentile.
		{name: "nearby key is not a match", key: "95.0000000001", percentileValue: 95, wantNaN: true},
		{name: "invalid percentile key", key: "not-a-number", percentileValue: 95, wantNaN: true},
		{name: "missing percentile aggregation", percentileValue: 95, wantNaN: true, missingAgg: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket := esclient.HistogramBucket{
				Key:      1749894900000,
				DocCount: 1,
			}
			if !tt.missingAgg {
				bucket.Aggregations = esclient.Aggregations{
					percentilesAggName: json.RawMessage(`{"values": {"` + tt.key + `": 42500.0}}`),
				}
			}
			buckets := []esclient.HistogramBucket{bucket}
			result := bucketsToLatencies(buckets, tt.percentileValue)
			require.Len(t, result, 1)
			if tt.wantNaN {
				assert.True(t, math.IsNaN(result[0].Value), "expected NaN for key %s", tt.key)
			} else {
				assert.InDelta(t, 42500.0, result[0].Value, 1e-9, "expected value for key %s", tt.key)
			}
		})
	}
}

func TestBucketsToLatenciesChoosesClosestPercentile(t *testing.T) {
	buckets := []esclient.HistogramBucket{
		{
			Key:      1749894900000,
			DocCount: 1,
			Aggregations: esclient.Aggregations{
				percentilesAggName: json.RawMessage(`{"values": {"7.00000000000007": 70.0, "7.00000000000008": 80.0, "7.00000000000009": 90.0}}`),
			},
		},
	}

	for range 100 {
		result := bucketsToLatencies(buckets, 7.000000000000079)
		require.Len(t, result, 1)
		assert.InDelta(t, 80.0, result[0].Value, 1e-9)
	}
}

func TestBucketsToLatenciesHighPrecisionPercentile(t *testing.T) {
	tests := []struct {
		name            string
		key             string
		percentileValue float64
	}{
		{name: "single decimal key", key: "95.0", percentileValue: 95},
		{name: "two decimal key", key: "99.91", percentileValue: 99.91},
		{name: "four nines", key: "99.99", percentileValue: 99.99},
		{name: "99.95", key: "99.95", percentileValue: 99.95},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buckets := []esclient.HistogramBucket{
				{
					Key:      1749894900000,
					DocCount: 1,
					Aggregations: esclient.Aggregations{
						percentilesAggName: json.RawMessage(`{"values": {"` + tt.key + `": 42500.0}}`),
					},
				},
			}
			result := bucketsToLatencies(buckets, tt.percentileValue)
			require.Len(t, result, 1)
			assert.InDelta(t, 42500.0, result[0].Value, 1e-9, "expected value for key %s", tt.key)
		})
	}
}
