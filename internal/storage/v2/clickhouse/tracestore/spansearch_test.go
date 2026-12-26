// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// spanSearchRow is a span row with the fields a span search sorts on and one attribute that
// tells two rows with the same key apart.
func spanSearchRow(name, spanID string, start time.Time) *dbmodel.SpanRow {
	return &dbmodel.SpanRow{
		ID:         spanID,
		TraceID:    traceIDHex1,
		Name:       name,
		Kind:       "server",
		StartTime:  start,
		StatusCode: "Ok",
		Duration:   1000,
		Attributes: dbmodel.Attributes{
			StrKeys:   []string{"row"},
			StrValues: []string{name},
		},
	}
}

// spanSearchQuery is the span query the tests page through: a time range around now and a
// filter on the service.
func spanSearchQuery(pageSize uint32, token tracestore.PageToken) tracestore.SpanQueryParams {
	return tracestore.SpanQueryParams{
		StartTimeMin: now.Add(-time.Hour),
		StartTimeMax: now,
		Filter:       call(expression.OpEq, fieldRef(expression.LevelResource, expression.ResourceFieldService), str("cart")),
		Pagination:   tracestore.Pagination{PageSize: pageSize, PageToken: token},
	}
}

// spanSearchConn returns a connection whose span search answers with the given rows. The rows
// of a later call are swapped in with serve.
func spanSearchConn(rows ...*dbmodel.SpanRow) (conn *clickhousetest.Driver, serve func(rows ...*dbmodel.SpanRow)) {
	response := &clickhousetest.QueryResponse{}
	serve = func(rows ...*dbmodel.SpanRow) {
		response.Rows = &clickhousetest.Rows[*dbmodel.SpanRow]{Data: rows, ScanFn: scanSpanRowFn()}
	}
	serve(rows...)
	conn = &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			nestedSelectSpans: response,
		},
	}
	return conn, serve
}

// findSpans runs one page and returns the names of its spans in order with the next token.
func findSpans(t *testing.T, reader *Reader, query tracestore.SpanQueryParams) ([]string, tracestore.PageToken) {
	t.Helper()
	var names []string
	var token tracestore.PageToken
	pages := 0
	for chunk, err := range reader.FindSpans(context.Background(), query) {
		require.NoError(t, err)
		pages++
		for _, span := range jptrace.SpanIter(chunk.Results) {
			names = append(names, span.Name())
		}
		token = chunk.NextPageToken
	}
	require.Equal(t, 1, pages, "a page is one chunk")
	return names, token
}

func findSpansError(reader *Reader, query tracestore.SpanQueryParams) error {
	for _, err := range reader.FindSpans(context.Background(), query) {
		return err
	}
	return nil
}

func TestFindSpans_Query(t *testing.T) {
	conn, serve := spanSearchConn(
		spanSearchRow("a", "0000000000000001", now),
		spanSearchRow("b", "0000000000000002", now.Add(-time.Second)),
		spanSearchRow("c", "0000000000000003", now.Add(-2*time.Second)),
	)
	telset, _, spans := recordingTelemetry(t)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telset)

	names, token := findSpans(t, reader, spanSearchQuery(2, ""))
	assert.Equal(t, []string{"a", "b"}, names)
	require.NotEmpty(t, token)

	serve(spanSearchRow("c", "0000000000000003", now.Add(-2*time.Second)))
	names, token = findSpans(t, reader, spanSearchQuery(2, token))
	assert.Equal(t, []string{"c"}, names)
	assert.Empty(t, token)
	assert.Equal(t, []string{"spans", "spans"}, endedSpanNames(spans))

	require.Len(t, conn.RecordedQueries, 2)
	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
	assert.Equal(t, []any{
		now.Add(-time.Hour).UnixNano(), now.UnixNano(), "cart", uint64(3),
	}, conn.RecordedArgs[0], "the first page fetches one row beyond the page")
	cursorStartNano := now.Add(-time.Second).UnixNano()
	assert.Equal(t, []any{
		now.Add(-time.Hour).UnixNano(), now.UnixNano(), "cart",
		cursorStartNano, cursorStartNano, traceIDHex1, traceIDHex1, "0000000000000002",
		uint64(3),
	}, conn.RecordedArgs[1], "the continuation resumes after the cursor's key")
}

// TestFindSpans_ExplicitOrder pages through spans in a caller-selected order, duration
// descending with the start time as the first tie-breaker, and snapshots both statements: the
// ORDER BY carries the caller's terms before the tie-breakers, and the continuation predicate
// compares each term in its own direction.
func TestFindSpans_ExplicitOrder(t *testing.T) {
	slow := spanSearchRow("slow", "0000000000000001", now.Add(-2*time.Second))
	slow.Duration = 3000
	mid := spanSearchRow("mid", "0000000000000002", now)
	mid.Duration = 2000
	fast := spanSearchRow("fast", "0000000000000003", now.Add(-time.Second))
	conn, serve := spanSearchConn(slow, mid, fast)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())

	query := spanSearchQuery(2, "")
	query.OrderBy = []tracestore.SpanSortOrder{
		tracestore.OrderBySpanField(expression.SpanFieldDuration, tracestore.SortDescending),
		tracestore.OrderBySpanField(expression.SpanFieldStartTime, tracestore.SortAscending),
	}
	names, token := findSpans(t, reader, query)
	assert.Equal(t, []string{"slow", "mid"}, names)
	require.NotEmpty(t, token)

	serve(fast)
	query.Pagination.PageToken = token
	names, token = findSpans(t, reader, query)
	assert.Equal(t, []string{"fast"}, names)
	assert.Empty(t, token)

	require.Len(t, conn.RecordedQueries, 2)
	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
	assert.Equal(t, []any{
		now.Add(-time.Hour).UnixNano(), now.UnixNano(), "cart",
		int64(2000), int64(2000), now.UnixNano(), now.UnixNano(), traceIDHex1, traceIDHex1, "0000000000000002",
		uint64(3),
	}, conn.RecordedArgs[1], "the continuation carries one value per sort term")
}

// TestFindSpans_TimeRangeOnly snapshots the statement of a span query that carries no filter.
func TestFindSpans_TimeRangeOnly(t *testing.T) {
	conn, _ := spanSearchConn(spanSearchRow("a", "0000000000000001", now))
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	query := spanSearchQuery(5, "")
	query.Filter = nil
	names, token := findSpans(t, reader, query)
	assert.Equal(t, []string{"a"}, names)
	assert.Empty(t, token)
	require.Len(t, conn.RecordedQueries, 1)
	clickhousetest.VerifyQuerySnapshot(t, conn.RecordedQueries...)
	assert.Equal(t, []any{now.Add(-time.Hour).UnixNano(), now.UnixNano(), uint64(6)}, conn.RecordedArgs[0])
}

func TestFindSpans_PageSizeIsClamped(t *testing.T) {
	conn, _ := spanSearchConn()
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	query := spanSearchQuery(tracestore.MaxPageSize+1, "")
	names, token := findSpans(t, reader, query)
	assert.Empty(t, names)
	assert.Empty(t, token)
	require.Len(t, conn.RecordedArgs, 1)
	assert.Equal(t, uint64(tracestore.MaxPageSize)+1, conn.RecordedArgs[0][len(conn.RecordedArgs[0])-1])
}

func TestFindSpans_Refusals(t *testing.T) {
	// The reader fingerprints the effective order, so a token's fingerprint carries it too.
	fingerprinted := spanSearchQuery(1, "")
	order, err := tracestore.EffectiveSpanOrder(nil)
	require.NoError(t, err)
	fingerprinted.OrderBy = order
	fingerprint, err := fingerprinted.Fingerprint()
	require.NoError(t, err)
	otherQuery := spanSearchQuery(1, "")
	otherQuery.StartTimeMax = now.Add(time.Second)
	otherFingerprint, err := otherQuery.Fingerprint()
	require.NoError(t, err)
	otherToken, err := tracestore.NewPageToken(otherFingerprint, []byte("cursor"))
	require.NoError(t, err)
	cursorToken := func(cursor sortCursor) tracestore.PageToken {
		token, err := tracestore.NewPageToken(fingerprint, cursor.encode())
		require.NoError(t, err)
		return token
	}
	shortCursor, err := tracestore.NewPageToken(fingerprint, []byte{1, 2, 3})
	require.NoError(t, err)
	key := sortCursor{now.UnixNano(), traceIDHex1, "0000000000000001"}
	truncatedCursor := cursorToken(key[:2])
	mistypedCursor := cursorToken(sortCursor{"now", traceIDHex1, "0000000000000001"})
	nestedCursor := cursorToken(sortCursor{now.UnixNano(), []string{traceIDHex1}, "0000000000000001"})

	tests := []struct {
		name    string
		query   tracestore.SpanQueryParams
		wantErr error
		message string
	}{
		{
			name: "invalid order",
			query: func() tracestore.SpanQueryParams {
				q := spanSearchQuery(1, "")
				q.OrderBy = []tracestore.SpanSortOrder{{Expression: str("duration")}}
				return q
			}(),
			wantErr: tracestore.ErrSpanOrderInvalid,
			message: "must reference a built-in span field",
		},
		{
			name:    "token of another query",
			query:   spanSearchQuery(1, otherToken),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "different query",
		},
		{
			name:    "cursor of the wrong shape",
			query:   spanSearchQuery(1, shortCursor),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "does not carry a span position",
		},
		{
			name:    "cursor with a value per sort term missing",
			query:   spanSearchQuery(1, truncatedCursor),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "carries 2 values for 3 sort fields",
		},
		{
			name:    "cursor with a value of the wrong type",
			query:   spanSearchQuery(1, mistypedCursor),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "value 0 is not of type integer",
		},
		{
			name:    "cursor with a nested value",
			query:   spanSearchQuery(1, nestedCursor),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "value 1 is not of type string",
		},
		{
			name:    "zero page size",
			query:   spanSearchQuery(0, ""),
			wantErr: tracestore.ErrPaginationInvalid,
			message: "page size must be greater than 0",
		},
		{
			name: "unsupported filter",
			query: func() tracestore.SpanQueryParams {
				q := spanSearchQuery(1, "")
				q.Filter = unsupportedPredicate()
				return q
			}(),
			wantErr: tracestore.ErrFilterUnsupported,
			message: "failed to build query",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, _ := spanSearchConn()
			err := findSpansError(NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings()), tt.query)
			require.ErrorIs(t, err, tt.wantErr)
			require.ErrorContains(t, err, tt.message)
			assert.Empty(t, conn.RecordedQueries, "a refused query never reaches the database")
		})
	}
}

// TestFindSpans_ErrorFilterToken pins that a token of a query testing the legacy error attribute
// for equality is bound to this reader's reading of it as the span status: the reader continues
// its own token, and refuses one bound to the query's own fingerprint, which is what a reader
// that read the attribute literally minted, while that reader would refuse this one.
func TestFindSpans_ErrorFilterToken(t *testing.T) {
	errorQuery := func(token tracestore.PageToken) tracestore.SpanQueryParams {
		query := spanSearchQuery(1, token)
		query.Filter = call(expression.OpAnd, query.Filter,
			call(expression.OpEq, &expression.AttributeRef{Level: expression.LevelSpan, Key: "error"}, &expression.AnyValue{Value: "true"}))
		return query
	}
	conn, serve := spanSearchConn(
		spanSearchRow("a", "0000000000000001", now),
		spanSearchRow("b", "0000000000000002", now.Add(-time.Second)),
	)
	reader := NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())

	names, token := findSpans(t, reader, errorQuery(""))
	assert.Equal(t, []string{"a"}, names)
	require.NotEmpty(t, token)
	serve(spanSearchRow("b", "0000000000000002", now.Add(-time.Second)))
	names, _ = findSpans(t, reader, errorQuery(token))
	assert.Equal(t, []string{"b"}, names, "the reader continues its own token")

	plain := errorQuery("")
	order, err := tracestore.EffectiveSpanOrder(nil)
	require.NoError(t, err)
	plain.OrderBy = order
	plainFingerprint, err := plain.Fingerprint()
	require.NoError(t, err)
	_, err = token.Cursor(plainFingerprint)
	require.ErrorIs(t, err, tracestore.ErrPaginationInvalid, "a reader that read the attribute literally refuses this token")

	key := sortCursor{now.UnixNano(), traceIDHex1, "0000000000000001"}
	literalToken, err := tracestore.NewPageToken(plainFingerprint, key.encode())
	require.NoError(t, err)
	require.ErrorIs(t, findSpansError(reader, errorQuery(literalToken)), tracestore.ErrPaginationInvalid,
		"the reader refuses a token minted by a reader that read the attribute literally")
}

func TestFindSpans_Errors(t *testing.T) {
	t.Run("query fails", func(t *testing.T) {
		conn, _ := spanSearchConn()
		conn.QueryResponses[nestedSelectSpans].Err = errors.New("boom")
		err := findSpansError(NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings()), spanSearchQuery(1, ""))
		require.ErrorContains(t, err, "failed to query spans: boom")
	})
	t.Run("scan fails", func(t *testing.T) {
		conn, _ := spanSearchConn(spanSearchRow("a", "0000000000000001", now))
		conn.QueryResponses[nestedSelectSpans].Rows.(*clickhousetest.Rows[*dbmodel.SpanRow]).ScanErr = errors.New("boom")
		err := findSpansError(NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings()), spanSearchQuery(1, ""))
		require.ErrorContains(t, err, "failed to scan span row: boom")
	})
	// A full page reads the result set to its end, so an error the server reports after the
	// last row, or on closing the rows, still fails the page.
	t.Run("close fails after a full page", func(t *testing.T) {
		conn, _ := spanSearchConn(spanSearchRow("a", "0000000000000001", now))
		conn.QueryResponses[nestedSelectSpans].Rows.(*clickhousetest.Rows[*dbmodel.SpanRow]).CloseErr = errors.New("boom")
		err := findSpansError(NewReader(conn, NestedLayout{}, testReaderConfig, telemetry.NoopSettings()), spanSearchQuery(1, ""))
		require.ErrorContains(t, err, "failed to close rows: boom")
	})
}

// TestSpanSort_Continuation lowers an explicit order to its sort terms, and checks the ORDER BY
// and the continuation predicate built from them
// against the order's semantics: a term is past the cursor's value in its own direction, or
// equal to it and the remaining terms decide, and the last term compares inclusively.
func TestSpanSort_Continuation(t *testing.T) {
	_, sort, err := spanSort([]tracestore.SpanSortOrder{
		tracestore.OrderBySpanField(expression.SpanFieldDuration, tracestore.SortDescending),
		tracestore.OrderBySpanField(expression.SpanFieldStartTime, tracestore.SortAscending),
	})
	require.NoError(t, err)
	assert.Equal(t, []sortTerm{
		{column: columnDuration, descending: true},
		{column: columnStartTime},
		{column: columnTraceID},
		{column: columnSpanID},
	}, sort)

	reader := NewReader(&clickhousetest.Driver{}, NestedLayout{}, testReaderConfig, telemetry.NoopSettings())
	after := sortCursor{int64(1000), now.UnixNano(), traceIDHex1, "0000000000000001"}
	query := spanSearchQuery(2, "")
	query.Filter = nil
	q, args, err := reader.buildFindSpansQuery(context.Background(), query, pageRequest{
		sort:  sort,
		after: after,
		size:  2,
	})
	require.NoError(t, err)
	assert.Contains(t, q.String(), "AND (s.duration < ? OR (s.duration = ? AND "+
		"(s.start_time > fromUnixTimestamp64Nano(?) OR (s.start_time = fromUnixTimestamp64Nano(?) AND "+
		"(s.trace_id > ? OR (s.trace_id = ? AND s.id > ?))))))")
	assert.Contains(t, q.String(), "ORDER BY s.duration DESC, s.start_time ASC, s.trace_id ASC, s.id ASC")
	assert.Equal(t, []any{
		now.Add(-time.Hour).UnixNano(), now.UnixNano(),
		int64(1000), int64(1000), now.UnixNano(), now.UnixNano(), traceIDHex1, traceIDHex1, "0000000000000001",
		uint64(3),
	}, args)

	row := spanSearchRow("a", "0000000000000001", now)
	assert.Equal(t, sortCursor{int64(1000), now.UnixNano(), traceIDHex1, "0000000000000001"}, spanSortCursor(row, sort))
}

// TestLowerSpanOrder_Refusals covers the two shapes of term that lowerSpanOrder refuses and
// that tracestore.EffectiveSpanOrder never lets through: a term that is not a field ref, and a
// field ref without a sort column.
func TestLowerSpanOrder_Refusals(t *testing.T) {
	_, err := lowerSpanOrder([]tracestore.SpanSortOrder{{Expression: str("duration")}})
	require.ErrorContains(t, err, "ordering term is not a field ref")

	_, err = lowerSpanOrder([]tracestore.SpanSortOrder{tracestore.OrderBySpanField(expression.SpanFieldName, "")})
	require.ErrorContains(t, err, "ordering term names a field without a sort column: "+expression.SpanFieldName)
}
