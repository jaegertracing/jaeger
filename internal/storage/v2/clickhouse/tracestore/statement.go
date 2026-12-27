// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"sync/atomic"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// statements lists every statement that the reader runs. The declareStatement function fills
// it, so that the reader has metrics for each statement that runStatement can receive.
var statements []statement

var (
	statementTraceIDs          = declareStatement("trace_ids", "trace IDs", "trace ID")
	statementTraceIDPage       = declareStatement("trace_id_page", "a page of trace IDs", "trace ID")
	statementTraceBounds       = declareStatement("trace_bounds", "trace timestamps", "trace timestamp")
	statementTraceSpans        = declareStatement("trace_spans", "traces", "span")
	statementTraceSummaries    = declareStatement("trace_summaries", "trace summaries", "trace summary")
	statementTrace             = declareStatement("trace", "trace", "span")
	statementSpans             = declareStatement("spans", "spans", "span")
	statementAttributeMetadata = declareStatement("attribute_metadata", "attribute metadata", "attribute metadata")
	statementServices          = declareStatement("services", "services", "service")
	statementOperations        = declareStatement("operations", "operations", "operation")
)

// statement is one of the SQL statements that the reader runs. One request of the query
// service can run several statements.
type statement struct {
	// name is the value of the label statement of the metrics, and the name of the span.
	name string
	// queriedData says what the statement queries, in the words of the error of a failed
	// query: "failed to query trace IDs".
	queriedData string
	// rowKind names the rows of the statement in the error of a failed iteration: "failed to
	// read trace ID rows".
	rowKind string
}

func declareStatement(name, queriedData, rowKind string) statement {
	statements = append(statements, statement{
		name:        name,
		queriedData: queriedData,
		rowKind:     rowKind,
	})
	return statements[len(statements)-1]
}

// statementProgress sums the progress packets of one statement. The fields are atomic because
// the driver calls addPacket on the goroutine that reads the connection.
type statementProgress struct {
	packets       atomic.Uint64
	readRowCount  atomic.Uint64
	readByteCount atomic.Uint64
}

// addPacket takes one progress packet. A packet carries what ClickHouse read since the
// previous packet, not a running total.
func (p *statementProgress) addPacket(packet *clickhouse.Progress) {
	p.packets.Add(1)
	p.readRowCount.Add(packet.Rows)
	p.readByteCount.Add(packet.Bytes)
}

// wasReported says whether the connection delivered any progress packet. An HTTP connection
// delivers none, and the rows and bytes read are then unknown and not zero. A native
// connection delivers packets for a statement that reads no rows as well (two on ClickHouse
// 26.8), so such a statement is recorded with zero.
func (p *statementProgress) wasReported() bool {
	return p.packets.Load() > 0
}
