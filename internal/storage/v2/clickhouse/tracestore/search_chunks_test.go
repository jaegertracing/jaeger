// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
)

// boundQueryLen sends the statement through clickhouse-go, which writes the arguments into
// the SQL text, and returns the length of the text the server receives.
func boundQueryLen(t *testing.T, query string, args ...any) int {
	t.Helper()
	fakeServer := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(fakeServer.Close)
	var received []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != clickhousetest.PingQuery {
			received = body
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		fakeServer.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	conn, err := clickhouse.Open(&clickhouse.Options{
		Protocol: clickhouse.HTTP,
		Addr:     []string{srv.Listener.Addr().String()},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	rows, err := conn.Query(context.Background(), query, args...)
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	return len(received)
}

// TestNewSearchChunkSizes checks that a full chunk of the longest IDs and bounds fits the
// limit, with no more than the reserve to spare.
func TestNewSearchChunkSizes(t *testing.T) {
	trace := tracestore.FoundTraceID{
		TraceID: pcommon.TraceID{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		Start:   time.Unix(0, math.MaxInt64),
		End:     time.Unix(0, math.MaxInt64),
	}
	for _, layout := range []AttributeLayout{NestedLayout{}, MapLayout{}} {
		for _, limit := range []int{16 << 10, DefaultMaxQuerySize, 1 << 20} {
			t.Run(fmt.Sprintf("%s/%d", layout.Name(), limit), func(t *testing.T) {
				sizes := NewSearchChunkSizes(layout, uint64(limit))
				reader := NewReader(&clickhousetest.Driver{}, layout, ReaderConfig{})

				ids := slices.Repeat([]string{trace.TraceID.String()}, sizes.Bounds)
				boundsLen := boundQueryLen(t, sql.SelectTraceIDTimestamps, ids)
				assert.LessOrEqual(t, boundsLen, limit*9/10)
				assert.Greater(t, boundsLen, limit*9/10-40)

				q, args := reader.buildFindTracesQuery(slices.Repeat([]tracestore.FoundTraceID{trace}, sizes.Spans))
				spansLen := boundQueryLen(t, q, args...)
				assert.LessOrEqual(t, spansLen, limit*9/10)
				assert.Greater(t, spansLen, limit*9/10-200)
			})
		}
	}
}

func TestNewSearchChunkSizes_Default(t *testing.T) {
	assert.Equal(t, NewSearchChunkSizes(NestedLayout{}, DefaultMaxQuerySize), NewSearchChunkSizes(NestedLayout{}, 0))
	assert.Equal(t, NewSearchChunkSizes(NestedLayout{}, DefaultMaxQuerySize), NewReader(&clickhousetest.Driver{}, NestedLayout{}, ReaderConfig{}).chunkSizes)
}

func TestNewSearchChunkSizes_TinyLimit(t *testing.T) {
	assert.Equal(t, SearchChunkSizes{Bounds: 1, Spans: 1}, NewSearchChunkSizes(NestedLayout{}, 1))
}
