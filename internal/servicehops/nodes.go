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
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// NoParent is the value of Node.Parent for a node that no hop leads to.
const NoParent = -1

// noSpan is the index of the parent of a span whose parent is not in the trace.
const noSpan = -1

// Node is the set of spans that one service instance produces while it handles
// one inbound call. A synthetic node stands for a callee that reported no
// spans, so it has no spans.
type Node struct {
	// Entry is the span through which the call entered the service instance.
	// It is empty for a synthetic node.
	Entry pcommon.SpanID
	// Spans holds every span of the node, the entry span included, sorted by
	// start time and then by ID.
	Spans []pcommon.SpanID
	// Parent is the index of the parent node in the slice that Split returns,
	// or NoParent.
	Parent int
	// CallerSpan is the span of the parent node from which the hop to this
	// node was made. It is empty when Parent is NoParent.
	CallerSpan pcommon.SpanID
	// Service and Instance are the service.name and service.instance.id of the
	// resource of the entry span. Instance is empty when the resource has none.
	// For a synthetic node, Service is the name that RFC 0023, section 3.3
	// gives the callee and Instance is empty.
	Service  string
	Instance string
	// Endpoint is the name of the entry span, or the name of the caller span
	// for a synthetic node.
	Endpoint string
	// Synthetic reports whether the node stands for a callee that reported no
	// spans.
	Synthetic bool
	// Duration is the duration of the entry span, or of the caller span for a
	// synthetic node.
	Duration time.Duration
	// SelfTime is Duration minus the time during which the node waits for its
	// child nodes, by RFC 0023, section 4.2.
	SelfTime time.Duration
	// HasError reports whether the node counts as an error: its entry span has
	// an error status, or its caller span is a CLIENT or PRODUCER span with an
	// error status.
	HasError bool
}

// span holds what Split reads from a span of the trace.
type span struct {
	id       pcommon.SpanID
	parentID pcommon.SpanID
	start    pcommon.Timestamp
	end      pcommon.Timestamp
	// hasError reports whether the span has an error status.
	hasError   bool
	kind       ptrace.SpanKind
	service    string
	instance   string
	name       string
	attributes pcommon.Map
}

// spanForest is the spans of a trace with their parent relation.
type spanForest struct {
	spans []span
	// parentOf[i] is the index of the parent of span i, or noSpan. It has no cycle.
	parentOf []int
	// parentsFirst lists the indexes of all spans with every span after its parent.
	parentsFirst []int
}

// Split splits a trace into nodes by the rules of RFC 0023, sections 3.2 and
// 3.3. The nodes are in depth-first order: a node comes before its child
// nodes, and the nodes without a parent node and the child nodes of one node
// are sorted by the start time of their entry span and then by its ID. A
// synthetic node is sorted by its caller span. For a trace with unique span
// IDs and no cycle of parent span IDs, the result does not depend on the order
// of the spans in the trace.
//
// Split does not recurse, so the depth of the trace does not grow the stack.
func Split(traces ptrace.Traces) []Node {
	forest := newSpanForest(readSpans(traces))
	spans, parentOf := forest.spans, forest.parentOf

	var nodes []Node
	// timingSpanOf[n] is the index of the span that gives node n its interval
	// and its place among its siblings: the entry span, or the caller span of
	// a synthetic node.
	var timingSpanOf []int
	nodeOf := make([]int, len(spans))
	for _, i := range forest.parentsFirst {
		if !startsNode(spans, parentOf, i) {
			nodeOf[i] = nodeOf[parentOf[i]]
			continue
		}
		nodeOf[i] = len(nodes)
		timingSpanOf = append(timingSpanOf, i)
		node := Node{
			Entry:    spans[i].id,
			Parent:   NoParent,
			Service:  spans[i].service,
			Instance: spans[i].instance,
			Endpoint: spans[i].name,
		}
		if parent := parentOf[i]; parent != noSpan {
			node.Parent = nodeOf[parent]
			node.CallerSpan = spans[parent].id
		}
		nodes = append(nodes, node)
	}
	// isEntry is built before the synthetic nodes are added, while every node
	// has an entry span.
	isEntry := make([]bool, len(spans))
	for _, entry := range timingSpanOf {
		isEntry[entry] = true
	}

	compareSpans := func(a, b int) int {
		return cmp.Or(
			cmp.Compare(spans[a].start, spans[b].start),
			bytes.Compare(spans[a].id[:], spans[b].id[:]),
		)
	}
	// spansOf[n] holds the indexes of the spans of node n.
	// Count spans per node so we allocate a single backing slice instead of len(nodes) slices.
	spanCounts := make([]int, len(nodes))
	for i := range spans {
		spanCounts[nodeOf[i]]++
	}
	offsets := make([]int, len(nodes)+1)
	for n, c := range spanCounts {
		offsets[n+1] = offsets[n] + c
	}
	flatSpans := make([]int, len(spans))
	cursor := make([]int, len(nodes))
	copy(cursor, offsets[:len(nodes)])
	for i := range spans {
		n := nodeOf[i]
		flatSpans[cursor[n]] = i
		cursor[n]++
	}
	// All nodes share the allNodeSpans backing array; callers must not mutate Node.Spans in place.
	allNodeSpans := make([]pcommon.SpanID, len(spans))
	for nodeIndex := range nodes {
		start, end := offsets[nodeIndex], offsets[nodeIndex+1]
		spanIndexes := flatSpans[start:end]
		slices.SortFunc(spanIndexes, compareSpans)
		nodeSpans := allNodeSpans[start:end:end]
		for j, i := range spanIndexes {
			nodeSpans[j] = spans[i].id
		}
		nodes[nodeIndex].Spans = nodeSpans
	}

	for _, caller := range syntheticNodeCallers(forest, isEntry, compareSpans) {
		timingSpanOf = append(timingSpanOf, caller.index)
		nodes = append(nodes, Node{
			Parent:     nodeOf[caller.index],
			CallerSpan: spans[caller.index].id,
			Service:    caller.calleeService,
			Endpoint:   spans[caller.index].name,
			Synthetic:  true,
		})
	}
	setStatistics(nodes, forest, timingSpanOf)
	return depthFirstOrder(nodes, func(a, b int) int {
		return compareSpans(timingSpanOf[a], timingSpanOf[b])
	})
}

// readSpans returns the spans of the trace with the fields that Split reads.
func readSpans(traces ptrace.Traces) []span {
	spans := make([]span, 0, traces.SpanCount())
	for pos, otelSpan := range jptrace.SpanIter(traces) {
		s := span{
			id:         otelSpan.SpanID(),
			parentID:   otelSpan.ParentSpanID(),
			start:      otelSpan.StartTimestamp(),
			end:        otelSpan.EndTimestamp(),
			hasError:   otelSpan.Status().Code() == ptrace.StatusCodeError,
			kind:       otelSpan.Kind(),
			name:       otelSpan.Name(),
			attributes: otelSpan.Attributes(),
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

// newSpanForest finds the parent of each span. Where the parent span IDs of a
// malformed trace form a cycle, the span at which the cycle is found is
// treated as a span without a parent, so that the spans form a forest.
func newSpanForest(spans []span) spanForest {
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
	parentsFirst := make([]int, 0, len(spans))
	var path []int
	for i := range spans {
		// Walk toward the root over the spans that no earlier walk visited.
		path = path[:0]
		current := i
		for current != noSpan && state[current] == unvisited {
			state[current] = onCurrentPath
			path = append(path, current)
			current = parentOf[current]
		}
		if current != noSpan && state[current] == onCurrentPath {
			parentOf[current] = noSpan
			// The span at which the cycle closed now has no parent. The path is
			// rotated to end at it, so that the reversed path below still lists
			// every span after its parent.
			cycleClosedAt := slices.Index(path, current)
			path = append(path[cycleClosedAt+1:], path[:cycleClosedAt+1]...)
		}
		// The walk went from child to parent, and the parent of its last span
		// is already listed, so the path is listed in reverse.
		for _, onPath := range slices.Backward(path) {
			state[onPath] = acyclic
			parentsFirst = append(parentsFirst, onPath)
		}
	}
	return spanForest{
		spans:        spans,
		parentOf:     parentOf,
		parentsFirst: parentsFirst,
	}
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
	return childReceives && parent.makesCall()
}

// makesCall reports whether the span is the caller side of a call.
func (s span) makesCall() bool {
	return s.kind == ptrace.SpanKindClient || s.kind == ptrace.SpanKindProducer
}

// depthFirstOrder returns the nodes in depth-first order, with a node before
// its child nodes and with the nodes without a parent node and the child nodes
// of one node in the order of compareNodes, which compares two nodes by their
// indexes. It rewrites the Parent indexes to the new order.
func depthFirstOrder(nodes []Node, compareNodes func(a, b int) int) []Node {
	childCounts := make([]int, len(nodes))
	rootCount := 0
	for i := range nodes {
		if parent := nodes[i].Parent; parent == NoParent {
			rootCount++
		} else {
			childCounts[parent]++
		}
	}
	offsets := make([]int, len(nodes)+1)
	for i, c := range childCounts {
		offsets[i+1] = offsets[i] + c
	}
	// Parent child-lists share the flatChildren backing array; each slice is sorted/reversed in place and consumed once.
	flatChildren := make([]int, len(nodes)-rootCount)
	cursor := make([]int, len(nodes))
	copy(cursor, offsets[:len(nodes)])
	roots := make([]int, 0, rootCount)
	for i := range nodes {
		if parent := nodes[i].Parent; parent == NoParent {
			roots = append(roots, i)
		} else {
			flatChildren[cursor[parent]] = i
			cursor[parent]++
		}
	}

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
			node.Parent = newIndexOf[node.Parent]
		}
		orderedNodes = append(orderedNodes, node)
		children := flatChildren[offsets[current]:offsets[current+1]]
		slices.SortFunc(children, compareNodes)
		slices.Reverse(children)
		nodesToVisit = append(nodesToVisit, children...)
	}
	return orderedNodes
}
