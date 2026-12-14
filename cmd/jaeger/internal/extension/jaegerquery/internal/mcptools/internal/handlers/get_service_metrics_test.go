// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"math"
	"testing"
	"time"

	gogotypes "github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	metricstoremocks "github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore/mocks"
)

// testMaxDataPoints is the data points limit the handler tests run with.
const testMaxDataPoints = 1000

func makeTestMetricFamily() *metrics.MetricFamily {
	return &metrics.MetricFamily{
		Name: "service_latencies",
		Unit: "ms",
		Metrics: []*metrics.Metric{
			{
				Labels: []*metrics.Label{
					{Name: "service_name", Value: "frontend"},
					{Name: "operation", Value: "GET /dispatch"},
				},
				MetricPoints: []*metrics.MetricPoint{
					{
						Value:     &metrics.MetricPoint_GaugeValue{GaugeValue: &metrics.GaugeValue{Value: &metrics.GaugeValue_DoubleValue{DoubleValue: 42.5}}},
						Timestamp: &gogotypes.Timestamp{Seconds: 1700000000, Nanos: 500_000_000},
					},
					{
						// NaN is what the metricstore reports when the backend
						// has no data for this timestamp.
						Value:     &metrics.MetricPoint_GaugeValue{GaugeValue: &metrics.GaugeValue{Value: &metrics.GaugeValue_DoubleValue{DoubleValue: math.NaN()}}},
						Timestamp: &gogotypes.Timestamp{Seconds: 1700000060},
					},
					{
						// +/-Inf can come out of quantile calculations and is
						// not JSON-encodable either.
						Value:     &metrics.MetricPoint_GaugeValue{GaugeValue: &metrics.GaugeValue{Value: &metrics.GaugeValue_DoubleValue{DoubleValue: math.Inf(1)}}},
						Timestamp: &gogotypes.Timestamp{Seconds: 1700000120},
					},
				},
			},
		},
	}
}

func TestGetServiceMetrics_Latency(t *testing.T) {
	reader := metricstoremocks.NewReader(t)
	reader.On("GetLatencies", mock.Anything, mock.MatchedBy(func(p *metricstore.LatenciesQueryParameters) bool {
		return p.Quantile == 0.95 && // default applied
			len(p.ServiceNames) == 1 && p.ServiceNames[0] == "frontend" &&
			*p.Lookback == time.Hour && *p.Step == time.Minute && *p.RatePer == 10*time.Minute &&
			len(p.SpanKinds) == 1 && p.SpanKinds[0] == "SPAN_KIND_SERVER"
	})).Return(makeTestMetricFamily(), nil).Once()

	handler := NewGetServiceMetricsHandler(reader, testMaxDataPoints)
	_, output, err := handler(context.Background(), nil, types.GetServiceMetricsInput{
		Services:   []string{"frontend"},
		MetricType: "latency",
	})
	require.NoError(t, err)

	assert.InDelta(t, 0.95, output.Quantile, 1e-9)
	require.Len(t, output.Series, 1)

	series := output.Series[0]
	assert.Equal(t, []string{"frontend"}, series.Services)
	assert.Equal(t, "GET /dispatch", series.OperationName)
	require.Len(t, series.DataPoints, 3)
	assert.Equal(t, int64(1700000000500), series.DataPoints[0].TimestampMs)
	require.NotNil(t, series.DataPoints[0].Value)
	assert.InDelta(t, 42.5, *series.DataPoints[0].Value, 1e-9)
	assert.Equal(t, int64(1700000060000), series.DataPoints[1].TimestampMs)
	assert.Nil(t, series.DataPoints[1].Value, "NaN from the backend must become null, not a fake number")
	assert.Equal(t, int64(1700000120000), series.DataPoints[2].TimestampMs)
	assert.Nil(t, series.DataPoints[2].Value, "Inf from the backend must become null; json.Marshal cannot encode it")
}

func TestGetServiceMetrics_LatencyUnit(t *testing.T) {
	tests := []struct {
		name        string
		unit        string
		want        float64
		expectedErr string
	}{
		{name: "milliseconds are unchanged", unit: "ms", want: 0.25},
		{name: "seconds are converted", unit: "s", want: 250},
		{name: "empty unit", unit: "", expectedErr: `unsupported latency unit ""`},
		{name: "unknown unit", unit: "us", expectedErr: `unsupported latency unit "us"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			family := makeTestMetricFamily()
			family.Unit = test.unit
			family.Metrics[0].MetricPoints[0].Value = &metrics.MetricPoint_GaugeValue{GaugeValue: &metrics.GaugeValue{Value: &metrics.GaugeValue_DoubleValue{DoubleValue: 0.25}}}
			reader := metricstoremocks.NewReader(t)
			reader.On("GetLatencies", mock.Anything, mock.Anything).Return(family, nil).Once()

			handler := NewGetServiceMetricsHandler(reader, testMaxDataPoints)
			_, output, err := handler(context.Background(), nil, types.GetServiceMetricsInput{
				Services:   []string{"frontend"},
				MetricType: types.MetricTypeLatency,
			})
			if test.expectedErr != "" {
				require.ErrorContains(t, err, test.expectedErr)
				assert.Empty(t, output.Series)
				return
			}
			require.NoError(t, err)
			points := output.Series[0].DataPoints
			require.NotNil(t, points[0].Value)
			assert.Equal(t, types.MetricUnitMilliseconds, output.Unit)
			assert.InDelta(t, test.want, *points[0].Value, 1e-9)
		})
	}
}

func TestGetServiceMetrics_CallRateAndErrorRate(t *testing.T) {
	tests := []struct {
		metricType types.MetricType
		mockMethod string
		wantUnit   types.MetricUnit
	}{
		{metricType: types.MetricTypeCallRate, mockMethod: "GetCallRates", wantUnit: types.MetricUnitCallsPerSec},
		{metricType: types.MetricTypeErrorRate, mockMethod: "GetErrorRates", wantUnit: types.MetricUnitFraction},
	}
	for _, test := range tests {
		t.Run(string(test.metricType), func(t *testing.T) {
			reader := metricstoremocks.NewReader(t)
			family := makeTestMetricFamily()
			family.Unit = "" // call and error rates declare no unit, and none is needed
			reader.On(test.mockMethod, mock.Anything, mock.Anything).Return(family, nil).Once()

			handler := NewGetServiceMetricsHandler(reader, testMaxDataPoints)
			_, output, err := handler(context.Background(), nil, types.GetServiceMetricsInput{
				Services:   []string{"frontend"},
				MetricType: test.metricType,
				// quantile applies to latency only, so an out-of-range value is ignored
				Quantile: 1.5,
			})
			require.NoError(t, err)
			assert.Zero(t, output.Quantile, "quantile applies to latency only")
			assert.Equal(t, test.wantUnit, output.Unit)
			require.Len(t, output.Series, 1)
		})
	}
}

func TestGetServiceMetrics_SeriesServices(t *testing.T) {
	serviceLabel := func(name string) *metrics.Label {
		return &metrics.Label{Name: "service_name", Value: name}
	}
	tests := []struct {
		name    string
		metrics []*metrics.Metric
		want    [][]string
	}{
		{
			// Elasticsearch aggregates the requested services into one series
			// carrying a service_name label per service.
			name:    "one series covering all services",
			metrics: []*metrics.Metric{{Labels: []*metrics.Label{serviceLabel("frontend"), serviceLabel("driver")}}},
			want:    [][]string{{"frontend", "driver"}},
		},
		{
			// Prometheus returns one series per service.
			name: "one series per service",
			metrics: []*metrics.Metric{
				{Labels: []*metrics.Label{serviceLabel("frontend")}},
				{Labels: []*metrics.Label{serviceLabel("driver")}},
			},
			want: [][]string{{"frontend"}, {"driver"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := metricstoremocks.NewReader(t)
			reader.On("GetCallRates", mock.Anything, mock.Anything).Return(&metrics.MetricFamily{Metrics: test.metrics}, nil).Once()

			handler := NewGetServiceMetricsHandler(reader, testMaxDataPoints)
			_, output, err := handler(context.Background(), nil, types.GetServiceMetricsInput{
				Services:   []string{"frontend", "driver"},
				MetricType: types.MetricTypeCallRate,
			})
			require.NoError(t, err)
			var got [][]string
			for _, series := range output.Series {
				got = append(got, series.Services)
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestGetServiceMetrics_CustomParameters(t *testing.T) {
	endTime := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
	reader := metricstoremocks.NewReader(t)
	reader.On("GetLatencies", mock.Anything, mock.MatchedBy(func(p *metricstore.LatenciesQueryParameters) bool {
		return p.Quantile == 0.99 &&
			p.EndTime.Equal(endTime) &&
			*p.Lookback == 30*time.Minute && *p.Step == 5*time.Second &&
			p.GroupByOperation &&
			len(p.SpanKinds) == 2 && p.SpanKinds[0] == "SPAN_KIND_CLIENT" && p.SpanKinds[1] == "SPAN_KIND_PRODUCER"
	})).Return(&metrics.MetricFamily{Unit: "ms"}, nil).Once()

	handler := NewGetServiceMetricsHandler(reader, testMaxDataPoints)
	_, output, err := handler(context.Background(), nil, types.GetServiceMetricsInput{
		Services:         []string{"frontend"},
		MetricType:       "latency",
		Quantile:         0.99,
		EndTime:          "2026-07-28T10:00:00Z",
		Lookback:         "30m",
		Step:             "5s",
		GroupByOperation: true,
		SpanKinds:        []types.SpanKind{"client", "producer"},
	})
	require.NoError(t, err)
	assert.NotNil(t, output.Series, "empty result must be an empty list, not null")
	assert.Empty(t, output.Series)
}

func TestGetServiceMetrics_InputValidation(t *testing.T) {
	tests := []struct {
		name        string
		input       types.GetServiceMetricsInput
		expectedErr string
	}{
		{
			name:        "missing services",
			input:       types.GetServiceMetricsInput{MetricType: "latency"},
			expectedErr: "at least one service is required",
		},
		{
			name:        "invalid metric type is reported before other input",
			input:       types.GetServiceMetricsInput{MetricType: "throughput", Quantile: 1.5},
			expectedErr: `invalid metric_type "throughput"`,
		},
		{
			name:        "quantile above 1",
			input:       types.GetServiceMetricsInput{Services: []string{"a"}, MetricType: "latency", Quantile: 1.5},
			expectedErr: "invalid quantile 1.5: must be between 0 and 1, where 0 selects the default 0.95",
		},
		{
			name:        "negative quantile",
			input:       types.GetServiceMetricsInput{Services: []string{"a"}, MetricType: "latency", Quantile: -0.5},
			expectedErr: "invalid quantile -0.5",
		},
		{
			name:        "invalid end time",
			input:       types.GetServiceMetricsInput{Services: []string{"a"}, MetricType: "latency", EndTime: "yesterday"},
			expectedErr: "invalid end_time",
		},
		{
			name:        "negative lookback",
			input:       types.GetServiceMetricsInput{Services: []string{"a"}, MetricType: "latency", Lookback: "-1h"},
			expectedErr: "invalid lookback",
		},
		{
			name:        "malformed step",
			input:       types.GetServiceMetricsInput{Services: []string{"a"}, MetricType: "latency", Step: "fast"},
			expectedErr: "invalid step",
		},
		{
			name:        "zero step",
			input:       types.GetServiceMetricsInput{Services: []string{"a"}, MetricType: "latency", Step: "0s"},
			expectedErr: "invalid step",
		},
		{
			name:        "invalid span kind",
			input:       types.GetServiceMetricsInput{Services: []string{"a"}, MetricType: "latency", SpanKinds: []types.SpanKind{"sideways"}},
			expectedErr: "unsupported span kind: 'sideways'",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := NewGetServiceMetricsHandler(&metricstoremocks.Reader{}, testMaxDataPoints)
			_, _, err := handler(context.Background(), nil, test.input)
			require.ErrorContains(t, err, test.expectedErr)
		})
	}
}

func TestGetServiceMetrics_ReaderError(t *testing.T) {
	reader := metricstoremocks.NewReader(t)
	reader.On("GetCallRates", mock.Anything, mock.Anything).Return(nil, assert.AnError).Once()

	handler := NewGetServiceMetricsHandler(reader, testMaxDataPoints)
	_, _, err := handler(context.Background(), nil, types.GetServiceMetricsInput{
		Services:   []string{"frontend"},
		MetricType: "call_rate",
	})
	require.ErrorContains(t, err, "failed to get call_rate metrics")
}

// makeSeries returns a family of n series, each holding points data points.
func makeSeries(n, points int) *metrics.MetricFamily {
	family := &metrics.MetricFamily{}
	for range n {
		metric := &metrics.Metric{}
		for range points {
			metric.MetricPoints = append(metric.MetricPoints, &metrics.MetricPoint{})
		}
		family.Metrics = append(family.Metrics, metric)
	}
	return family
}

func TestGetServiceMetrics_OutputBounds(t *testing.T) {
	const stepErr = "must be at least 1s"
	tests := []struct {
		name        string
		lookback    string
		step        string
		max         int
		result      *metrics.MetricFamily // returned by the reader when the call is not rejected before the query
		wantSeries  int
		expectedErr string
	}{
		{name: "step below 1s", step: "500ms", max: testMaxDataPoints, expectedErr: `invalid step "500ms": ` + stepErr},
		{name: "step of a fractional number of seconds", lookback: "3s", step: "1500ms", max: 4, result: makeSeries(1, 3), wantSeries: 1},
		{name: "step of exactly 1s", lookback: "3s", step: "1s", max: 4, result: makeSeries(1, 4), wantSeries: 1},
		{name: "points at the limit", lookback: "9m", step: "1m", max: 10, result: makeSeries(1, 10), wantSeries: 1},
		{name: "ratio truncates to the limit", lookback: "9m30s", step: "1m", max: 10, result: makeSeries(1, 10), wantSeries: 1},
		{
			name: "points one over the limit", lookback: "10m", step: "1m", max: 10,
			expectedErr: "lookback 10m0s at step 1m0s exceeds maximum data points: requested 11, max allowed 10; use a larger step or a shorter lookback",
		},
		{name: "default step over a small limit", max: 60, expectedErr: "requested 61, max allowed 60"},
		{
			name: "result over the limit across series", lookback: "5m", step: "1m", max: 10, result: makeSeries(2, 6),
			expectedErr: "result has 12 data points in 2 series, max allowed 10; use a larger step, a shorter lookback, fewer services, or group_by_operation=false",
		},
		{name: "result at the limit across series", lookback: "5m", step: "1m", max: 10, result: makeSeries(2, 5), wantSeries: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := metricstoremocks.NewReader(t) // fails the test if called when it must not be
			rejectedBeforeQuery := test.result == nil && test.expectedErr != ""
			if !rejectedBeforeQuery {
				result := test.result
				if result == nil {
					result = &metrics.MetricFamily{}
				}
				reader.On("GetCallRates", mock.Anything, mock.Anything).Return(result, nil).Once()
			}
			handler := NewGetServiceMetricsHandler(reader, test.max)
			_, output, err := handler(context.Background(), nil, types.GetServiceMetricsInput{
				Services:   []string{"frontend"},
				MetricType: types.MetricTypeCallRate,
				Lookback:   test.lookback,
				Step:       test.step,
			})
			if test.expectedErr == "" {
				require.NoError(t, err)
				assert.Len(t, output.Series, test.wantSeries)
				return
			}
			require.ErrorContains(t, err, test.expectedErr)
			assert.Empty(t, output.Series)
		})
	}
}
