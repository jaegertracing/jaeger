// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package metricstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
)

var _ metricstore.Reader = (*Reader)(nil)

const (
	defaultLookback    = time.Hour
	defaultStepSeconds = uint64(60)
)

type Reader struct {
	conn driver.Conn
	// skipDeduplication leaves FINAL out of every query over the spans table, for a
	// table engine that does not support it.
	skipDeduplication bool
}

func NewReader(conn driver.Conn, skipDeduplication bool) *Reader {
	return &Reader{conn: conn, skipDeduplication: skipDeduplication}
}

func (r *Reader) GetLatencies(ctx context.Context, params *metricstore.LatenciesQueryParameters) (*metrics.MetricFamily, error) {
	base := params.BaseQueryParameters
	start, end := queryWindowUnixNano(base)
	step := stepSeconds(base)
	kinds := convertSpanKinds(base.SpanKinds)
	return r.queryMetrics(ctx, metricsQuery{
		baseName:  "service_latencies",
		opName:    "service_operation_latencies",
		baseDesc:  fmt.Sprintf("%.2fth quantile latency, grouped by service", params.Quantile),
		baseQuery: sql.SelectLatencies,
		opQuery:   sql.SelectLatenciesByOperation,
		args:      []any{step, params.Quantile, start, end, base.ServiceNames, kinds},
	}, base)
}

func (r *Reader) GetCallRates(ctx context.Context, params *metricstore.CallRateQueryParameters) (*metrics.MetricFamily, error) {
	base := params.BaseQueryParameters
	start, end := queryWindowUnixNano(base)
	step := stepSeconds(base)
	kinds := convertSpanKinds(base.SpanKinds)
	return r.queryMetrics(ctx, metricsQuery{
		baseName:  "service_call_rate",
		opName:    "service_operation_call_rate",
		baseDesc:  "calls/sec, grouped by service",
		baseQuery: sql.SelectCallRates,
		opQuery:   sql.SelectCallRatesByOperation,
		args:      []any{step, step, start, end, base.ServiceNames, kinds},
	}, base)
}

func (r *Reader) GetErrorRates(ctx context.Context, params *metricstore.ErrorRateQueryParameters) (*metrics.MetricFamily, error) {
	base := params.BaseQueryParameters
	start, end := queryWindowUnixNano(base)
	step := stepSeconds(base)
	kinds := convertSpanKinds(base.SpanKinds)
	return r.queryMetrics(ctx, metricsQuery{
		baseName:  "service_error_rate",
		opName:    "service_operation_error_rate",
		baseDesc:  "error rate, grouped by service",
		baseQuery: sql.SelectErrorRates,
		opQuery:   sql.SelectErrorRatesByOperation,
		args:      []any{step, start, end, base.ServiceNames, kinds},
	}, base)
}

// GetDimensions returns the set of pre-configured filterable dimensions.
// TODO(#7433): the ClickHouse metricstore does not yet support dimension
// filtering. Returning an empty slice tells the UI to hide the dropdowns.
func (*Reader) GetDimensions(context.Context) ([]metricstore.Dimension, error) {
	return nil, nil
}

type metricsQuery struct {
	baseName  string
	opName    string
	baseDesc  string
	baseQuery string
	opQuery   string
	args      []any
}

// queryMetrics executes a metrics query against ClickHouse and returns the
// result as a MetricFamily.
func (r *Reader) queryMetrics(
	ctx context.Context,
	cfg metricsQuery,
	params metricstore.BaseQueryParameters,
) (*metrics.MetricFamily, error) {
	if len(params.Filters) > 0 {
		return nil, fmt.Errorf("dimension filtering: %w", errors.ErrUnsupported)
	}
	name, desc := cfg.baseName, cfg.baseDesc
	query := cfg.baseQuery
	if params.GroupByOperation {
		name = cfg.opName
		desc += " & operation"
		query = cfg.opQuery
	}

	query = fmt.Sprintf(query, sql.FinalClause(!r.skipDeduplication))
	rows, err := r.conn.Query(ctx, query, cfg.args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query %s: %w", name, err)
	}
	return rowsToMetricFamily(rows, name, desc, params.GroupByOperation)
}

// metricsKey groups metric points by service (and optionally operation).
type metricsKey struct {
	ServiceName string
	Operation   string
}

// rowsToMetricFamily reads aggregated rows from ClickHouse and converts them to a MetricFamily.
// When groupByOperation is true, rows are expected to have 4 columns: (ts, service_name, name, val).
// Otherwise, rows have 3 columns: (ts, service_name, val).
func rowsToMetricFamily(rows driver.Rows, name, desc string, groupByOperation bool) (*metrics.MetricFamily, error) {
	defer rows.Close()

	// Collect points grouped by (service, operation).
	grouped := make(map[metricsKey][]*metrics.MetricPoint)
	for rows.Next() {
		var row metricsRow
		var err error
		if groupByOperation {
			err = rows.Scan(&row.Timestamp, &row.ServiceName, &row.Operation, &row.Value)
		} else {
			err = rows.Scan(&row.Timestamp, &row.ServiceName, &row.Value)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to scan metrics row: %w", err)
		}
		key := metricsKey{ServiceName: row.ServiceName}
		if groupByOperation {
			key.Operation = row.Operation
		}
		grouped[key] = append(grouped[key], row.toMetricPoint())
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating metrics rows: %w", err)
	}

	ms := make([]*metrics.Metric, 0, len(grouped))
	for key, points := range grouped {
		labels := []*metrics.Label{
			{Name: "service_name", Value: key.ServiceName},
		}
		if groupByOperation {
			labels = append(labels, &metrics.Label{Name: "operation", Value: key.Operation})
		}
		ms = append(ms, &metrics.Metric{
			Labels:       labels,
			MetricPoints: points,
		})
	}

	return &metrics.MetricFamily{
		Name:    name,
		Type:    metrics.MetricType_GAUGE,
		Help:    desc,
		Metrics: ms,
	}, nil
}

// queryWindowUnixNano extracts the start and end time from BaseQueryParameters, in the form
// that the statements bind.
func queryWindowUnixNano(p metricstore.BaseQueryParameters) (start, end int64) {
	endTime := time.Now()
	if p.EndTime != nil {
		endTime = *p.EndTime
	}
	lookback := defaultLookback
	if p.Lookback != nil {
		lookback = *p.Lookback
	}
	return sql.TimeBoundUnixNano(endTime.Add(-lookback)), sql.TimeBoundUnixNano(endTime)
}

// stepSeconds extracts the step duration in seconds from BaseQueryParameters.
func stepSeconds(p metricstore.BaseQueryParameters) uint64 {
	if p.Step != nil && *p.Step > 0 {
		s := *p.Step / time.Second
		if s < 1 {
			return 1
		}
		return uint64(s)
	}
	return defaultStepSeconds
}

func convertSpanKinds(kinds []string) []string {
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		// SpanKindUnspecified is stored as "" in ClickHouse (via jptrace.SpanKindToString).
		if k == "SPAN_KIND_UNSPECIFIED" {
			out = append(out, "")
			continue
		}
		converted := jptrace.ProtoSpanKindToString(k)
		if converted != "" {
			out = append(out, converted)
		}
	}
	return out
}
