// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/cache"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

const (
	tracerName = "chtracestore.Reader"

	// readRowsAttribute and readBytesAttribute are the span attributes that hold what
	// ClickHouse read to answer the statement of the span.
	readRowsAttribute  = "clickhouse.read_rows"
	readBytesAttribute = "clickhouse.read_bytes"

	// maxQueryTextBytes limits the statement text on a span. The text of the trace_spans
	// statement grows with the search depth, to about 1 MB at a depth of 10,000.
	maxQueryTextBytes = 16 * 1024
)

var _ tracestore.Reader = (*Reader)(nil)

// traceIDPageSort is the order of the traces in a trace summary search. The traces are
// ordered by the latest start time among the spans of a trace that match the query, most
// recent first, and then by the trace ID (RFC 0014 §3.3).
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

// traceIDPageRow is one row returned by sql.SelectTraceIDPage: the latest start time among the
// matching spans of a trace, and the trace ID.
type traceIDPageRow struct {
	latestStartTime time.Time
	traceID         string
}

type ReaderConfig struct {
	// DefaultSearchDepth is the default number of trace IDs to return when searching for traces.
	// This value is used when the SearchDepth field in TraceQueryParams is not set.
	DefaultSearchDepth uint32
	// MaxSearchDepth is the maximum number of trace IDs that can be returned when searching for traces.
	// This value is used to limit the SearchDepth field in TraceQueryParams.
	MaxSearchDepth uint32
	// AttributeMetadataCacheTTL is the time-to-live for cached attribute metadata entries.
	AttributeMetadataCacheTTL time.Duration
	// AttributeMetadataCacheMaxSize is the maximum number of entries in the attribute metadata cache.
	AttributeMetadataCacheMaxSize int
	// HoistedColumns lists the hoisted columns of the spans table. A search for the attribute
	// of one of them compares the column.
	HoistedColumns []HoistedColumn
}

type Reader struct {
	conn          driver.Conn
	config        ReaderConfig
	attrMetaCache cache.Cache
	attrBuilder   attributeBuilder
	metrics       *readerMetrics
	logger        *zap.Logger
	tracer        oteltrace.Tracer
}

// NewReader returns a new Reader instance that uses the given ClickHouse connection
// to read trace data from a spans table of the given attribute layout.
//
// The provided connection is used exclusively for reading traces, meaning it is safe
// to enable instrumentation on the connection without risk of recursively generating traces.
//
// The reader starts a span for each statement it runs, and reports the rows and bytes that
// ClickHouse read for the statement to the metrics of telset. For a search it also reports
// where each attribute comparison looks for the value: in a counter, on the span of the
// statement, and in a debug line of the logger.
func NewReader(conn driver.Conn, layout AttributeLayout, cfg ReaderConfig, telset telemetry.Settings) *Reader {
	attrMetaCache := cache.NewLRUWithOptions(cfg.AttributeMetadataCacheMaxSize, &cache.Options{
		TTL: cfg.AttributeMetadataCacheTTL,
	})
	return &Reader{
		conn:          conn,
		config:        cfg,
		attrMetaCache: attrMetaCache,
		attrBuilder:   newAttributeBuilder(layout, cfg.HoistedColumns),
		metrics:       newReaderMetrics(telset.Metrics),
		logger:        telset.Logger,
		tracer:        telset.TracerProvider.Tracer(tracerName),
	}
}

// runStatement keeps the values that the caller searched for off the span of the statement.
// The span carries the statement text with its placeholders, and the span
// of a failed statement carries a fixed description and the code of a ClickHouse exception in
// place of the error text, which can quote a bind value.
func (r *Reader) runStatement(
	ctx context.Context,
	statement statement,
	query string,
	args []any,
	comparisons []attributeComparison,
	scan func(driver.Rows) error,
) error {
	ctx, span := r.tracer.Start(ctx, statement.name, oteltrace.WithSpanKind(oteltrace.SpanKindClient))
	defer span.End()
	span.SetAttributes(otelsemconv.DBSystemAttribute("clickhouse"))
	// Only a span that records gets the statement text, because cutting a long text copies it.
	if span.IsRecording() {
		span.SetAttributes(
			attribute.Key(otelsemconv.DBQueryTextKey).String(truncatedText(query, maxQueryTextBytes)),
		)
	}
	r.reportAttributeComparisons(span, comparisons)
	progress := &statementProgress{}
	ctx = clickhouse.Context(ctx, clickhouse.WithProgress(progress.addPacket))

	failureDescription := "failed to query " + statement.queriedData
	rows, err := r.conn.Query(ctx, query, args...)
	if err != nil {
		err = fmt.Errorf("%s: %w", failureDescription, err)
	} else {
		err = readRows(rows, statement.rowKind, scan)
	}
	// A consumer that wants no more rows ends the statement early, which is not a failure.
	if err != nil && !errors.Is(err, errStopReading) {
		span.SetStatus(codes.Error, failureDescription)
		var exception *clickhouse.Exception
		if errors.As(err, &exception) {
			span.SetAttributes(
				attribute.Key(otelsemconv.DBResponseStatusCodeKey).String(strconv.Itoa(int(exception.Code))),
			)
		}
	}
	if progress.wasReported() {
		readRowCount, readByteCount := progress.readRowCount.Load(), progress.readByteCount.Load()
		histograms := r.metrics.byStatementName[statement.name]
		histograms.ReadRows.Record(float64(readRowCount))
		histograms.ReadBytes.Record(float64(readByteCount))
		span.SetAttributes(
			attribute.Int64(readRowsAttribute, int64(readRowCount)),   //nolint:gosec // G115
			attribute.Int64(readBytesAttribute, int64(readByteCount)), //nolint:gosec // G115
		)
	}
	return err
}

// truncatedText returns text cut to maxBytes. The cut never splits a character, so that a
// text in valid UTF-8 stays valid in the span attribute that carries it. The cut text is a
// copy, because a substring shares the memory of the whole text and would keep it alive until
// the span is exported.
func truncatedText(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return strings.Clone(text[:end])
}

// reportAttributeComparisons counts the attribute comparisons of one statement, and lists
// the first maxListedComparisons of them with their keys on the span of the statement and in
// a debug log line.
func (r *Reader) reportAttributeComparisons(span oteltrace.Span, comparisons []attributeComparison) {
	if len(comparisons) == 0 {
		return
	}
	r.metrics.countAttributeComparisons(comparisons)
	if !span.IsRecording() && !r.logger.Core().Enabled(zap.DebugLevel) {
		return
	}
	entries := listedAttributeComparisons(comparisons)
	span.SetAttributes(attribute.StringSlice(attributeComparisonsAttribute, entries))
	r.logger.Debug("attribute comparisons of a search", zap.Strings("comparisons", entries))
}

func (r *Reader) newSQLBuilder() *sqlBuilder {
	return &sqlBuilder{attrBuilder: r.attrBuilder}
}

func (*Reader) SearchCapabilities(context.Context) (tracestore.SearchCapabilities, error) {
	filter := FilterCapabilities()
	return tracestore.SearchCapabilities{
		// The search SQL starts from "WHERE 1=1" and appends the service predicate only
		// when the query carries a name, so an omitted name matches spans from every
		// service.
		WithoutServiceName: true,
		// The search SQL matches span rows, and a conjunction's clauses all apply to the
		// same row, so a conjunction is satisfied within one span rather than across a
		// trace.
		SameSpanConjunction: true,
		Filter:              &filter,
		// FindSpans lowers a caller-selected order over the built-in span fields to the ORDER BY,
		// the continuation predicate and the cursor alike (RFC 0016 §6.3).
		SpanSearch:  true,
		SpanSorting: true,
		// FindSpans and FindTraceSummaries return the results of a search one page at a time. The
		// capability is declared for the whole reader, so it also covers FindTraceIDs, which
		// returns a single page (TraceQueryParams.ReplacePaginationWithDepth).
		Paginated: true,
	}, nil
}

func (r *Reader) GetTraces(
	ctx context.Context,
	traceIDs ...tracestore.GetTraceParams,
) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		// The inferred bounds are written into a copy so that the caller's slice is never
		// modified: QueryService reuses the caller's entries for its archive fallback.
		traceIDs = slices.Clone(traceIDs)
		// Entries for which the caller gave no time range are bounded by the time range of
		// the trace itself, looked up from trace_id_timestamps like FindTraces does. One
		// lookup serves all of them.
		unbounded := make([]int, 0, len(traceIDs))
		lookups := make([]tracestore.FoundTraceID, 0, len(traceIDs))
		for i, traceID := range traceIDs {
			if traceID.Start.IsZero() && traceID.End.IsZero() {
				unbounded = append(unbounded, i)
				lookups = append(lookups, tracestore.FoundTraceID{TraceID: traceID.TraceID})
			}
		}
		if len(lookups) > 0 {
			bounded, err := r.attachTraceBounds(ctx, lookups)
			if err != nil {
				yield(nil, fmt.Errorf("failed to query trace timestamps: %w", err))
				return
			}
			// An ID without a row in trace_id_timestamps keeps zero bounds and the query
			// stays unbounded, matching the pre-change behavior.
			for j, i := range unbounded {
				traceIDs[i].Start, traceIDs[i].End = bounded[j].Start, bounded[j].End
			}
		}
		for _, traceID := range traceIDs {
			query, args := r.buildGetTracesQuery(traceID)
			if err := r.runStatement(ctx, statementTrace, query, args, nil, yieldSpanRow(yield)); err != nil {
				if !errors.Is(err, errStopReading) {
					yield(nil, err)
				}
				return
			}
		}
	}
}

func (r *Reader) GetServices(ctx context.Context) ([]string, error) {
	var services []string
	err := r.runStatement(ctx, statementServices, sql.SelectServices, nil, nil, func(rows driver.Rows) error {
		var service dbmodel.Service
		if err := rows.ScanStruct(&service); err != nil {
			return fmt.Errorf("failed to scan row: %w", err)
		}
		services = append(services, service.Name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return services, nil
}

func (r *Reader) GetOperations(
	ctx context.Context,
	query tracestore.OperationQueryParams,
) ([]tracestore.Operation, error) {
	selectOperations, args := sql.SelectOperationsAllKinds, []any{query.ServiceName}
	if query.SpanKind != "" {
		selectOperations, args = sql.SelectOperationsByKind, []any{query.ServiceName, query.SpanKind}
	}
	var operations []tracestore.Operation
	err := r.runStatement(ctx, statementOperations, selectOperations, args, nil, func(rows driver.Rows) error {
		var operation dbmodel.Operation
		if err := rows.ScanStruct(&operation); err != nil {
			return fmt.Errorf("failed to scan row: %w", err)
		}
		operations = append(operations, tracestore.Operation{
			Name:     operation.Name,
			SpanKind: operation.SpanKind,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return operations, nil
}

// FindTraces runs the search in three statements: the candidate trace IDs, their global time
// bounds, and the spans of each trace within its own bounds.
func (r *Reader) FindTraces(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		traceIDs, err := r.searchTracesToDepth(ctx, query)
		if err != nil {
			yield(nil, err)
			return
		}
		if len(traceIDs) == 0 {
			return
		}
		q, args := r.buildFindTracesQuery(traceIDs)
		err = r.runStatement(ctx, statementTraceSpans, q, args, nil, yieldSpanRow(yield))
		if err != nil && !errors.Is(err, errStopReading) {
			yield(nil, err)
		}
	}
}

func (r *Reader) FindTraceIDs(
	ctx context.Context,
	query tracestore.TraceQueryParams,
) iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
		query, err := query.ReplacePaginationWithDepth()
		if err != nil {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, err)
			return
		}
		traceIDs, err := r.searchTracesToDepth(ctx, query)
		if err != nil {
			yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{}, err)
			return
		}

		// FindTraceIDs returns all its results as a single page, so no PageChunk carries the
		// token of a next page.
		for _, trace := range traceIDs {
			if !yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{Results: []tracestore.FoundTraceID{trace}}, nil) {
				return
			}
		}
	}
}

// searchTracesToDepth returns the IDs of the traces matching query, up to the search depth and
// in no particular order, each with its global time bounds.
func (r *Reader) searchTracesToDepth(ctx context.Context, query tracestore.TraceQueryParams) ([]tracestore.FoundTraceID, error) {
	q, args, err := r.buildFindTraceIDsQuery(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to build query: %w", err)
	}
	ids, err := r.queryTraceIDs(ctx, q, args)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return r.attachTraceBounds(ctx, ids)
}

// searchTraces returns the IDs of one page of the traces matching query, most recent first,
// each with its global time bounds. The page argument says where the page starts and how many
// traces it holds. searchTraces also returns the token of the next page, which is empty when no
// more traces match.
func (r *Reader) searchTraces(
	ctx context.Context,
	query tracestore.TraceQueryParams,
	page pageRequest,
) ([]tracestore.FoundTraceID, tracestore.PageToken, error) {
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
	if len(pageRows) == 0 {
		return nil, "", nil
	}
	traceIDs := make([]tracestore.FoundTraceID, len(pageRows))
	for i, row := range pageRows {
		if traceIDs[i].TraceID, err = jptrace.TraceIDFromString(row.traceID); err != nil {
			return nil, "", fmt.Errorf("failed to decode trace ID: %w", err)
		}
	}
	if traceIDs, err = r.attachTraceBounds(ctx, traceIDs); err != nil {
		return nil, "", err
	}
	return traceIDs, token, nil
}

// queryTraceIDs runs the statement that selects one trace ID per row and returns the IDs without
// time bounds. The reader keeps the IDs in memory and binds them as values in the statements
// that follow, so that no statement puts a subquery or a join on a Distributed table.
func (r *Reader) queryTraceIDs(
	ctx context.Context,
	q *sqlBuilder,
	args []any,
) ([]tracestore.FoundTraceID, error) {
	var traceIDs []tracestore.FoundTraceID
	err := r.runStatement(ctx, statementTraceIDs, q.String(), args, q.attributeComparisons, func(rows driver.Rows) error {
		var hex string
		if err := rows.Scan(&hex); err != nil {
			return fmt.Errorf("failed to scan row: %w", err)
		}
		id, err := jptrace.TraceIDFromString(hex)
		if err != nil {
			return fmt.Errorf("failed to decode trace ID: %w", err)
		}
		traceIDs = append(traceIDs, tracestore.FoundTraceID{TraceID: id})
		return nil
	})
	return traceIDs, err
}

// attachTraceBounds looks up trace_id_timestamps for the given IDs and fills Start and End in
// place. An ID without a row keeps zero bounds.
func (r *Reader) attachTraceBounds(ctx context.Context, traceIDs []tracestore.FoundTraceID) ([]tracestore.FoundTraceID, error) {
	ids := make([]string, 0, len(traceIDs))
	positions := make(map[pcommon.TraceID][]int, len(traceIDs))
	for i, trace := range traceIDs {
		if _, ok := positions[trace.TraceID]; !ok {
			ids = append(ids, trace.TraceID.String())
		}
		positions[trace.TraceID] = append(positions[trace.TraceID], i)
	}
	err := r.runStatement(ctx, statementTraceBounds, sql.SelectTraceIDTimestamps, []any{ids}, nil, func(rows driver.Rows) error {
		trace, err := readRowIntoTraceID(rows)
		if err != nil {
			return err
		}
		for _, i := range positions[trace.TraceID] {
			traceIDs[i] = trace
		}
		return nil
	})
	return traceIDs, err
}

func readRowIntoTraceID(rows driver.Rows) (tracestore.FoundTraceID, error) {
	var traceIDHex string
	var start, end time.Time
	if err := rows.Scan(&traceIDHex, &start, &end); err != nil {
		return tracestore.FoundTraceID{}, fmt.Errorf("failed to scan row: %w", err)
	}
	id, err := jptrace.TraceIDFromString(traceIDHex)
	if err != nil {
		return tracestore.FoundTraceID{}, fmt.Errorf("failed to decode trace ID: %w", err)
	}
	return tracestore.FoundTraceID{
		TraceID: id,
		Start:   start,
		End:     end,
	}, nil
}

// errStopReading is returned by a scan function when the consumer of an iterator wants no more
// rows. readRows closes the result set and returns it unwrapped, so that a caller with more
// statements to run stops as well instead of calling the consumer again.
var errStopReading = errors.New("stop reading rows")

// readRows passes every row to scan and then closes the result set. The error it returns joins
// the first scan error with the iteration and close errors, and kind names the rows in the
// iteration error, as in "failed to read span rows". A scan error of errStopReading is returned
// alone, after closing the rows.
func readRows(rows driver.Rows, kind string, scan func(driver.Rows) error) error {
	var errs []error
	for rows.Next() {
		if err := scan(rows); err != nil {
			if errors.Is(err, errStopReading) {
				_ = rows.Close()
				return errStopReading
			}
			errs = append(errs, err)
			break
		}
	}
	if err := rows.Err(); err != nil {
		errs = append(errs, fmt.Errorf("failed to read %s rows: %w", kind, err))
	}
	if err := rows.Close(); err != nil {
		errs = append(errs, fmt.Errorf("failed to close rows: %w", err))
	}
	return errors.Join(errs...)
}

// yieldSpanRow scans a span row and hands it to yield as a single-span trace.
func yieldSpanRow(yield func([]ptrace.Traces, error) bool) func(driver.Rows) error {
	return func(rows driver.Rows) error {
		span, err := dbmodel.ScanRow(rows)
		if err != nil {
			return fmt.Errorf("failed to scan span row: %w", err)
		}
		if !yield([]ptrace.Traces{dbmodel.FromRow(span)}, nil) {
			return errStopReading
		}
		return nil
	}
}
