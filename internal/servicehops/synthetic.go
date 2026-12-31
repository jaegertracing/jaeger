// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"slices"
)

// calleeServiceAttributes lists the span attributes that name the callee of a
// call, in the order of RFC 0023, section 3.3. The first one that a span
// carries gives the service name of a synthetic service node. Where the semantic
// conventions renamed an attribute, the newest name comes first.
var calleeServiceAttributes = []string{
	// These four name the peer service.
	"server.service.name",
	"service.peer.name",
	"peer.service.name",
	"peer.service",
	// This one names the messaging destination.
	"messaging.destination.name",
	// These two name the database.
	"db.namespace",
	"db.name",
	// These two name the kind of the database.
	"db.system.name",
	"db.system",
	// This one names the address of the server.
	"server.address",
}

// syntheticServiceNodeCaller is a span whose callee reported no spans, so that
// it becomes the caller span of a synthetic service node.
type syntheticServiceNodeCaller struct {
	// index is the index of the span in spanForest.spans.
	index int
	// calleeService is the service name of the synthetic service node.
	calleeService string
}

// syntheticServiceNodeCallers returns the spans that add a synthetic service
// node by RFC 0023, section 3.3: each CLIENT or PRODUCER span that has no entry
// span below it at any depth and no CLIENT or PRODUCER span above it in its
// service node. isEntry reports for each span whether it is the entry span of a
// service node, and compareSpans orders two spans by start time and then by ID.
func syntheticServiceNodeCallers(
	forest spanForest,
	isEntry []bool,
	compareSpans func(a, b int) int,
) []syntheticServiceNodeCaller {
	spans, parentOf := forest.spans, forest.parentOf

	// hasEntryBelow[i] reports whether an entry span is below span i. Children
	// are read before their parents, so each span passes the fact upward once.
	hasEntryBelow := make([]bool, len(spans))
	for _, i := range slices.Backward(forest.parentsFirst) {
		if parent := parentOf[i]; parent != noSpan && (isEntry[i] || hasEntryBelow[i]) {
			hasEntryBelow[parent] = true
		}
	}

	// outermostClientSpanOf[i] is the index of the outermost CLIENT or PRODUCER
	// span that is span i or is above it in the service node of span i, or
	// noSpan.
	outermostClientSpanOf := make([]int, len(spans))
	depthOf := make([]int, len(spans))
	// clientSpansBelowOf holds, for an outermost span, the CLIENT and PRODUCER
	// spans below it in its service node.
	clientSpansBelowOf := make(map[int][]int)
	for _, i := range forest.parentsFirst {
		outermostClientSpanOf[i] = noSpan
		if parent := parentOf[i]; parent != noSpan {
			depthOf[i] = depthOf[parent] + 1
			if !isEntry[i] {
				outermostClientSpanOf[i] = outermostClientSpanOf[parent]
			}
		}
		if !spans[i].makesCall() {
			continue
		}
		if outermostClientSpan := outermostClientSpanOf[i]; outermostClientSpan != noSpan {
			clientSpansBelowOf[outermostClientSpan] = append(clientSpansBelowOf[outermostClientSpan], i)
		} else {
			outermostClientSpanOf[i] = i
		}
	}

	var callers []syntheticServiceNodeCaller
	for i := range spans {
		if outermostClientSpanOf[i] != i || hasEntryBelow[i] {
			continue
		}
		// The spans below are tried the nearest first, then the earliest first.
		clientSpansBelow := clientSpansBelowOf[i]
		slices.SortFunc(clientSpansBelow, func(a, b int) int {
			return cmp.Or(cmp.Compare(depthOf[a], depthOf[b]), compareSpans(a, b))
		})
		callers = append(callers, syntheticServiceNodeCaller{
			index:         i,
			calleeService: calleeService(spans, i, clientSpansBelow),
		})
	}
	return callers
}

// calleeService returns the service name of the synthetic service node of a
// caller span. The attributes are tried on the caller span first and then on
// each of clientSpansBelow, so an attribute late in the list on the caller span
// wins over an earlier one on a span below it. An attribute with an empty value
// names nothing.
func calleeService(spans []span, callerSpan int, clientSpansBelow []int) string {
	for _, key := range calleeServiceAttributes {
		if value, ok := spans[callerSpan].attributes.Get(key); ok && value.AsString() != "" {
			return value.AsString()
		}
	}
	for _, i := range clientSpansBelow {
		for _, key := range calleeServiceAttributes {
			if value, ok := spans[i].attributes.Get(key); ok && value.AsString() != "" {
				return value.AsString()
			}
		}
	}
	// No span names the callee. The name is computed from the caller, so that
	// the same call has the same name in every trace.
	caller := spans[callerSpan]
	nameHash := fnv.New32a()
	_, _ = nameHash.Write([]byte(caller.service)) // a hash.Hash never returns an error
	_, _ = nameHash.Write([]byte{0})
	_, _ = nameHash.Write([]byte(caller.name))
	return fmt.Sprintf("synthetic-%08x", nameHash.Sum32())
}
