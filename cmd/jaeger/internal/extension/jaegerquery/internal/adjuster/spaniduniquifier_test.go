// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package adjuster

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

var (
	clientSpanID  = pcommon.SpanID([]byte{0, 0, 0, 0, 0, 0, 0, 1})
	anotherSpanID = pcommon.SpanID([]byte{1, 0, 0, 0, 0, 0, 0, 0})
)

func makeTraces() ptrace.Traces {
	traceID := pcommon.TraceID([]byte{0, 0, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 3})

	traces := ptrace.NewTraces()
	spans := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()

	clientSpan := spans.AppendEmpty()
	clientSpan.SetTraceID(traceID)
	clientSpan.SetSpanID(clientSpanID)
	clientSpan.SetKind(ptrace.SpanKindClient)

	serverSpan := spans.AppendEmpty()
	serverSpan.SetTraceID(traceID)
	serverSpan.SetSpanID(clientSpanID) // shared span ID
	serverSpan.SetKind(ptrace.SpanKindServer)

	anotherSpan := spans.AppendEmpty()
	anotherSpan.SetTraceID(traceID)
	anotherSpan.SetSpanID(anotherSpanID)
	anotherSpan.SetParentSpanID(clientSpanID)

	return traces
}

func TestSpanIDUniquifierTriggered(t *testing.T) {
	traces := makeTraces()
	deduper := DeduplicateClientServerSpanIDs()
	deduper.Adjust(traces)

	spans := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans()

	clientSpan := spans.At(0)
	assert.Equal(t, clientSpanID, clientSpan.SpanID(), "client span ID should not change")

	serverSpan := spans.At(1)
	assert.EqualValues(t, []byte{0, 0, 0, 0, 0, 0, 0, 2}, serverSpan.SpanID(), "server span ID should be reassigned")
	assert.Equal(t, clientSpanID, serverSpan.ParentSpanID(), "next server span should be this server span's parent")

	thirdSpan := spans.At(2)
	assert.Equal(t, anotherSpanID, thirdSpan.SpanID(), "3rd span ID should not change")
	assert.Equal(t, serverSpan.SpanID(), thirdSpan.ParentSpanID(), "parent of 3rd span should change to new spanID")
}

// appendServiceSpans adds a resource whose service.name is service and returns its span slice.
func appendServiceSpans(traces ptrace.Traces, service string) ptrace.SpanSlice {
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, service)
	return rs.ScopeSpans().AppendEmpty().Spans()
}

// TestSpanIDUniquifierKeepsClientChildOnClient is the regression for a Zipkin shared
// span whose client and server are different services. A child keeps the client span
// as its parent when its service.name is the client's. A child of the server, or of
// any other service, follows the server span.
func TestSpanIDUniquifierKeepsClientChildOnClient(t *testing.T) {
	traceID := pcommon.TraceID([]byte{0xf8, 0xb3, 0x20, 0xd7, 0xc0, 0x6d, 0x13, 0xbb, 0x67, 0x6f, 0xa7, 0x97, 0x0e, 0x78, 0x68, 0x94})
	sharedID := pcommon.SpanID([]byte{0, 0, 0, 0, 0, 0, 0, 0x10})
	encodeID := pcommon.SpanID([]byte{0, 0, 0, 0, 0, 0, 0, 0x30})
	ledgerID := pcommon.SpanID([]byte{0, 0, 0, 0, 0, 0, 0, 0x40})
	otherID := pcommon.SpanID([]byte{0, 0, 0, 0, 0, 0, 0, 0x50})

	traces := ptrace.NewTraces()

	checkout := appendServiceSpans(traces, "checkout")
	clientSpan := checkout.AppendEmpty()
	clientSpan.SetTraceID(traceID)
	clientSpan.SetSpanID(sharedID)
	clientSpan.SetKind(ptrace.SpanKindClient)
	clientSpan.SetName("call-payment")
	encodeSpan := checkout.AppendEmpty()
	encodeSpan.SetTraceID(traceID)
	encodeSpan.SetSpanID(encodeID)
	encodeSpan.SetParentSpanID(sharedID)
	encodeSpan.SetName("encode-request")

	payments := appendServiceSpans(traces, "payments")
	serverSpan := payments.AppendEmpty()
	serverSpan.SetTraceID(traceID)
	serverSpan.SetSpanID(sharedID)
	serverSpan.SetKind(ptrace.SpanKindServer)
	serverSpan.SetName("handle-payment")
	ledgerSpan := payments.AppendEmpty()
	ledgerSpan.SetTraceID(traceID)
	ledgerSpan.SetSpanID(ledgerID)
	ledgerSpan.SetParentSpanID(sharedID)
	ledgerSpan.SetName("ledger-write")

	other := appendServiceSpans(traces, "fraud")
	otherSpan := other.AppendEmpty()
	otherSpan.SetTraceID(traceID)
	otherSpan.SetSpanID(otherID)
	otherSpan.SetParentSpanID(sharedID)
	otherSpan.SetName("check-fraud")

	DeduplicateClientServerSpanIDs().Adjust(traces)

	checkoutSpans := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	paymentSpans := traces.ResourceSpans().At(1).ScopeSpans().At(0).Spans()
	otherSpans := traces.ResourceSpans().At(2).ScopeSpans().At(0).Spans()

	assert.Equal(t, sharedID, checkoutSpans.At(0).SpanID(), "client span ID should not change")
	assert.Equal(t, sharedID, checkoutSpans.At(1).ParentSpanID(), "client child should stay under the client span")

	server := paymentSpans.At(0)
	assert.NotEqual(t, sharedID, server.SpanID(), "server span ID should be reassigned")
	assert.Equal(t, sharedID, server.ParentSpanID(), "server span should be parented to the client span")
	assert.Equal(t, ledgerID, paymentSpans.At(1).SpanID(), "server child ID should not change")
	assert.Equal(t, server.SpanID(), paymentSpans.At(1).ParentSpanID(), "server child should move under the server span")
	assert.Equal(t, server.SpanID(), otherSpans.At(0).ParentSpanID(), "child of another service should follow the server span")
}

func TestSpanIDUniquifierSameServiceMovesEveryChild(t *testing.T) {
	sharedID := clientSpanID
	childID := anotherSpanID
	traces := ptrace.NewTraces()

	clientSpans := appendServiceSpans(traces, "api")
	clientSpan := clientSpans.AppendEmpty()
	clientSpan.SetSpanID(sharedID)
	clientSpan.SetKind(ptrace.SpanKindClient)

	serverSpans := appendServiceSpans(traces, "api")
	serverSpan := serverSpans.AppendEmpty()
	serverSpan.SetSpanID(sharedID)
	serverSpan.SetKind(ptrace.SpanKindServer)

	otherSpans := appendServiceSpans(traces, "other")
	child := otherSpans.AppendEmpty()
	child.SetSpanID(childID)
	child.SetParentSpanID(sharedID)

	DeduplicateClientServerSpanIDs().Adjust(traces)

	server := traces.ResourceSpans().At(1).ScopeSpans().At(0).Spans().At(0)
	moved := traces.ResourceSpans().At(2).ScopeSpans().At(0).Spans().At(0)
	assert.Equal(t, sharedID, server.ParentSpanID(), "server span should be parented to the client span")
	assert.Equal(t, server.SpanID(), moved.ParentSpanID(), "same-service client and server cannot be told apart, so every child follows the server span")
}

func TestSpanIDUniquifierMissingServiceMovesEveryChild(t *testing.T) {
	traces := makeTraces()
	other := appendServiceSpans(traces, "other")
	child := other.AppendEmpty()
	child.SetSpanID(pcommon.SpanID([]byte{0, 0, 0, 0, 0, 0, 0, 9}))
	child.SetParentSpanID(clientSpanID)

	DeduplicateClientServerSpanIDs().Adjust(traces)

	server := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(1)
	moved := traces.ResourceSpans().At(1).ScopeSpans().At(0).Spans().At(0)
	assert.Equal(t, server.SpanID(), moved.ParentSpanID(), "missing service names cannot be told apart, so every child follows the server span")
}

func TestSpanIDUniquifierNotTriggered(t *testing.T) {
	traces := makeTraces()
	spans := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans()

	// only copy server span and random span
	newSpans := ptrace.NewSpanSlice()
	spans.At(1).CopyTo(newSpans.AppendEmpty())
	spans.At(2).CopyTo(newSpans.AppendEmpty())
	newSpans.CopyTo(spans)

	deduper := DeduplicateClientServerSpanIDs()
	deduper.Adjust(traces)

	gotSpans := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans()

	serverSpanID := clientSpanID // for better readability
	serverSpan := gotSpans.At(0)
	assert.Equal(t, serverSpanID, serverSpan.SpanID(), "server span ID should be unchanged")

	thirdSpan := gotSpans.At(1)
	assert.Equal(t, anotherSpanID, thirdSpan.SpanID(), "3rd span ID should not change")
}

func TestSpanIDUniquifierError(t *testing.T) {
	traces := makeTraces()

	maxID := pcommon.SpanID([8]byte{255, 255, 255, 255, 255, 255, 255, 255})

	deduper := &spanIDDeduper{
		hasClientSpanByID: make(map[pcommon.SpanID]bool),
		// instead of 0 start at the last possible value to cause an error
		maxUsedID: maxID,
	}
	deduper.adjust(traces)

	span := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(1)
	warnings := jptrace.GetWarnings(span)
	require.Equal(t, []string{"cannot assign unique span ID, too many spans in the trace"}, warnings)
}

// makeSharedSpanIDTraces returns numServers server spans that all use clientSpanID,
// followed by a client span with the same ID when withClient is set.
func makeSharedSpanIDTraces(numServers int, withClient bool) ptrace.Traces {
	traces := ptrace.NewTraces()
	spans := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for range numServers {
		serverSpan := spans.AppendEmpty()
		serverSpan.SetSpanID(clientSpanID)
		serverSpan.SetKind(ptrace.SpanKindServer)
	}
	if withClient {
		clientSpan := spans.AppendEmpty()
		clientSpan.SetSpanID(clientSpanID)
		clientSpan.SetKind(ptrace.SpanKindClient)
	}
	return traces
}

func countDistinctSpanIDs(spans ptrace.SpanSlice) int {
	ids := make(map[pcommon.SpanID]struct{}, spans.Len())
	for i := 0; i < spans.Len(); i++ {
		ids[spans.At(i).SpanID()] = struct{}{}
	}
	return len(ids)
}

func TestSpanIDUniquifierManySpansShareID(t *testing.T) {
	const numServers = 500

	t.Run("with client span", func(t *testing.T) {
		traces := makeSharedSpanIDTraces(numServers, true)
		DeduplicateClientServerSpanIDs().Adjust(traces)

		spans := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
		assert.Equal(t, clientSpanID, spans.At(numServers).SpanID(), "client span ID should not change")
		assert.Equal(t, numServers+1, countDistinctSpanIDs(spans), "every server span should get its own span ID")
	})

	t.Run("without client span", func(t *testing.T) {
		traces := makeSharedSpanIDTraces(numServers, false)
		DeduplicateClientServerSpanIDs().Adjust(traces)

		spans := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
		assert.Equal(t, clientSpanID, spans.At(0).SpanID(), "server span ID should not change")
		assert.Equal(t, 1, countDistinctSpanIDs(spans), "server span IDs should not change")
	})
}

func BenchmarkDeduplicateClientServerSpanIDs(b *testing.B) {
	for _, numServers := range []int{1_000, 10_000, 100_000} {
		b.Run("servers="+strconv.Itoa(numServers), func(b *testing.B) {
			traces := makeSharedSpanIDTraces(numServers, true)
			spans := traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
			deduper := DeduplicateClientServerSpanIDs()
			for b.Loop() {
				b.StopTimer()
				// restore the shared IDs that the previous iteration replaced
				for i := range numServers {
					spans.At(i).SetSpanID(clientSpanID)
					spans.At(i).SetParentSpanID(pcommon.NewSpanIDEmpty())
				}
				b.StartTimer()
				deduper.Adjust(traces)
			}
		})
	}
}
