// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// Package servicehops is the reference implementation of RFC 0023
// (docs/rfc/0023-service-hops.md). It splits a trace into nodes, one for each
// visit of the request to a service instance, and computes the derivations
// that the views are built from.
package servicehops

import (
	"bytes"
	"cmp"
	"slices"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// NoParent is the value of Node.Parent for a node that no hop leads to.
const NoParent = -1

const (
	// noSpan is the index of the parent of a span whose parent is not in the trace.
	noSpan = -1
	// nodeUnknown marks a span whose node is not yet known.
	nodeUnknown = -1
)

// Node is the set of spans that one service instance produces while it handles
// one inbound call.
type Node struct {
	// Entry is the span through which the call entered the service instance.
	Entry pcommon.SpanID
	// Spans holds every span of the node, the entry span included, sorted by
	// start time and then by ID.
	Spans []pcommon.SpanID
	// Parent is the index of the parent node in the slice that Split returns,
	// or NoParent.
	Parent int
	// CallerSpan is the parent of the entry span, which is a span of the parent
	// node. It is empty when Parent is NoParent.
	CallerSpan pcommon.SpanID
	// Service and Instance are the service.name and service.instance.id of the
	// resource of the entry span. Instance is empty when the resource has none.
	Service  string
	Instance string
	// Endpoint is the name of the entry span.
	Endpoint string
}

// span holds what Split reads from a span of the trace.
type span struct {
	id       pcommon.SpanID
	parentID pcommon.SpanID
	start    pcommon.Timestamp
	kind     ptrace.SpanKind
	service  string
	instance string
	name     string
}

// Split splits a trace into nodes by the rule of RFC 0023, section 3.2. The
// nodes are in depth-first order: a node comes before its child nodes, and the
// nodes without a parent node and the child nodes of one node are sorted by the start time of
// their entry span and then by its ID. For a trace with unique span
// IDs and no cycle of parent span IDs, the result does not depend on the order
// of the spans in the trace.
//
// Split does not recurse, so the depth of the trace does not grow the stack.
func Split(traces ptrace.Traces) []Node {
	spans := readSpans(traces)
	parentOf := parentIndexes(spans)

	var nodes []Node
	// entryOf[n] is the index of the entry span of node n.
	var entryOf []int
	nodeOf := make([]int, len(spans))
	for i := range nodeOf {
		nodeOf[i] = nodeUnknown
	}
	var path []int
	for i := range spans {
		// Walk toward the root until a span whose node is known, or a span
		// that starts a node. Every span on the way belongs to that node.
		path = path[:0]
		current := i
		for nodeOf[current] == nodeUnknown && !startsNode(spans, parentOf, current) {
			path = append(path, current)
			current = parentOf[current]
		}
		if nodeOf[current] == nodeUnknown {
			nodeOf[current] = len(nodes)
			entryOf = append(entryOf, current)
			nodes = append(nodes, Node{
				Entry:    spans[current].id,
				Parent:   NoParent,
				Service:  spans[current].service,
				Instance: spans[current].instance,
				Endpoint: spans[current].name,
			})
		}
		for _, onPath := range path {
			nodeOf[onPath] = nodeOf[current]
		}
	}

	// spansOf[n] holds the indexes of the spans of node n.
	spansOf := make([][]int, len(nodes))
	for i := range spans {
		nodeIndex := nodeOf[i]
		spansOf[nodeIndex] = append(spansOf[nodeIndex], i)
		// The entry span is found by index and not by ID, because a malformed
		// trace can repeat a span ID inside one node.
		if parent := parentOf[i]; i == entryOf[nodeIndex] && parent != noSpan {
			nodes[nodeIndex].Parent = nodeOf[parent]
			nodes[nodeIndex].CallerSpan = spans[parent].id
		}
	}
	compareSpans := func(a, b int) int {
		return cmp.Or(
			cmp.Compare(spans[a].start, spans[b].start),
			bytes.Compare(spans[a].id[:], spans[b].id[:]),
		)
	}
	for nodeIndex, spanIndexes := range spansOf {
		slices.SortFunc(spanIndexes, compareSpans)
		for _, i := range spanIndexes {
			nodes[nodeIndex].Spans = append(nodes[nodeIndex].Spans, spans[i].id)
		}
	}
	return depthFirstOrder(nodes, func(a, b int) int {
		return compareSpans(entryOf[a], entryOf[b])
	})
}

// readSpans returns the spans of the trace with the fields that Split reads.
func readSpans(traces ptrace.Traces) []span {
	spans := make([]span, 0, traces.SpanCount())
	for pos, otelSpan := range jptrace.SpanIter(traces) {
		s := span{
			id:       otelSpan.SpanID(),
			parentID: otelSpan.ParentSpanID(),
			start:    otelSpan.StartTimestamp(),
			kind:     otelSpan.Kind(),
			name:     otelSpan.Name(),
		}
		attributes := pos.Resource.Resource().Attributes()
		if service, ok := attributes.Get(otelsemconv.ServiceNameKey); ok {
			s.service = service.AsString()
		}
		if instance, ok := attributes.Get(otelsemconv.ServiceInstanceIDKey); ok {
			s.instance = instance.AsString()
		}
		spans = append(spans, s)
	}
	return spans
}

// parentIndexes returns, for each span, the index of its parent, or noSpan
// when the parent is not in the trace. The result has no cycle: where the
// parent span IDs of a malformed trace form one, the span at which the cycle
// is found is treated as a span without a parent, so that the nodes form a
// forest.
func parentIndexes(spans []span) []int {
	indexByID := make(map[pcommon.SpanID]int, len(spans))
	for i, s := range spans {
		indexByID[s.id] = i
	}
	parentOf := make([]int, len(spans))
	for i, s := range spans {
		parent, ok := indexByID[s.parentID]
		if !ok {
			parent = noSpan
		}
		parentOf[i] = parent
	}

	const (
		unvisited = iota
		onCurrentPath
		acyclic
	)
	state := make([]int, len(spans))
	var path []int
	for i := range spans {
		path = path[:0]
		current := i
		for current != noSpan && state[current] == unvisited {
			state[current] = onCurrentPath
			path = append(path, current)
			current = parentOf[current]
		}
		if current != noSpan && state[current] == onCurrentPath {
			parentOf[current] = noSpan
		}
		for _, onPath := range path {
			state[onPath] = acyclic
		}
	}
	return parentOf
}

// startsNode reports whether the span at index i received a call from its
// parent, or has no parent in the trace.
func startsNode(spans []span, parentOf []int, i int) bool {
	if parentOf[i] == noSpan {
		return true
	}
	child, parent := spans[i], spans[parentOf[i]]
	return inDifferentInstances(child, parent) || kindsFormCall(child, parent)
}

// inDifferentInstances reports whether the resources of a span and its parent
// show that different service instances produced them. A span without an
// instance ID shows nothing about its instance.
func inDifferentInstances(child, parent span) bool {
	if child.service != parent.service {
		return true
	}
	return child.instance != "" && parent.instance != "" && child.instance != parent.instance
}

// kindsFormCall reports whether the kinds of a span and its parent are the two
// sides of one call.
func kindsFormCall(child, parent span) bool {
	childReceives := child.kind == ptrace.SpanKindServer || child.kind == ptrace.SpanKindConsumer
	parentSends := parent.kind == ptrace.SpanKindClient || parent.kind == ptrace.SpanKindProducer
	return childReceives && parentSends
}

// depthFirstOrder returns the nodes in depth-first order, with a node before
// its child nodes and with the nodes without a parent node and the child nodes of one node in
// the order of compareNodes, which compares two nodes by their indexes. It
// rewrites the Parent indexes to the new order.
func depthFirstOrder(nodes []Node, compareNodes func(a, b int) int) []Node {
	var roots []int
	childrenOf := make([][]int, len(nodes))
	for i, node := range nodes {
		if node.Parent == NoParent {
			roots = append(roots, i)
		} else {
			childrenOf[node.Parent] = append(childrenOf[node.Parent], i)
		}
	}

	// nodesToVisit is a stack with the next node to visit on top, so each group of
	// siblings is pushed in reverse order.
	slices.SortFunc(roots, compareNodes)
	slices.Reverse(roots)
	nodesToVisit := roots
	newIndexOf := make([]int, len(nodes))
	orderedNodes := make([]Node, 0, len(nodes))
	for len(nodesToVisit) > 0 {
		current := nodesToVisit[len(nodesToVisit)-1]
		nodesToVisit = nodesToVisit[:len(nodesToVisit)-1]
		newIndexOf[current] = len(orderedNodes)
		node := nodes[current]
		if node.Parent != NoParent {
			// The parent was visited first, so its new index is known.
			node.Parent = newIndexOf[node.Parent]
		}
		orderedNodes = append(orderedNodes, node)
		children := childrenOf[current]
		slices.SortFunc(children, compareNodes)
		slices.Reverse(children)
		nodesToVisit = append(nodesToVisit, children...)
	}
	return orderedNodes
}
