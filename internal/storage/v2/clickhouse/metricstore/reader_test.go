// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package metricstore

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
)

func ptr[T any](v T) *T { return &v }

var testQueryParams = metricstore.BaseQueryParameters{
	ServiceNames: []string{"frontend"},
	EndTime:      ptr(time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)),
	Lookback:     ptr(time.Hour),
	Step:         ptr(time.Minute),
	SpanKinds:    []string{"SPAN_KIND_SERVER"},
}

func scanMetricsRowFn(dest any, src metricsRow) error {
	d := dest.([]any)
	*d[0].(*time.Time) = src.Timestamp
	*d[1].(*string) = src.ServiceName
	*d[2].(*float64) = src.Value
	return nil
}

func scanMetricsRowWithOpFn(dest any, src metricsRow) error {
	d := dest.([]any)
	*d[0].(*time.Time) = src.Timestamp
	*d[1].(*string) = src.ServiceName
	*d[2].(*string) = src.Operation
	*d[3].(*float64) = src.Value
	return nil
}

type testCase struct {
	name      string // e.g. "Latencies"
	baseQuery string // SQL query for base case
	opQuery   string // SQL query for GroupByOperation case
	baseName  string // expected MetricFamily.Name for base case
	opName    string // expected MetricFamily.Name for GroupByOperation case
	queryFn   func(*testing.T, *Reader, metricstore.BaseQueryParameters) (*metrics.MetricFamily, error)
	// argsBeforeWindow are the arguments that the statement takes before its time bounds, for
	// testQueryParams.
	argsBeforeWindow []any
}

var testCases = []testCase{
	{
		name:      "Latencies",
		baseQuery: sql.SelectLatencies,
		opQuery:   sql.SelectLatenciesByOperation,
		baseName:  "service_latencies",
		opName:    "service_operation_latencies",
		queryFn: func(t *testing.T, r *Reader, base metricstore.BaseQueryParameters) (*metrics.MetricFamily, error) {
			return r.GetLatencies(t.Context(), &metricstore.LatenciesQueryParameters{
				BaseQueryParameters: base,
				Quantile:            0.95,
			})
		},
		argsBeforeWindow: []any{int64(60), 0.95},
	},
	{
		name:      "CallRates",
		baseQuery: sql.SelectCallRates,
		opQuery:   sql.SelectCallRatesByOperation,
		baseName:  "service_call_rate",
		opName:    "service_operation_call_rate",
		queryFn: func(t *testing.T, r *Reader, base metricstore.BaseQueryParameters) (*metrics.MetricFamily, error) {
			return r.GetCallRates(t.Context(), &metricstore.CallRateQueryParameters{
				BaseQueryParameters: base,
			})
		},
		argsBeforeWindow: []any{int64(60), int64(60)},
	},
	{
		name:      "ErrorRates",
		baseQuery: sql.SelectErrorRates,
		opQuery:   sql.SelectErrorRatesByOperation,
		baseName:  "service_error_rate",
		opName:    "service_operation_error_rate",
		queryFn: func(t *testing.T, r *Reader, base metricstore.BaseQueryParameters) (*metrics.MetricFamily, error) {
			return r.GetErrorRates(t.Context(), &metricstore.ErrorRateQueryParameters{
				BaseQueryParameters: base,
			})
		},
		argsBeforeWindow: []any{int64(60)},
	},
}

func TestMetricStore_SingleService(t *testing.T) {
	ts := time.Date(2025, 1, 1, 11, 30, 0, 0, time.UTC)
	for _, mt := range testCases {
		t.Run(mt.name, func(t *testing.T) {
			driver := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					mt.baseQuery: {
						Rows: &clickhousetest.Rows[metricsRow]{
							Data:   []metricsRow{{Timestamp: ts, ServiceName: "frontend", Value: 1.5}},
							ScanFn: scanMetricsRowFn,
						},
					},
				},
			}
			result, err := mt.queryFn(t, NewReader(driver), testQueryParams)
			require.NoError(t, err)
			require.Equal(t, mt.baseName, result.Name)
			require.Len(t, result.Metrics, 1)
			require.Len(t, result.Metrics[0].Labels, 1)
			assert.Equal(t, "service_name", result.Metrics[0].Labels[0].Name)
			assert.Equal(t, "frontend", result.Metrics[0].Labels[0].Value)
			require.Len(t, result.Metrics[0].MetricPoints, 1)
			assert.InDelta(t, 1.5, result.Metrics[0].MetricPoints[0].GetGaugeValue().GetDoubleValue(), 0.001)
		})
	}
}

func TestMetricStore_MultipleServicesAndBuckets(t *testing.T) {
	// Mocked bucket-start rows for [11:30:00, 11:30:30) and the partial bucket [11:30:30, 11:31:00) ending past EndTime.
	ts1 := time.Date(2025, 1, 1, 11, 30, 0, 0, time.UTC)
	ts2 := ts1.Add(30 * time.Second)
	for _, mt := range testCases {
		t.Run(mt.name, func(t *testing.T) {
			driver := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					mt.baseQuery: {
						Rows: &clickhousetest.Rows[metricsRow]{
							Data: []metricsRow{
								{Timestamp: ts1, ServiceName: "frontend", Value: 10.0},
								{Timestamp: ts2, ServiceName: "frontend", Value: 20.0},
								{Timestamp: ts1, ServiceName: "backend", Value: 5.0},
							},
							ScanFn: scanMetricsRowFn,
						},
					},
				},
			}
			params := testQueryParams
			params.ServiceNames = []string{"frontend", "backend"}
			params.Step = ptr(30 * time.Second)
			params.EndTime = ptr(ts2.Add(15 * time.Second))
			result, err := mt.queryFn(t, NewReader(driver), params)
			require.NoError(t, err)
			require.Equal(t, mt.baseName, result.Name)
			require.Len(t, result.Metrics, 2)

			byService := make(map[string]*metrics.Metric, len(result.Metrics))
			for _, m := range result.Metrics {
				require.Len(t, m.Labels, 1)
				assert.Equal(t, "service_name", m.Labels[0].Name)
				byService[m.Labels[0].Value] = m
			}

			fe := byService["frontend"]
			require.Len(t, fe.MetricPoints, 2)
			assert.Equal(t, &types.Timestamp{Seconds: ts2.Unix()}, fe.MetricPoints[0].Timestamp)
			assert.Equal(t, &types.Timestamp{Seconds: ts2.Add(30 * time.Second).Unix()}, fe.MetricPoints[1].Timestamp)
			assert.InDelta(t, 10.0, fe.MetricPoints[0].GetGaugeValue().GetDoubleValue(), 0.001)
			assert.InDelta(t, 20.0, fe.MetricPoints[1].GetGaugeValue().GetDoubleValue(), 0.001)

			be := byService["backend"]
			require.Len(t, be.MetricPoints, 1)
			assert.Equal(t, &types.Timestamp{Seconds: ts2.Unix()}, be.MetricPoints[0].Timestamp)
			assert.InDelta(t, 5.0, be.MetricPoints[0].GetGaugeValue().GetDoubleValue(), 0.001)
		})
	}
}

func TestMetricStore_GroupByOperation(t *testing.T) {
	ts1 := time.Date(2025, 1, 1, 11, 30, 0, 0, time.UTC)
	ts2 := time.Date(2025, 1, 1, 11, 31, 0, 0, time.UTC)
	for _, mt := range testCases {
		t.Run(mt.name, func(t *testing.T) {
			driver := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					mt.opQuery: {
						Rows: &clickhousetest.Rows[metricsRow]{
							Data: []metricsRow{
								{Timestamp: ts1, ServiceName: "frontend", Operation: "GET /api", Value: 100.0},
								{Timestamp: ts1, ServiceName: "frontend", Operation: "POST /api", Value: 250.0},
								{Timestamp: ts2, ServiceName: "frontend", Operation: "GET /api", Value: 120.0},
							},
							ScanFn: scanMetricsRowWithOpFn,
						},
					},
				},
			}
			params := testQueryParams
			params.GroupByOperation = true
			result, err := mt.queryFn(t, NewReader(driver), params)
			require.NoError(t, err)
			require.Equal(t, mt.opName, result.Name)
			require.Len(t, result.Metrics, 2)

			byOp := make(map[string]*metrics.Metric, len(result.Metrics))
			for _, m := range result.Metrics {
				require.Len(t, m.Labels, 2)
				assert.Equal(t, "service_name", m.Labels[0].Name)
				assert.Equal(t, "frontend", m.Labels[0].Value)
				assert.Equal(t, "operation", m.Labels[1].Name)
				byOp[m.Labels[1].Value] = m
			}

			getAPI := byOp["GET /api"]
			require.Len(t, getAPI.MetricPoints, 2)
			assert.Equal(t, &types.Timestamp{Seconds: ts2.Unix()}, getAPI.MetricPoints[0].Timestamp)
			assert.Equal(t, &types.Timestamp{Seconds: ts2.Add(time.Minute).Unix()}, getAPI.MetricPoints[1].Timestamp)
			assert.InDelta(t, 100.0, getAPI.MetricPoints[0].GetGaugeValue().GetDoubleValue(), 0.001)
			assert.InDelta(t, 120.0, getAPI.MetricPoints[1].GetGaugeValue().GetDoubleValue(), 0.001)

			postAPI := byOp["POST /api"]
			require.Len(t, postAPI.MetricPoints, 1)
			assert.Equal(t, &types.Timestamp{Seconds: ts2.Unix()}, postAPI.MetricPoints[0].Timestamp)
			assert.InDelta(t, 250.0, postAPI.MetricPoints[0].GetGaugeValue().GetDoubleValue(), 0.001)
		})
	}
}

func TestMetricStore_BindsWindowAsUnixNanoseconds(t *testing.T) {
	for _, mt := range testCases {
		for _, groupByOperation := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/groupByOperation=%t", mt.name, groupByOperation), func(t *testing.T) {
				driver := &clickhousetest.Driver{
					QueryResponses: map[string]*clickhousetest.QueryResponse{
						mt.baseQuery: {
							Rows: &clickhousetest.Rows[metricsRow]{},
						},
						mt.opQuery: {
							Rows: &clickhousetest.Rows[metricsRow]{},
						},
					},
				}
				params := testQueryParams
				params.EndTime = ptr(time.Date(2025, 1, 1, 12, 0, 10, 800000000, time.UTC))
				params.Lookback = ptr(400 * time.Millisecond)
				params.GroupByOperation = groupByOperation
				_, err := mt.queryFn(t, NewReader(driver), params)
				require.NoError(t, err)

				require.Len(t, driver.RecordedQueries, 1)
				assert.Contains(t, driver.RecordedQueries[0], "start_time >= fromUnixTimestamp64Nano(?)")
				assert.Contains(t, driver.RecordedQueries[0], "start_time < fromUnixTimestamp64Nano(?)")
				expectedArgs := append(
					slices.Clone(mt.argsBeforeWindow),
					int64(1735732810400000000),
					int64(1735732810800000000),
					[]string{"frontend"},
					[]string{"server"},
				)
				assert.Equal(t, [][]any{expectedArgs}, driver.RecordedArgs)
			})
		}
	}
}

// Without an end time and a lookback the window is the last hour.
func TestQueryWindowUnixNano_Defaults(t *testing.T) {
	before := time.Now()
	start, end := queryWindowUnixNano(metricstore.BaseQueryParameters{})
	after := time.Now()

	assert.GreaterOrEqual(t, end, before.UnixNano())
	assert.LessOrEqual(t, end, after.UnixNano())
	assert.Equal(t, defaultLookback.Nanoseconds(), end-start)
}

func TestMetricStore_ClampsWindowOutsideUnixNanoRange(t *testing.T) {
	for _, mt := range testCases {
		t.Run(mt.name, func(t *testing.T) {
			driver := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					mt.baseQuery: {
						Rows: &clickhousetest.Rows[metricsRow]{},
					},
				},
			}
			params := testQueryParams
			params.EndTime = ptr(time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC))
			_, err := mt.queryFn(t, NewReader(driver), params)
			require.NoError(t, err)

			expectedArgs := append(
				slices.Clone(mt.argsBeforeWindow),
				int64(math.MaxInt64),
				int64(math.MaxInt64),
				[]string{"frontend"},
				[]string{"server"},
			)
			assert.Equal(t, [][]any{expectedArgs}, driver.RecordedArgs)
		})
	}
}

func TestMetricStore_Errors(t *testing.T) {
	errorTests := []struct {
		name     string
		response *clickhousetest.QueryResponse
		err      string
	}{
		{
			name:     "query error",
			response: &clickhousetest.QueryResponse{Err: assert.AnError},
			err:      "failed to query",
		},
		{
			name: "scan error",
			response: &clickhousetest.QueryResponse{
				Rows: &clickhousetest.Rows[metricsRow]{
					Data:    []metricsRow{{ServiceName: "frontend"}},
					ScanErr: assert.AnError,
				},
			},
			err: "failed to scan metrics row",
		},
		{
			name: "rows error",
			response: &clickhousetest.QueryResponse{
				Rows: &clickhousetest.Rows[metricsRow]{
					Data:    []metricsRow{},
					RowsErr: assert.AnError,
				},
			},
			err: "error iterating metrics rows",
		},
	}
	for _, mt := range testCases {
		t.Run(mt.name, func(t *testing.T) {
			for _, tt := range errorTests {
				t.Run(tt.name, func(t *testing.T) {
					t.Cleanup(tt.response.Reset)
					driver := &clickhousetest.Driver{
						QueryResponses: map[string]*clickhousetest.QueryResponse{
							mt.baseQuery: tt.response,
						},
					}
					_, err := mt.queryFn(t, NewReader(driver), testQueryParams)
					require.ErrorContains(t, err, tt.err)
				})
			}
		})
	}
}

func TestMetricStore_TimestampUsesNormalizedStep(t *testing.T) {
	ts := time.Date(2025, 1, 1, 11, 30, 0, 0, time.UTC)
	tests := []struct {
		name     string
		step     *time.Duration
		wantStep int64
	}{
		{name: "nil step uses default", step: nil, wantStep: defaultStepSeconds},
		{name: "zero step uses default", step: ptr(time.Duration(0)), wantStep: defaultStepSeconds},
		{name: "negative step uses default", step: ptr(-5 * time.Second), wantStep: defaultStepSeconds},
		{name: "sub-second step clamped to 1s", step: ptr(500 * time.Millisecond), wantStep: 1},
		{name: "fractional step truncated to whole seconds", step: ptr(2500 * time.Millisecond), wantStep: 2},
	}
	for _, mt := range testCases {
		for _, tt := range tests {
			t.Run(mt.name+"/"+tt.name, func(t *testing.T) {
				driver := &clickhousetest.Driver{
					QueryResponses: map[string]*clickhousetest.QueryResponse{
						mt.baseQuery: {
							Rows: &clickhousetest.Rows[metricsRow]{
								Data:   []metricsRow{{Timestamp: ts, ServiceName: "frontend", Value: 1.5}},
								ScanFn: scanMetricsRowFn,
							},
						},
					},
				}
				params := testQueryParams
				params.Step = tt.step
				result, err := mt.queryFn(t, NewReader(driver), params)
				require.NoError(t, err)
				require.Len(t, driver.RecordedArgs, 1)
				assert.Equal(t, tt.wantStep, driver.RecordedArgs[0][0])
				require.Len(t, result.Metrics, 1)
				require.Len(t, result.Metrics[0].MetricPoints, 1)
				wantTS := ts.Add(time.Duration(tt.wantStep) * time.Second)
				assert.Equal(t, &types.Timestamp{Seconds: wantTS.Unix()}, result.Metrics[0].MetricPoints[0].Timestamp)
			})
		}
	}
}

func TestStepSeconds(t *testing.T) {
	tests := []struct {
		name string
		step *time.Duration
		want int64
	}{
		{
			name: "nil step returns default",
			step: nil,
			want: defaultStepSeconds,
		},
		{
			name: "normal step",
			step: ptr(30 * time.Second),
			want: 30,
		},
		{
			name: "sub-second step clamped to 1",
			step: ptr(500 * time.Millisecond),
			want: 1,
		},
		{
			name: "zero step returns default",
			step: ptr(time.Duration(0)),
			want: defaultStepSeconds,
		},
		{
			name: "negative step returns default",
			step: ptr(-5 * time.Second),
			want: defaultStepSeconds,
		},
		{
			name: "one second step",
			step: ptr(time.Second),
			want: 1,
		},
		{
			name: "fractional seconds truncated",
			step: ptr(2500 * time.Millisecond),
			want: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := metricstore.BaseQueryParameters{Step: tt.step}
			assert.Equal(t, tt.want, stepSeconds(p))
		})
	}
}

func TestFiltersUnsupported(t *testing.T) {
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			params := testQueryParams
			params.Filters = map[string]string{"deployment.environment": "prod"}
			// A nil connection ensures no query can be sent to storage.
			got, err := tc.queryFn(t, NewReader(nil), params)
			require.ErrorIs(t, err, errors.ErrUnsupported)
			assert.Nil(t, got)
		})
	}
}

func TestGetDimensions(t *testing.T) {
	r := NewReader(nil)
	dims, err := r.GetDimensions(t.Context())
	require.NoError(t, err)
	assert.Nil(t, dims)
}

func TestConvertSpanKinds(t *testing.T) {
	tests := []struct {
		name  string
		kinds []string
		want  []string
	}{
		{
			name:  "server",
			kinds: []string{"SPAN_KIND_SERVER"},
			want:  []string{"server"},
		},
		{
			name:  "multiple kinds",
			kinds: []string{"SPAN_KIND_SERVER", "SPAN_KIND_CLIENT"},
			want:  []string{"server", "client"},
		},
		{
			name:  "unspecified maps to empty string",
			kinds: []string{"SPAN_KIND_UNSPECIFIED"},
			want:  []string{""},
		},
		{
			name:  "empty input",
			kinds: []string{},
			want:  []string{},
		},
		{
			name:  "unknown kind is skipped",
			kinds: []string{"SPAN_KIND_SERVER", "INVALID_KIND"},
			want:  []string{"server"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, convertSpanKinds(tt.kinds))
		})
	}
}
