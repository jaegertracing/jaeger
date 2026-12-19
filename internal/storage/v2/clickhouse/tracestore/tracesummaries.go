// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"fmt"
	"iter"
	"time"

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
			"matching traces, and pages a paginated summary search. While it is disabled, the "+
			"query service loads the matching traces and computes the summaries from them, and "+
			"a paginated summary search returns a single page.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10563"),
)

// traceIDPageSort orders the traces of a paginated trace search: the latest start time among
// the spans of a trace that match the query, most recent first, and then the trace ID
// (RFC 0014 §3.3).
var traceIDPageSort = []sortTerm{
	{
		column:         columnStartTime,
		descending:     true,
		isGroupMaximum: true,
	},
	{
		column: columnTraceID,
	},
}

// traceIDPageRow is a row of the statement that pages the trace IDs. It holds the values of
// the terms of traceIDPageSort, in their order.
type traceIDPageRow struct {
	latestStartTime time.Time
	traceID         string
}

// FindTraceSummaries returns the summaries of the traces matching query as one chunk: a page
// in the order of traceIDPageSort for a query with Pagination, and otherwise the traces that
// FindTraces returns. A summary covers every span of its trace, and not only the spans that
// match the query.
func (r *Reader) FindTraceSummaries(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error] {
	if !nativeTraceSummariesGate.IsEnabled() {
		return tracestore.UnsupportedTraceSummaries{}.FindTraceSummaries(ctx, query)
	}
	return func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
		chunk, err := r.findTraceSummaryChunk(ctx, query)
		if err != nil {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, err)
			return
		}
		yield(chunk, nil)
	}
}

// findTraceSummaryChunk runs the search in three statements, as FindTraces does: the trace IDs,
// their global time bounds, and the summary of each trace within its own bounds.
func (r *Reader) findTraceSummaryChunk(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) (tracestore.PageChunk[[]tracestore.TraceSummary], error) {
	var emptyChunk, chunk tracestore.PageChunk[[]tracestore.TraceSummary]
	var traceIDs []tracestore.FoundTraceID
	var err error
	if query.Pagination == nil {
		traceIDs, err = r.queryCandidateTraceIDs(ctx, query)
	} else {
		traceIDs, chunk.NextPageToken, err = r.findTraceIDPage(ctx, query)
	}
	if err != nil {
		return emptyChunk, err
	}
	if len(traceIDs) == 0 {
		return chunk, nil
	}
	if traceIDs, err = r.attachTraceBounds(ctx, traceIDs); err != nil {
		return emptyChunk, err
	}
	if chunk.Results, err = r.summarizeTraces(ctx, traceIDs); err != nil {
		return emptyChunk, err
	}
	return chunk, nil
}

// findTraceIDPage returns one page of the IDs of the traces matching query, in the order of
// traceIDPageSort, with the token that resumes the search after them.
func (r *Reader) findTraceIDPage(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) ([]tracestore.FoundTraceID, tracestore.PageToken, error) {
	// The page size replaces the search depth as the bound on the traces returned, so the
	// maximum search depth bounds it too.
	maxPageSize := min(tracestore.MaxPageSize, r.config.MaxSearchDepth)
	page, err := newPageRequest(query.Fingerprint, *query.Pagination, traceIDPageSort, maxPageSize)
	if err != nil {
		return nil, "", err
	}
	q, args, err := r.buildFindTraceIDPageQuery(ctx, query, page)
	if err != nil {
		return nil, "", fmt.Errorf("failed to build query: %w", err)
	}
	var pageRows []traceIDPageRow
	err = r.runStatement(ctx, statementTraceIDPage, q.String(), args, q.attributeComparisons, func(rows driver.Rows) error {
		var row traceIDPageRow
		if err := rows.Scan(&row.latestStartTime, &row.traceID); err != nil {
			return fmt.Errorf("failed to scan row: %w", err)
		}
		pageRows = append(pageRows, row)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	pageRows, token, err := cutPage(page, pageRows, func(row traceIDPageRow) sortCursor {
		return sortCursor{row.latestStartTime.UnixNano(), row.traceID}
	})
	if err != nil {
		return nil, "", err
	}
	traceIDs := make([]tracestore.FoundTraceID, len(pageRows))
	for i, row := range pageRows {
		if traceIDs[i].TraceID, err = jptrace.TraceIDFromString(row.traceID); err != nil {
			return nil, "", fmt.Errorf("failed to decode trace ID: %w", err)
		}
	}
	return traceIDs, token, nil
}

// buildFindTraceIDPageQuery selects the sort values of the traces that have a span matching
// the query. The continuation is a HAVING condition, because a condition on the span rows
// would drop the latest spans of a trace that an earlier page returned and return the trace
// again. It returns the builder, which holds the statement and its attribute comparisons.
func (r *Reader) buildFindTraceIDPageQuery(
	ctx context.Context,
	query tracestore.TraceQueryParams,
	page pageRequest,
) (*sqlBuilder, []any, error) {
	q := r.newSQLBuilder()
	q.WriteString("SELECT ")
	for i, term := range page.sort {
		if i > 0 {
			q.WriteString(", ")
		}
		q.WriteString(term.expressionSQL())
	}
	q.appendClause("FROM spans s")
	q.appendClause("WHERE 1=1")
	args, err := r.appendTraceSearchConditions(ctx, q, query)
	if err != nil {
		return nil, nil, err
	}
	q.appendClause("GROUP BY s.trace_id")
	if page.after != nil {
		q.appendClause("HAVING ")
		args = q.appendContinuation(args, page.sort, page.after)
	}
	q.appendOrderBy(page.sort)
	q.appendClause("LIMIT ?")
	args = append(args, page.rowLimit())
	return q, args, nil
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
		// The driver returns a time in the zone of the server, and a span's timestamp reads
		// back in UTC.
		MinStartTime:    row.MinStartTime.UTC(),
		MaxEndTime:      row.MaxEndTime.UTC(),
		SpanCount:       spanCount(row.SpanCount),
		ErrorSpanCount:  spanCount(row.ErrorSpanCount),
		OrphanSpanCount: spanCount(row.OrphanSpanCount),
		Services:        services,
	}, nil
}

// spanCount converts a count that ClickHouse returns as UInt64 to the type of the summary.
func spanCount(count uint64) int {
	return int(count) //nolint:gosec // G115: a count of the spans of one trace fits in int
}
