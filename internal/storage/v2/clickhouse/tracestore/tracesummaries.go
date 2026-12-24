// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"fmt"
	"iter"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

// nativeTraceSummariesGate lets an operator return to the summaries computed by the query
// service without rolling the version back. While it is disabled, FindTraceSummaries reports
// summaries as unsupported, which is the signal for the query service to load the matching
// traces and summarize them itself.
var nativeTraceSummariesGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.clickhouse.nativeTraceSummaries",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"Computes trace summaries in ClickHouse, in statements that aggregate the spans of the "+
			"matching traces. A summary search returns the most recent matching traces. While "+
			"the gate is disabled, the query service loads the matching traces and computes "+
			"the summaries from them, and a search that matches more traces than its search "+
			"depth returns an arbitrary subset of them.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10588"),
)

// FindTraceSummaries returns the summaries of the most recent traces matching query, at most as
// many as the search depth, most recent first, in one PageChunk and with no token. For a query
// with Pagination the page size takes the place of the search depth, and a page token is an
// error. A summary covers every span of its trace, and not only the spans that match the query.
func (r *Reader) FindTraceSummaries(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error] {
	if !nativeTraceSummariesGate.IsEnabled() {
		return tracestore.UnsupportedTraceSummaries{}.FindTraceSummaries(ctx, query)
	}
	return func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
		chunk, err := r.searchTraceSummaries(ctx, query)
		if err != nil {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, err)
			return
		}
		yield(chunk, nil)
	}
}

func (r *Reader) searchTraceSummaries(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) (tracestore.PageChunk[[]tracestore.TraceSummary], error) {
	var chunk tracestore.PageChunk[[]tracestore.TraceSummary]
	query, err := query.ReplacePaginationWithDepth()
	if err != nil {
		return chunk, err
	}
	depth, err := r.searchDepth(query)
	if err != nil {
		return chunk, err
	}
	traceIDs, err := r.searchTraces(ctx, query, depth)
	if err != nil {
		return chunk, err
	}
	if len(traceIDs) == 0 {
		return chunk, nil
	}
	summaries, err := r.summarizeTraces(ctx, traceIDs)
	if err != nil {
		return chunk, err
	}
	chunk.Results = summaries
	return chunk, nil
}

// summarizeTraces returns the summary of each of the given traces, in the order given. A
// trace whose spans are gone by the time the summaries are computed has no summary.
func (r *Reader) summarizeTraces(ctx context.Context, traceIDs []tracestore.FoundTraceID) ([]tracestore.TraceSummary, error) {
	q := r.newSQLBuilder()
	q.WriteString(sql.SelectTraceSummaries)
	args := q.appendWhereTraces(traceIDs)
	q.appendClause("GROUP BY s.trace_id")
	summariesByTraceID := make(map[pcommon.TraceID]tracestore.TraceSummary, len(traceIDs))
	err := r.runStatement(ctx, statementTraceSummaries, q.String(), args, nil, func(rows driver.Rows) error {
		var row dbmodel.TraceSummary
		if err := rows.ScanStruct(&row); err != nil {
			return fmt.Errorf("failed to scan row: %w", err)
		}
		summary, err := traceSummaryFromRow(&row)
		if err != nil {
			return err
		}
		summariesByTraceID[summary.TraceID] = summary
		return nil
	})
	if err != nil {
		return nil, err
	}
	summaries := make([]tracestore.TraceSummary, 0, len(traceIDs))
	for _, trace := range traceIDs {
		if summary, ok := summariesByTraceID[trace.TraceID]; ok {
			summaries = append(summaries, summary)
		}
	}
	return summaries, nil
}

func traceSummaryFromRow(row *dbmodel.TraceSummary) (tracestore.TraceSummary, error) {
	id, err := jptrace.TraceIDFromString(row.TraceID)
	if err != nil {
		return tracestore.TraceSummary{}, fmt.Errorf("failed to decode trace ID: %w", err)
	}
	services := make([]tracestore.ServiceSummary, len(row.ServiceNames))
	for i, name := range row.ServiceNames {
		services[i] = tracestore.ServiceSummary{
			Name:           name,
			SpanCount:      spanCount(row.ServiceSpanCounts[i]),
			ErrorSpanCount: spanCount(row.ServiceErrorSpanCounts[i]),
		}
	}
	return tracestore.TraceSummary{
		TraceID:           id,
		RootServiceName:   row.RootServiceName,
		RootOperationName: row.RootOperationName,
		// The driver returns the time in the time zone of the server. The summary reports UTC,
		// as the timestamps of a loaded span do.
		MinStartTime:    row.MinStartTime.UTC(),
		MaxEndTime:      row.MaxEndTime.UTC(),
		SpanCount:       spanCount(row.SpanCount),
		ErrorSpanCount:  spanCount(row.ErrorSpanCount),
		OrphanSpanCount: spanCount(row.OrphanSpanCount),
		Services:        services,
	}, nil
}

func spanCount(count uint64) int {
	return int(count) //nolint:gosec // G115: a count of the spans of one trace fits in int
}
