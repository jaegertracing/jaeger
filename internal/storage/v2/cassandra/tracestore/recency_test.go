// Copyright (c) 2027 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	cspanstore "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore"
	cassdbmodel "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// indexSession answers the service_name_index query with fixed rows, in the order
// Cassandra returns them for `ORDER BY start_time DESC`: newest span first. Every
// other statement (the operation_names_v2 existence check) succeeds with no rows.
type indexSession struct {
	rows []cassdbmodel.TraceID
}

func (s *indexSession) Query(stmt string, _ ...any) cassandra.Query {
	if strings.Contains(stmt, "FROM service_name_index") {
		return &indexQuery{rows: s.rows}
	}
	return &indexQuery{}
}

func (*indexSession) Close() {}

type indexQuery struct {
	rows []cassdbmodel.TraceID
}

func (*indexQuery) Exec() error                                         { return nil }
func (*indexQuery) String() string                                      { return "" }
func (*indexQuery) ScanCAS(...any) (bool, error)                        { return false, nil }
func (q *indexQuery) Iter() cassandra.Iterator                          { return &indexIter{rows: q.rows} }
func (q *indexQuery) Bind(...any) cassandra.Query                       { return q }
func (q *indexQuery) Consistency(cassandra.Consistency) cassandra.Query { return q }
func (q *indexQuery) PageSize(int) cassandra.Query                      { return q }

type indexIter struct {
	rows []cassdbmodel.TraceID
	next int
}

func (it *indexIter) Scan(dest ...any) bool {
	if it.next >= len(it.rows) {
		return false
	}
	*dest[0].(*cassdbmodel.TraceID) = it.rows[it.next]
	it.next++
	return true
}

func (*indexIter) Close() error { return nil }

// A search for a service with the UI's default limit of 20 must return the 20 most
// recent traces of that service. Cassandra's index query already returns the newest
// rows first (LIMIT 3×depth, ORDER BY start_time DESC); here every trace has one span
// of the service, so the 60 rows name 60 traces and the reader has to keep the first 20.
func TestFindTraceIDsReturnsMostRecentTraces(t *testing.T) {
	const depth = 20
	rows := make([]cassdbmodel.TraceID, 3*depth)
	for i := range rows {
		rows[i] = cassdbmodel.TraceID{14: byte(i >> 8), 15: byte(i + 1)} // rows[0] is the newest
	}
	want := make([]pcommon.TraceID, depth)
	for i := range want {
		want[i] = pcommon.TraceID(rows[i])
	}

	coreReader, err := cspanstore.NewSpanReader(&indexSession{rows: rows}, metrics.NullFactory, zap.NewNop(), noop.NewTracerProvider().Tracer("test"))
	require.NoError(t, err)
	reader := NewTraceReader(coreReader)

	now := time.Now()
	for attempt := 1; attempt <= 5; attempt++ {
		var got []pcommon.TraceID
		for chunk, err := range reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
			ServiceName:  "frontend",
			StartTimeMin: now.Add(-time.Hour),
			StartTimeMax: now,
			SearchDepth:  depth,
			Attributes:   pcommon.NewMap(),
		}) {
			require.NoError(t, err)
			for _, found := range chunk.Results {
				got = append(got, found.TraceID)
			}
		}
		require.Len(t, got, depth)
		assert.Equal(t, depth, countIn(got, want),
			"search %d: number of the %d most recent traces among the %d returned", attempt, depth, len(got))
		assert.True(t, slices.Contains(got, want[0]), "search %d: the newest trace is missing", attempt)
	}
}

func countIn(got, want []pcommon.TraceID) int {
	set := make(map[pcommon.TraceID]struct{}, len(want))
	for _, id := range want {
		set[id] = struct{}{}
	}
	n := 0
	for _, id := range got {
		if _, ok := set[id]; ok {
			n++
		}
	}
	return n
}
