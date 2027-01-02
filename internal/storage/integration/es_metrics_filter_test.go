// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	esmetrics "github.com/jaegertracing/jaeger/internal/storage/metricstore/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	esv2 "github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

const (
	metricsFilterService   = "metrics-filter-service"
	metricsFilterDimension = "deployment.environment"
)

// metricsFilterEnvironments differ in every metric, so that a filter that is ignored, or
// applied to only a part of a query, changes a result.
var metricsFilterEnvironments = []struct {
	name     string
	spans    int
	errors   int
	duration time.Duration
}{
	{name: "prod", spans: 120, errors: 12, duration: 10 * time.Millisecond},
	{name: "staging", spans: 60, errors: 24, duration: 100 * time.Millisecond},
}

// TestElasticsearchStorage_MetricsFilter checks the SPM dimension filters (RFC 0021) on spans
// that the trace writer stored, for every place where an attribute can be stored.
func TestElasticsearchStorage_MetricsFilter(t *testing.T) {
	SkipUnlessEnv(t, StorageElasticsearch, StorageOpenSearch)
	t.Cleanup(func() {
		testutils.VerifyGoLeaksOnce(t)
	})
	require.NoError(t, healthCheck(getESHttpClient(t)))

	for _, allTagsAsFields := range []bool{false, true} {
		for _, onResource := range []bool{false, true} {
			t.Run(fmt.Sprintf("allTagsAsFields=%t,onResource=%t", allTagsAsFields, onResource), func(t *testing.T) {
				testMetricsFilter(t, allTagsAsFields, onResource)
			})
		}
	}
}

func testMetricsFilter(t *testing.T, allTagsAsFields, onResource bool) {
	s := &ESStorageIntegration{}
	s.initializeES(t, allTagsAsFields)
	t.Cleanup(func() { s.esCleanUp(t) })

	now := time.Now()
	require.NoError(t, s.TraceWriter.WriteTraces(t.Context(), metricsFilterTraces(now.Add(-2*time.Minute), onResource)))

	reader := newFilteredMetricsReader(t)
	lookback, step, ratePer := 5*time.Minute, 10*time.Second, time.Minute
	query := func(environment string) metricstore.BaseQueryParameters {
		params := metricstore.BaseQueryParameters{
			ServiceNames: []string{metricsFilterService},
			SpanKinds:    []string{"SPAN_KIND_SERVER"},
			EndTime:      &now,
			Lookback:     &lookback,
			Step:         &step,
			RatePer:      &ratePer,
		}
		if environment != "" {
			params.Filters = map[string]string{metricsFilterDimension: environment}
		}
		return params
	}

	found := s.waitForCondition(t, func(t *testing.T) bool {
		calls, err := reader.GetCallRates(t.Context(), &metricstore.CallRateQueryParameters{BaseQueryParameters: query("")})
		require.NoError(t, err)
		values := metricValues(calls)
		return len(values) == 1 && values[0] == 3
	})
	require.True(t, found, "all spans must become searchable")

	tests := []struct {
		name        string
		environment string
		calls       []float64
		errors      []float64
		latencies   []float64 // nil when the test does not check them
	}{
		{name: "no filter", calls: []float64{3}, errors: []float64{0.2}},
		{name: "prod", environment: "prod", calls: []float64{2}, errors: []float64{0.1}, latencies: []float64{10}},
		{name: "staging", environment: "staging", calls: []float64{1}, errors: []float64{0.4}, latencies: []float64{100}},
		{name: "a value is not a pattern", environment: "pr.d", latencies: []float64{}},
		{name: "event attributes are not searched", environment: "event-only", latencies: []float64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := query(tt.environment)
			calls, err := reader.GetCallRates(t.Context(), &metricstore.CallRateQueryParameters{BaseQueryParameters: params})
			require.NoError(t, err)
			assertMetricValues(t, tt.calls, calls)

			errorRates, err := reader.GetErrorRates(t.Context(), &metricstore.ErrorRateQueryParameters{BaseQueryParameters: params})
			require.NoError(t, err)
			assertMetricValues(t, tt.errors, errorRates)

			latencies, err := reader.GetLatencies(t.Context(), &metricstore.LatenciesQueryParameters{BaseQueryParameters: params, Quantile: 0.95})
			require.NoError(t, err)
			if tt.latencies != nil {
				assertMetricValues(t, tt.latencies, latencies)
			}
		})
	}
}

func newFilteredMetricsReader(t *testing.T) metricstore.Reader {
	cfg := esmetrics.Configuration{
		Configuration: esv2.DefaultConfig(),
		ExtraDimensions: []metricstore.Dimension{{
			Name:   metricsFilterDimension,
			Values: []string{"prod", "staging", "pr.d", "event-only"},
		}},
	}
	cfg.Indices.IndexPrefix = indexPrefix
	f, err := esmetrics.NewFactory(context.Background(), cfg, telemetry.NoopSettings(), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, f.Close())
	})
	reader, err := f.CreateMetricsReader()
	require.NoError(t, err)
	return reader
}

// metricsFilterTraces starts every span at the same time, so that they all fall into one
// bucket of the date histogram and the rates have one exact value.
func metricsFilterTraces(start time.Time, onResource bool) ptrace.Traces {
	traces := ptrace.NewTraces()
	id := uint64(0)
	for _, environment := range metricsFilterEnvironments {
		resourceSpans := traces.ResourceSpans().AppendEmpty()
		resourceSpans.Resource().Attributes().PutStr("service.name", metricsFilterService)
		if onResource {
			resourceSpans.Resource().Attributes().PutStr(metricsFilterDimension, environment.name)
		}
		spans := resourceSpans.ScopeSpans().AppendEmpty().Spans()
		for i := range environment.spans {
			id++
			var traceID pcommon.TraceID
			var spanID pcommon.SpanID
			binary.BigEndian.PutUint64(traceID[8:], id)
			binary.BigEndian.PutUint64(spanID[:], id)
			span := spans.AppendEmpty()
			span.SetTraceID(traceID)
			span.SetSpanID(spanID)
			span.SetName("operation")
			span.SetKind(ptrace.SpanKindServer)
			span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
			span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(environment.duration)))
			if i < environment.errors {
				span.Status().SetCode(ptrace.StatusCodeError)
			}
			if !onResource {
				span.Attributes().PutStr(metricsFilterDimension, environment.name)
			}
			event := span.Events().AppendEmpty()
			event.SetName("event")
			event.Attributes().PutStr(metricsFilterDimension, "event-only")
		}
	}
	return traces
}

// metricValues returns the points that hold a value, across all metrics of the family.
func metricValues(family *metrics.MetricFamily) []float64 {
	var values []float64
	for _, metric := range family.Metrics {
		for _, point := range metric.MetricPoints {
			if value := point.GetGaugeValue().GetDoubleValue(); !math.IsNaN(value) {
				values = append(values, value)
			}
		}
	}
	return values
}

func assertMetricValues(t *testing.T, want []float64, family *metrics.MetricFamily) {
	t.Helper()
	got := metricValues(family)
	require.Len(t, got, len(want), "%s: %v", family.Name, got)
	for i := range want {
		assert.InDelta(t, want[i], got[i], 0.001, family.Name)
	}
}
