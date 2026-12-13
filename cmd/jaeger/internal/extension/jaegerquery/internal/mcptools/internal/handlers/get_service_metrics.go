// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
)

const (
	defaultQuantile = 0.95
	defaultLookback = time.Hour
	// The step default is coarser than the HTTP API's 5s: at 5s a 1h window is
	// 720 points per series. 1m keeps a 1h window at 60 points.
	defaultStep    = time.Minute
	defaultRatePer = 10 * time.Minute
)

// getServiceMetricsHandler implements the get_service_metrics MCP tool. It
// exposes the RED metrics (latency, call rate, error rate) that Service
// Performance Monitoring already computes, as per-bucket time series.
type getServiceMetricsHandler struct {
	metricsReader metricstore.Reader
	maxDataPoints int
}

// NewGetServiceMetricsHandler creates a new get_service_metrics handler and
// returns the handler function.
func NewGetServiceMetricsHandler(
	metricsReader metricstore.Reader,
	maxDataPoints int,
) mcp.ToolHandlerFor[types.GetServiceMetricsInput, types.GetServiceMetricsOutput] {
	h := &getServiceMetricsHandler{
		metricsReader: metricsReader,
		maxDataPoints: maxDataPoints,
	}
	return h.handle
}

// handle processes the get_service_metrics tool request.
func (h *getServiceMetricsHandler) handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input types.GetServiceMetricsInput,
) (*mcp.CallToolResult, types.GetServiceMetricsOutput, error) {
	var output types.GetServiceMetricsOutput
	var query func(metricstore.BaseQueryParameters) (*metrics.MetricFamily, error)
	switch input.MetricType {
	case types.MetricTypeLatency:
		quantile := cmp.Or(input.Quantile, defaultQuantile)
		if quantile < 0 || quantile > 1 {
			return nil, types.GetServiceMetricsOutput{}, fmt.Errorf(
				"invalid quantile %v: must be between 0 and 1, where 0 selects the default %v",
				quantile, defaultQuantile,
			)
		}
		output.Quantile = quantile
		output.Unit = types.MetricUnitMilliseconds
		query = func(params metricstore.BaseQueryParameters) (*metrics.MetricFamily, error) {
			return h.metricsReader.GetLatencies(ctx, &metricstore.LatenciesQueryParameters{
				BaseQueryParameters: params,
				Quantile:            quantile,
			})
		}
	case types.MetricTypeCallRate:
		output.Unit = types.MetricUnitCallsPerSec
		query = func(params metricstore.BaseQueryParameters) (*metrics.MetricFamily, error) {
			return h.metricsReader.GetCallRates(ctx, &metricstore.CallRateQueryParameters{
				BaseQueryParameters: params,
			})
		}
	case types.MetricTypeErrorRate:
		output.Unit = types.MetricUnitFraction
		query = func(params metricstore.BaseQueryParameters) (*metrics.MetricFamily, error) {
			return h.metricsReader.GetErrorRates(ctx, &metricstore.ErrorRateQueryParameters{
				BaseQueryParameters: params,
			})
		}
	default:
		return nil, types.GetServiceMetricsOutput{}, fmt.Errorf(
			"invalid metric_type %q: must be one of %s, %s, %s",
			input.MetricType, types.MetricTypeLatency, types.MetricTypeCallRate, types.MetricTypeErrorRate,
		)
	}

	params, err := h.buildQueryParams(input)
	if err != nil {
		return nil, types.GetServiceMetricsOutput{}, err
	}
	family, err := query(params)
	if err != nil {
		return nil, types.GetServiceMetricsOutput{}, fmt.Errorf("failed to get %s metrics: %w", input.MetricType, err)
	}

	// Latency is reported in milliseconds. A family with any other unit, or
	// none, is rejected, because its values could be off by 1000x.
	scale := 1.0
	if input.MetricType == types.MetricTypeLatency {
		switch unit := family.GetUnit(); unit {
		case "ms":
		case "s":
			scale = 1000
		default:
			return nil, types.GetServiceMetricsOutput{}, fmt.Errorf("unsupported latency unit %q", unit)
		}
	}

	total := 0
	for _, metric := range family.GetMetrics() {
		total += len(metric.GetMetricPoints())
	}
	if total > h.maxDataPoints {
		return nil, types.GetServiceMetricsOutput{}, fmt.Errorf(
			"result has %d data points in %d series, max allowed %d; use a larger step, a shorter lookback, fewer services, or group_by_operation=false",
			total, len(family.GetMetrics()), h.maxDataPoints,
		)
	}
	output.Metrics = buildSeries(family, scale)
	return nil, output, nil
}

// buildQueryParams validates the input other than metric_type and quantile, and
// assembles the metricstore query parameters.
func (h *getServiceMetricsHandler) buildQueryParams(input types.GetServiceMetricsInput) (metricstore.BaseQueryParameters, error) {
	var zero metricstore.BaseQueryParameters
	if len(input.Services) == 0 {
		return zero, errors.New("at least one service is required")
	}

	endTime := time.Now()
	if input.EndTime != "" {
		t, err := parseTimeParam(input.EndTime)
		if err != nil {
			return zero, fmt.Errorf("invalid end_time: %w", err)
		}
		endTime = t
	}

	lookback, err := parsePositiveDuration("lookback", input.Lookback, defaultLookback)
	if err != nil {
		return zero, err
	}
	step, err := parsePositiveDuration("step", input.Step, defaultStep)
	if err != nil {
		return zero, err
	}
	// ClickHouse truncates the step to whole seconds.
	if step < time.Second || step%time.Second != 0 {
		return zero, fmt.Errorf("invalid step %q: must be a whole number of seconds, at least 1s", input.Step)
	}
	// Prometheus range queries include both ends, so a series can have lookback/step + 1 points.
	if points := int64(lookback/step) + 1; points > int64(h.maxDataPoints) {
		return zero, fmt.Errorf(
			"lookback %s at step %s exceeds maximum data points: requested %d, max allowed %d; use a larger step or a shorter lookback",
			lookback, step, points, h.maxDataPoints,
		)
	}
	ratePer := defaultRatePer

	spanKinds, err := normalizeSpanKinds(input.SpanKinds)
	if err != nil {
		return zero, err
	}

	return metricstore.BaseQueryParameters{
		ServiceNames:     input.Services,
		GroupByOperation: input.GroupByOperation,
		EndTime:          &endTime,
		Lookback:         &lookback,
		Step:             &step,
		RatePer:          &ratePer,
		SpanKinds:        spanKinds,
	}, nil
}

// parsePositiveDuration parses value as a Go duration, applying def when value
// is empty and rejecting non-positive results.
func parsePositiveDuration(name, value string, def time.Duration) (time.Duration, error) {
	if value == "" {
		return def, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid %s %q: must be positive", name, value)
	}
	return d, nil
}

// normalizeSpanKinds maps the accepted span kind names to the enum names the
// metricstore expects, defaulting to server, matching the HTTP API.
func normalizeSpanKinds(kinds []string) ([]string, error) {
	if len(kinds) == 0 {
		return []string{metrics.SpanKind_SPAN_KIND_SERVER.String()}, nil
	}
	normalized := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		mapped := jptrace.StringToProtoSpanKind(kind)
		if mapped == "" {
			return nil, fmt.Errorf("invalid span kind %q: must be one of unspecified, internal, server, client, producer, consumer", kind)
		}
		normalized = append(normalized, mapped)
	}
	return normalized, nil
}

// buildSeries converts a MetricFamily into the tool's output series. Non-finite
// gauge values become null: NaN is what the metricstore reports when the
// backend has no data for a timestamp, and +/-Inf can come out of quantile
// calculations; neither is JSON-encodable, and a fake number would be worse.
func buildSeries(family *metrics.MetricFamily, scale float64) []types.ServiceMetricSeries {
	series := []types.ServiceMetricSeries{}
	for _, metric := range family.GetMetrics() {
		s := types.ServiceMetricSeries{
			DataPoints: []types.MetricDataPoint{},
		}
		for _, label := range metric.GetLabels() {
			if label.Name == "service_name" {
				s.Services = append(s.Services, label.Value)
			}
			if label.Name == "operation" {
				s.OperationName = label.Value
			}
		}
		for _, point := range metric.GetMetricPoints() {
			ts := point.GetTimestamp()
			dp := types.MetricDataPoint{
				TimestampMs: ts.GetSeconds()*1000 + int64(ts.GetNanos())/1_000_000,
			}
			if gauge := point.GetGaugeValue(); gauge != nil {
				if v := gauge.GetDoubleValue(); !math.IsNaN(v) && !math.IsInf(v, 0) {
					v *= scale
					dp.Value = &v
				}
			}
			s.DataPoints = append(s.DataPoints, dp)
		}
		series = append(series, s)
	}
	return series
}
