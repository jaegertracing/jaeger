// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

const (
	traceIDHex3 = "00000000000000000000000000000003"
	// traceIDPageSelectSQL is the start of the statement that finds a page of trace IDs, and
	// of no other statement.
	traceIDPageSelectSQL = "SELECT max(s.start_time), s.trace_id"
)

// summaryRows are the rows that the summary statement returns for the first two test traces.
// The second trace comes first, and every test finds the trace IDs in the opposite order.
var summaryRows = []dbmodel.TraceSummary{
	{
		TraceID:                traceIDHex2,
		MinStartTime:           now.Add(-2 * time.Minute),
		MaxEndTime:             now.Add(-time.Minute),
		SpanCount:              1,
		OrphanSpanCount:        1,
		ServiceNames:           []string{"service-b"},
		ServiceSpanCounts:      []uint64{1},
		ServiceErrorSpanCounts: []uint64{0},
	},
	{
		TraceID:                traceIDHex1,
		RootServiceName:        "service-a",
		RootOperationName:      "checkout",
		MinStartTime:           now.Add(-time.Minute),
		MaxEndTime:             now,
		SpanCount:              3,
		ErrorSpanCount:         2,
		ServiceNames:           []string{"service-a", "service-b"},
		ServiceSpanCounts:      []uint64{1, 2},
		ServiceErrorSpanCounts: []uint64{0, 2},
	},
}

var (
	summary1 = tracestore.TraceSummary{
		TraceID:           pcommon.TraceID{15: 1},
		RootServiceName:   "service-a",
		RootOperationName: "checkout",
		MinStartTime:      now.Add(-time.Minute).UTC(),
		MaxEndTime:        now.UTC(),
		SpanCount:         3,
		ErrorSpanCount:    2,
		Services: []tracestore.ServiceSummary{
			{Name: "service-a", SpanCount: 1},
			{Name: "service-b", SpanCount: 2, ErrorSpanCount: 2},
		},
	}
	summary2 = tracestore.TraceSummary{
		TraceID:         pcommon.TraceID{15: 2},
		MinStartTime:    now.Add(-2 * time.Minute).UTC(),
		MaxEndTime:      now.Add(-time.Minute).UTC(),
		SpanCount:       1,
		OrphanSpanCount: 1,
		Services:        []tracestore.ServiceSummary{{Name: "service-b", SpanCount: 1}},
	}
)

func scanTraceIDPageFn() func(dest any, src []any) error {
	return func(dest any, src []any) error {
		ptrs, ok := dest.([]any)
		if !ok || len(ptrs) != 2 {
			return fmt.Errorf("expected 2 destination arguments, got %v", dest)
		}
		*ptrs[0].(*time.Time) = src[0].(time.Time)
		*ptrs[1].(*string) = src[1].(string)
		return nil
	}
}

func scanTraceSummaryFn() func(dest any, src dbmodel.TraceSummary) error {
	return func(dest any, src dbmodel.TraceSummary) error {
		ptr, ok := dest.(*dbmodel.TraceSummary)
		if !ok {
			return fmt.Errorf("expected *dbmodel.TraceSummary for dest, got %T", dest)
		}
		*ptr = src
		return nil
	}
}

// traceSummaryConn returns a connection that answers the three statements of a paginated
// summary search: the page of trace IDs with the given rows, the bounds of the first test
// trace, and summaryRows.
func traceSummaryConn(page ...[]any) *clickhousetest.Driver {
	return &clickhousetest.Driver{QueryResponses: map[string]*clickhousetest.QueryResponse{
		traceIDPageSelectSQL: {
			Rows: &clickhousetest.Rows[[]any]{Data: page, ScanFn: scanTraceIDPageFn()},
		},
		sql.SelectTraceIDTimestamps: {
			Rows: &clickhousetest.Rows[[]any]{Data: testTraceIDsData[:1], ScanFn: scanTraceIDFn()},
		},
		sql.SelectTraceSummaries: {
			Rows: &clickhousetest.Rows[dbmodel.TraceSummary]{Data: summaryRows, ScanFn: scanTraceSummaryFn()},
		},
	}}
}

// traceSummaryQuery is the trace query the tests page through.
func traceSummaryQuery(pageSize uint32, token tracestore.PageToken) tracestore.TraceQueryParams {
	return tracestore.TraceQueryParams{
		ServiceName:  "service-b",
		Attributes:   pcommon.NewMap(),
		StartTimeMin: now.Add(-time.Hour),
		StartTimeMax: now,
		Pagination:   &tracestore.Pagination{PageSize: pageSize, PageToken: token},
	}
}

// findTraceSummaries runs one search and returns its summaries with the next token.
func findTraceSummaries(t *testing.T, reader *Reader, query tracestore.TraceQueryParams) ([]tracestore.TraceSummary, tracestore.PageToken) {
	t.Helper()
	var summaries []tracestore.TraceSummary
	var token tracestore.PageToken
	chunks := 0
	for chunk, err := range reader.FindTraceSummaries(context.Background(), query) {
		require.NoError(t, err)
		chunks++
		summaries = chunk.Results
		token = chunk.NextPageToken
	}
	require.Equal(t, 1, chunks, "a page is one chunk")
	return summaries, token
}

func findTraceSummariesError(reader *Reader, query tracestore.TraceQueryParams) error {
	for _, err := range reader.FindTraceSummaries(context.Background(), query) {
		return err
	}
	return nil
}

// TestFindTraceSummaries_Pagination pages through three traces two at a time and snapshots
// the statements: the first page of trace IDs, the summaries of that page, and the page that
// resumes after the cursor.
func TestFindTraceSummaries_Pagination(t *testing.T) {
	latest1 := now.Add(-time.Second)
	latest2 := now.Add(-2 * time.Second)
	conn := traceSummaryConn(
		[]any{latest1, traceIDHex1},
		[]any{latest2, traceIDHex2},
		[]any{now.Add(-3 * time.Second), traceIDHex3},
	)
	telset, _, spans := recordingTelemetry(t)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)

	summaries, token := findTraceSummaries(t, reader, traceSummaryQuery(2, ""))
	assert.Equal(t, []tracestore.TraceSummary{summary1, summary2}, summaries,
		"the summaries are in the order of the page, whatever order the rows arrive in")
	require.NotEmpty(t, token)
	assert.Equal(t, []string{"trace_id_page", "trace_bounds", "trace_summaries"}, endedSpanNames(spans))
	require.Len(t, conn.RecordedQueries, 3)
	assert.Equal(t, [][]any{
		{"service-b", now.Add(-time.Hour).UnixNano(), now.UnixNano(), uint64(3)},
		{[]string{traceIDHex1, traceIDHex2}},
		{traceIDHex1, now.Add(-time.Hour).UnixNano(), now.UnixNano(), traceIDHex2},
	}, conn.RecordedArgs, "the page fetches one row beyond its size, and only its own traces are summarized")

	// The third trace has no summary row, as when its spans expired after the page was read.
	conn.QueryResponses[traceIDPageSelectSQL].Rows = &clickhousetest.Rows[[]any]{
		Data:   [][]any{{now.Add(-3 * time.Second), traceIDHex3}},
		ScanFn: scanTraceIDPageFn(),
	}
	conn.QueryResponses[sql.SelectTraceSummaries].Reset()
	summaries, token = findTraceSummaries(t, reader, traceSummaryQuery(2, token))
	assert.Empty(t, summaries)
	assert.Empty(t, token)
	require.Len(t, conn.RecordedQueries, 6)
	assert.Equal(t, []any{
		"service-b", now.Add(-time.Hour).UnixNano(), now.UnixNano(),
		latest2.UnixNano(), latest2.UnixNano(), traceIDHex2,
		uint64(3),
	}, conn.RecordedArgs[3], "the continuation resumes after the last trace of the first page")

	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries[0], conn.RecordedQueries[2], conn.RecordedQueries[3])
}

// TestFindTraceSummaries_SearchDepth covers a query without Pagination, which summarizes the
// traces of the depth-bounded candidate search and returns no token.
func TestFindTraceSummaries_SearchDepth(t *testing.T) {
	conn := traceSummaryConn()
	conn.QueryResponses[sql.SearchTraceIDsBase] = &clickhousetest.QueryResponse{
		Rows: &clickhousetest.Rows[[]any]{Data: [][]any{{traceIDHex1}, {traceIDHex2}}, ScanFn: scanTraceIDFn()},
	}
	telset, _, spans := recordingTelemetry(t)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)
	query := traceSummaryQuery(0, "")
	query.Pagination = nil
	query.SearchDepth = 7

	summaries, token := findTraceSummaries(t, reader, query)
	assert.Equal(t, []tracestore.TraceSummary{summary1, summary2}, summaries)
	assert.Empty(t, token)
	assert.Equal(t, []string{"trace_ids", "trace_bounds", "trace_summaries"}, endedSpanNames(spans))
	require.Len(t, conn.RecordedQueries, 3)
	assert.Contains(t, conn.RecordedQueries[0], sql.SearchTraceIDsBase)
	assert.Equal(t, []any{"service-b", now.Add(-time.Hour).UnixNano(), now.UnixNano(), uint32(7)}, conn.RecordedArgs[0])
}

// TestFindTraceSummaries_AttributeComparisons runs a paginated search with an attribute
// filter. The statement that searches reports the comparison, and no span carries the value
// searched for.
func TestFindTraceSummaries_AttributeComparisons(t *testing.T) {
	const searchedWord = "tell"
	conn := traceSummaryConn([]any{now, traceIDHex1})
	telset, metricsFactory, spans := recordingTelemetry(t)
	config := testReaderConfig
	config.HoistedColumns = testHoistedColumns
	reader := NewReader(conn, NestedLayout{}, config, telset)

	summaries, _ := findTraceSummaries(t, reader, tracestore.TraceQueryParams{
		Filter:     p.Span().Attr("prompt").Fulltext(searchedWord),
		Pagination: &tracestore.Pagination{PageSize: 1},
	})
	require.Equal(t, []tracestore.TraceSummary{summary1}, summaries)

	counters, _ := metricsFactory.Snapshot()
	assert.Equal(t, map[string]int64{
		"attribute_comparisons|level=span|operator=fulltext|storage=hoisted_column|text_index=true": 1,
	}, counters)
	assert.Equal(t,
		[]string{"level=span operator=fulltext storage=hoisted_column text_index=true key=prompt"},
		spanAttributes(endedSpan(t, spans, "trace_id_page"))["clickhouse.attribute_comparisons"])
	assert.NotContains(t, spanAttributes(endedSpan(t, spans, "trace_summaries")), "clickhouse.attribute_comparisons",
		"the statement that summarizes the traces compares no attribute")
	for _, span := range spans.Ended() {
		for key, value := range spanAttributes(span) {
			assert.NotContains(t, fmt.Sprint(value), searchedWord, "%s of %s", key, span.Name())
		}
	}
}

func TestFindTraceSummaries_NoMatches(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pagination *tracestore.Pagination
	}{
		{name: "paginated", pagination: &tracestore.Pagination{PageSize: 2}},
		{name: "depth-bounded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := traceSummaryConn()
			conn.QueryResponses[sql.SearchTraceIDsBase] = &clickhousetest.QueryResponse{Rows: &clickhousetest.Rows[[]any]{}}
			query := traceSummaryQuery(0, "")
			query.Pagination = tc.pagination
			summaries, token := findTraceSummaries(t, NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings()), query)
			assert.Empty(t, summaries)
			assert.Empty(t, token)
			assert.Len(t, conn.RecordedQueries, 1, "no trace matched, so nothing is summarized")
		})
	}
}

// TestFindTraceSummaries_GateDisabled checks the error that makes the query service compute
// the summaries itself: it is errors.ErrUnsupported without a reason.
func TestFindTraceSummaries_GateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, nativeTraceSummariesGate, false)
	for _, tc := range []struct {
		name       string
		pagination *tracestore.Pagination
	}{
		{name: "paginated", pagination: &tracestore.Pagination{PageSize: 2}},
		{name: "depth-bounded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := traceSummaryConn()
			query := traceSummaryQuery(0, "")
			query.Pagination = tc.pagination
			reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
			chunks := 0
			for chunk, err := range reader.FindTraceSummaries(context.Background(), query) {
				chunks++
				require.ErrorIs(t, err, errors.ErrUnsupported)
				assert.Empty(t, tracestore.ErrorReason(err))
				assert.Empty(t, chunk)
			}
			assert.Equal(t, 1, chunks)
			assert.Empty(t, conn.RecordedQueries)
		})
	}
}

func TestFindTraceSummaries_Refusals(t *testing.T) {
	fingerprint, err := traceSummaryQuery(1, "").Fingerprint()
	require.NoError(t, err)
	otherQuery := traceSummaryQuery(1, "")
	otherQuery.ServiceName = "service-a"
	otherFingerprint, err := otherQuery.Fingerprint()
	require.NoError(t, err)
	otherToken, err := tracestore.NewPageToken(otherFingerprint, []byte("cursor"))
	require.NoError(t, err)
	mistypedKey, err := tracestore.EncodeSortKey([]any{"now", traceIDHex1})
	require.NoError(t, err)
	mistypedCursor, err := tracestore.NewPageToken(fingerprint, mistypedKey)
	require.NoError(t, err)

	tests := []struct {
		name    string
		query   tracestore.TraceQueryParams
		wantErr error
		message string
	}{
		{
			name:    "token of another query",
			query:   traceSummaryQuery(1, otherToken),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "different query",
		},
		{
			name:    "cursor with a value of the wrong type",
			query:   traceSummaryQuery(1, mistypedCursor),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "value 0 is not of type integer",
		},
		{
			name:    "zero page size",
			query:   traceSummaryQuery(0, ""),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "page size must be greater than 0",
		},
		{
			name: "filter beside a legacy field",
			query: func() tracestore.TraceQueryParams {
				q := traceSummaryQuery(1, "")
				q.Filter = unsupportedPredicate()
				return q
			}(),
			wantErr: tracestore.ErrFilterInvalid,
			message: "failed to build query",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := traceSummaryConn()
			err := findTraceSummariesError(NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings()), tt.query)
			require.ErrorIs(t, err, tt.wantErr)
			require.ErrorContains(t, err, tt.message)
			assert.Empty(t, conn.RecordedQueries, "a refused query never reaches the database")
		})
	}
}

// TestFindTraceSummaries_PageSizeClamp asks for more traces than a page may hold. The page is
// clamped to the smaller of the maximum search depth and the maximum page size, and the
// statement fetches one row beyond it.
func TestFindTraceSummaries_PageSizeClamp(t *testing.T) {
	for _, tc := range []struct {
		name           string
		maxSearchDepth uint32
		wantRowLimit   uint64
	}{
		{name: "maximum search depth", maxSearchDepth: 1000, wantRowLimit: 1001},
		{name: "maximum page size", maxSearchDepth: tracestore.MaxPageSize + 5, wantRowLimit: uint64(tracestore.MaxPageSize) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := traceSummaryConn()
			config := testReaderConfig
			config.MaxSearchDepth = tc.maxSearchDepth
			reader := NewReader(conn, NestedLayout{}, config, telemetry.NoopSettings())
			findTraceSummaries(t, reader, traceSummaryQuery(tracestore.MaxPageSize+10, ""))
			require.Len(t, conn.RecordedQueries, 1)
			assert.Equal(t, []any{"service-b", now.Add(-time.Hour).UnixNano(), now.UnixNano(), tc.wantRowLimit}, conn.RecordedArgs[0])
		})
	}
}

func TestFindTraceSummaries_Errors(t *testing.T) {
	boom := errors.New("boom")
	page := []any{now, traceIDHex1}
	tests := []struct {
		name string
		// statement is the statement whose response fails.
		statement string
		response  *clickhousetest.QueryResponse
		paginated bool
		message   string
	}{
		{
			name:      "page query fails",
			statement: traceIDPageSelectSQL,
			response:  &clickhousetest.QueryResponse{Err: boom},
			paginated: true,
			message:   "failed to query trace IDs: boom",
		},
		{
			name:      "page scan fails",
			statement: traceIDPageSelectSQL,
			response:  &clickhousetest.QueryResponse{Rows: &clickhousetest.Rows[[]any]{Data: [][]any{page}, ScanErr: boom}},
			paginated: true,
			message:   "failed to scan row: boom",
		},
		{
			name:      "page holds a malformed trace ID",
			statement: traceIDPageSelectSQL,
			response: &clickhousetest.QueryResponse{
				Rows: &clickhousetest.Rows[[]any]{Data: [][]any{{now, "invalid"}}, ScanFn: scanTraceIDPageFn()},
			},
			paginated: true,
			message:   "failed to decode trace ID",
		},
		{
			name:      "candidate query fails",
			statement: sql.SearchTraceIDsBase,
			response:  &clickhousetest.QueryResponse{Err: boom},
			message:   "failed to query trace IDs: boom",
		},
		{
			name:      "bounds query fails",
			statement: sql.SelectTraceIDTimestamps,
			response:  &clickhousetest.QueryResponse{Err: boom},
			paginated: true,
			message:   "failed to query trace timestamps: boom",
		},
		{
			name:      "summary query fails",
			statement: sql.SelectTraceSummaries,
			response:  &clickhousetest.QueryResponse{Err: boom},
			paginated: true,
			message:   "failed to query trace summaries: boom",
		},
		{
			name:      "summary scan fails",
			statement: sql.SelectTraceSummaries,
			response: &clickhousetest.QueryResponse{
				Rows: &clickhousetest.Rows[dbmodel.TraceSummary]{Data: summaryRows, ScanErr: boom},
			},
			paginated: true,
			message:   "failed to scan row: boom",
		},
		{
			name:      "summary holds a malformed trace ID",
			statement: sql.SelectTraceSummaries,
			response: &clickhousetest.QueryResponse{
				Rows: &clickhousetest.Rows[dbmodel.TraceSummary]{
					Data:   []dbmodel.TraceSummary{{TraceID: "invalid"}},
					ScanFn: scanTraceSummaryFn(),
				},
			},
			paginated: true,
			message:   "failed to decode trace ID",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := traceSummaryConn(page)
			conn.QueryResponses[tt.statement] = tt.response
			query := traceSummaryQuery(1, "")
			if !tt.paginated {
				query.Pagination = nil
			}
			err := findTraceSummariesError(NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings()), query)
			require.ErrorContains(t, err, tt.message)
		})
	}
}
