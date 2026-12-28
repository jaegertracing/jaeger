// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import "time"

// TraceSummary represents a single row of the statement that summarizes traces from the
// ClickHouse `spans` table.
type TraceSummary struct {
	TraceID           string    `ch:"trace_id"`
	RootServiceName   string    `ch:"root_service_name"`
	RootOperationName string    `ch:"root_operation_name"`
	MinStartTime      time.Time `ch:"min_start_time"`
	MaxEndTime        time.Time `ch:"max_end_time"`
	SpanCount         uint64    `ch:"span_count"`
	ErrorSpanCount    uint64    `ch:"error_span_count"`
	OrphanSpanCount   uint64    `ch:"orphan_span_count"`
	// ServiceNames, ServiceSpanCounts and ServiceErrorSpanCounts have one entry per service of
	// the trace. The entries at the same index of the three slices describe the same service.
	ServiceNames           []string `ch:"service_names"`
	ServiceSpanCounts      []uint64 `ch:"service_span_counts"`
	ServiceErrorSpanCounts []uint64 `ch:"service_error_span_counts"`
}
