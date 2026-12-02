// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"math"
	"slices"
	"strconv"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
)

// DefaultMaxQuerySize is the default of the ClickHouse setting max_query_size, in bytes.
const DefaultMaxQuerySize = 256 << 10

// SearchChunkSizes holds the number of traces in one bounds lookup and in one span fetch of a
// trace search.
type SearchChunkSizes struct {
	Bounds int
	Spans  int
}

// NewSearchChunkSizes derives the chunk sizes from the server's max_query_size, which limits
// the SQL text after clickhouse-go has written the arguments into it. A tenth of the limit is
// kept in reserve. Zero stands for DefaultMaxQuerySize.
func NewSearchChunkSizes(layout AttributeLayout, maxQuerySize uint64) SearchChunkSizes {
	if maxQuerySize == 0 {
		maxQuerySize = DefaultMaxQuerySize
	}
	budget := int(min(maxQuerySize, math.MaxInt32))
	budget -= budget / 10

	// The longest values a trace adds: its hex ID, and bounds of 19 digits in nanoseconds.
	trace := tracestore.FoundTraceID{
		TraceID: pcommon.TraceID{1},
		Start:   time.Unix(0, math.MaxInt64),
		End:     time.Unix(0, math.MaxInt64),
	}
	reader := &Reader{attrBuilder: newAttributeBuilder(layout, nil)}
	one := reader.boundFindTracesQueryLen(trace, 1)
	two := reader.boundFindTracesQueryLen(trace, 2)

	// The bounds lookup writes the IDs as ['id', 'id'].
	idLen := quotedLen(trace.TraceID.String()) + len(", ")
	boundsFixed := len(sql.SelectTraceIDTimestamps) - len("?") + len("[]") - len(", ")

	return SearchChunkSizes{
		Bounds: chunkSize(budget, boundsFixed, idLen),
		Spans:  chunkSize(budget, 2*one-two, two-one),
	}
}

// boundFindTracesQueryLen returns the length of the span fetch for n copies of trace, with
// the arguments written into the text as clickhouse-go writes them.
func (r *Reader) boundFindTracesQueryLen(trace tracestore.FoundTraceID, n int) int {
	q, args := r.buildFindTracesQuery(slices.Repeat([]tracestore.FoundTraceID{trace}, n))
	size := len(q) - len(args)
	for _, arg := range args {
		switch v := arg.(type) {
		case string:
			size += quotedLen(v)
		case int64:
			size += len(strconv.FormatInt(v, 10))
		}
	}
	return size
}

// quotedLen is the length of a string argument without quotes or backslashes once it is
// written as a literal.
func quotedLen(s string) int {
	return len(s) + len("''")
}

func chunkSize(budget, fixed, perTrace int) int {
	return max(1, (budget-fixed)/perTrace)
}
