// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package types

// MetricType selects which RED metric get_service_metrics returns.
type MetricType string

// The metric types get_service_metrics accepts.
const (
	MetricTypeLatency   MetricType = "latency"
	MetricTypeCallRate  MetricType = "call_rate"
	MetricTypeErrorRate MetricType = "error_rate"
)

// MetricUnit is the unit of the values get_service_metrics returns.
type MetricUnit string

// The unit of each metric type.
const (
	MetricUnitMilliseconds MetricUnit = "ms"
	MetricUnitCallsPerSec  MetricUnit = "calls/sec"
	MetricUnitFraction     MetricUnit = "fraction"
)

// GetServiceMetricsInput defines the input parameters for the get_service_metrics tool.
type GetServiceMetricsInput struct {
	// Services to fetch metrics for.
	Services []string `json:"services" jsonschema:"One or more service names to fetch metrics for"`

	// MetricType selects which RED metric to fetch.
	MetricType MetricType `json:"metric_type" jsonschema:"RED metric to fetch: latency (milliseconds), call_rate (calls per second) or error_rate (fraction of calls that failed, 0 to 1)"`

	// Quantile applies to latency only.
	Quantile float64 `json:"quantile,omitempty" jsonschema:"Latency quantile between 0 and 1, e.g. 0.99 for P99. Only used when metric_type is latency. Default (unset or 0): 0.95"`

	// EndTime is the end of the query range.
	EndTime string `json:"end_time,omitempty" jsonschema:"End of time range (RFC3339 or relative like now). Default: now"`

	// Lookback is the window ending at end_time.
	Lookback string `json:"lookback,omitempty" jsonschema:"Query window ending at end_time, as a Go duration, e.g. 1h, 30m. Default: 1h"`

	// Step is the interval between data points.
	Step string `json:"step,omitempty" jsonschema:"Interval between data points, as a Go duration in whole seconds, at least 1s. Default: 1m"`

	// GroupByOperation splits each service's series per operation.
	GroupByOperation bool `json:"group_by_operation,omitempty" jsonschema:"If true, split the series per operation. Default: false"`

	// SpanKinds limits which span kinds are aggregated.
	SpanKinds []string `json:"span_kinds,omitempty" jsonschema:"Span kinds to include: server, client, internal, producer, consumer, unspecified. Default: [server]"`
}

// GetServiceMetricsOutput defines the output of the get_service_metrics tool.
type GetServiceMetricsOutput struct {
	// Quantile echoes the applied latency quantile, when relevant.
	Quantile float64 `json:"quantile,omitempty" jsonschema:"Latency quantile applied (latency only)"`

	// Unit is the unit of every data point value.
	Unit MetricUnit `json:"unit" jsonschema:"Unit of every value: ms for latency, calls/sec for call_rate, fraction (0 to 1) for error_rate"`

	// Metrics holds one time series per service (or service+operation).
	Metrics []ServiceMetricSeries `json:"metrics" jsonschema:"Time series for the requested services; split per operation when group_by_operation is true"`
}

// ServiceMetricSeries is one labeled time series.
type ServiceMetricSeries struct {
	Services      []string          `json:"services" jsonschema:"Services this series covers; more than one when the backend aggregates the requested services into a single series"`
	OperationName string            `json:"operation_name,omitempty" jsonschema:"Operation, set when group_by_operation is true"`
	DataPoints    []MetricDataPoint `json:"data_points" jsonschema:"Chronological data points"`
}

// MetricDataPoint is a single point in a series. Value is null when the backend
// has no data for that timestamp, as opposed to a measured zero.
type MetricDataPoint struct {
	TimestampMs int64    `json:"timestamp_ms" jsonschema:"Unix timestamp in milliseconds"`
	Value       *float64 `json:"value" jsonschema:"Metric value, in the unit the unit field gives. A null value, or a timestamp missing from the series, means no data, which is different from a measured 0. Rates are averaged over a trailing window of at least 10m, except on ClickHouse storage, where the window is one step"`
}
