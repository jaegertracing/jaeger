// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore/spanstoremetrics"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

type Writer struct {
	conn         driver.Conn
	layout       AttributeLayout
	writeMetrics *spanstoremetrics.WriteMetrics
	// hasSpanHash reports whether the spans table has the span_hash column. When it does
	// not, the writer omits the hash value from inserts so that writes to a legacy table
	// that predates the idempotent-write migration still succeed.
	hasSpanHash bool
}

// NewWriter returns a new Writer instance that uses the given ClickHouse connection
// to write trace data into a spans table of the given attribute layout.
//
// The provided connection is used for writing traces.
// This connection should not have instrumentation enabled to avoid recursively generating traces.
//
// hasSpanHash reports whether the spans table has the span_hash column. When it does not,
// the writer omits the hash value from inserts so that writes to a legacy table that
// predates the idempotent-write migration still succeed.
func NewWriter(conn driver.Conn, layout AttributeLayout, writeMetrics *spanstoremetrics.WriteMetrics, hasSpanHash bool) *Writer {
	return &Writer{
		conn:         conn,
		layout:       layout,
		writeMetrics: writeMetrics,
		hasSpanHash:  hasSpanHash,
	}
}

func (w *Writer) WriteTraces(ctx context.Context, td ptrace.Traces) (err error) {
	start := time.Now()
	defer func() {
		w.writeMetrics.Emit(err, time.Since(start))
	}()
	insertSQL := w.layout.insertSpanSQL()
	if !w.hasSpanHash {
		insertSQL = w.layout.insertSpanSQLNoHash()
	}
	batch, err := w.conn.PrepareBatch(ctx, insertSQL)
	if err != nil {
		return fmt.Errorf("failed to prepare batch: %w", err)
	}
	defer batch.Close()
	for _, rs := range td.ResourceSpans().All() {
		for _, ss := range rs.ScopeSpans().All() {
			for _, span := range ss.Spans().All() {
				sr := dbmodel.ToRow(rs.Resource(), ss.Scope(), span)
				// The values follow the order of the columns in the insert statement.
				values := []any{
					sr.ID,
					sr.TraceID,
					sr.TraceState,
					sr.ParentSpanID,
					sr.Name,
					sr.Kind,
					sr.StartTime,
					sr.StatusCode,
					sr.StatusMessage,
					sr.Duration,
				}
				values = w.layout.bindAttributes(values, sr.Attributes)
				values = append(values, sr.EventNames, sr.EventTimestamps)
				values = w.layout.bindAttributes2D(values, sr.EventAttributes)
				values = append(values, sr.LinkTraceIDs, sr.LinkSpanIDs, sr.LinkTraceStates)
				values = w.layout.bindAttributes2D(values, sr.LinkAttributes)
				values = append(values, sr.ServiceName)
				values = w.layout.bindAttributes(values, sr.ResourceAttributes)
				values = append(values, sr.ScopeName, sr.ScopeVersion)
				values = w.layout.bindAttributes(values, sr.ScopeAttributes)
				// span_hash identifies the span by content, so a retried write
				// collapses in the ReplacingMergeTree instead of adding a row.
				if w.hasSpanHash {
					spanHash := sr.Hash()
					values = append(values, string(spanHash[:]))
				}
				if err = batch.Append(values...); err != nil {
					return fmt.Errorf("failed to append span to batch: %w", err)
				}
			}
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("failed to send batch: %w", err)
	}
	return nil
}
