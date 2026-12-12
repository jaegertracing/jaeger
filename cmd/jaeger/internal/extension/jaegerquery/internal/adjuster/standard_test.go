// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package adjuster

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

func TestStandardAdjusters(t *testing.T) {
	maxClockSkewAdjust := 10 * time.Second
	adjusters := StandardAdjusters(maxClockSkewAdjust)

	assert.Len(t, adjusters, 7, "Expected 7 adjusters")
	assert.IsType(t, SortCollections(), adjusters[0])
	assert.IsType(t, DeduplicateSpans(), adjusters[1])
	assert.IsType(t, DeduplicateClientServerSpanIDs(), adjusters[2])
	assert.IsType(t, CorrectClockSkew(maxClockSkewAdjust), adjusters[3])
	assert.IsType(t, NormalizeIPAttributes(), adjusters[4])
	assert.IsType(t, MoveLibraryAttributes(), adjusters[5])
	assert.IsType(t, RemoveEmptySpanLinks(), adjusters[6])
}

// TestStandardAdjustersCollapseDuplicatedSharedSpan stores a Zipkin-style shared span
// (client and server spans with the same span ID) twice, as an at-least-once
// delivery or a re-archival would, and checks that the standard adjusters show it once.
func TestStandardAdjustersCollapseDuplicatedSharedSpan(t *testing.T) {
	traceID := pcommon.TraceID([16]byte{0x5b, 0x8e, 0xff, 0xf7})
	rootID := pcommon.SpanID([8]byte{0xa9, 0xb8, 0xc7, 0xd6, 0xe5, 0xf4, 0x03, 0x12})
	sharedID := pcommon.SpanID([8]byte{0xc1, 0xd2, 0xe3, 0xf4, 0x15, 0x26, 0x37, 0x48})
	start := time.Unix(1_700_000_000, 0)

	traces := ptrace.NewTraces()
	for copyNum := 0; copyNum < 2; copyNum++ {
		// frontend: root span and the client side of the shared span
		frontend := traces.ResourceSpans().AppendEmpty()
		frontend.Resource().Attributes().PutStr("service.name", "frontend")
		frontendSpans := frontend.ScopeSpans().AppendEmpty().Spans()
		root := frontendSpans.AppendEmpty()
		root.SetTraceID(traceID)
		root.SetSpanID(rootID)
		root.SetName("root")
		root.SetKind(ptrace.SpanKindServer)
		root.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		root.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(3 * time.Millisecond)))
		client := frontendSpans.AppendEmpty()
		client.SetTraceID(traceID)
		client.SetSpanID(sharedID)
		client.SetParentSpanID(rootID)
		client.SetName("GET /api")
		client.SetKind(ptrace.SpanKindClient)
		client.SetStartTimestamp(pcommon.NewTimestampFromTime(start.Add(1 * time.Millisecond)))
		client.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(2 * time.Millisecond)))

		// backend: the server side reuses the client's span ID
		backend := traces.ResourceSpans().AppendEmpty()
		backend.Resource().Attributes().PutStr("service.name", "backend")
		server := backend.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		server.SetTraceID(traceID)
		server.SetSpanID(sharedID)
		server.SetParentSpanID(rootID)
		server.SetName("handle /api")
		server.SetKind(ptrace.SpanKindServer)
		server.SetStartTimestamp(pcommon.NewTimestampFromTime(start.Add(1100 * time.Microsecond)))
		server.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(1900 * time.Microsecond)))
	}

	for _, adjuster := range StandardAdjusters(10 * time.Second) {
		adjuster.Adjust(traces)
	}

	var spanCount int
	for i := 0; i < traces.ResourceSpans().Len(); i++ {
		rs := traces.ResourceSpans().At(i)
		for j := 0; j < rs.ScopeSpans().Len(); j++ {
			spanCount += rs.ScopeSpans().At(j).Spans().Len()
		}
	}
	assert.Equal(t, 3, spanCount, "duplicated shared-ID span must be collapsed to one copy")
}
