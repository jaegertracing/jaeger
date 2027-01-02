// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// Package servicehops is the reference implementation of RFC 0023
// (docs/rfc/0023-service-hops.md). It splits a trace into service nodes, one
// for each inbound call that a service instance handles, and computes the
// derivations that the views are built from.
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

// NoParent is the value of ServiceNode.ParentIndex for a service node that no
// hop leads to.
const NoParent = -1

// noSpan is the index of the parent of a span whose parent is not in the trace.
const noSpan = -1

// ServiceNode is the set of spans that one service instance produces while it
// handles one inbound call. A synthetic service node stands for a callee that
// reported no spans, so it has no spans.
type ServiceNode struct {
	// EntrySpan is the span through which the call entered the service instance.
	// It is empty for a synthetic service node.
	EntrySpan pcommon.SpanID
	// Spans holds every span of the service node, the entry span included,
	// sorted by start time and then by ID.
	Spans []pcommon.SpanID
	// ParentIndex is the index of the parent service node in the slice that
	// SplitIntoServiceNodes returns, or NoParent.
	ParentIndex int
	// CallerSpan is the span of the parent service node from which the hop to
	// this service node was made. It is empty when ParentIndex is NoParent.
	CallerSpan pcommon.SpanID
	// Service and Instance are the service.name and service.instance.id of the
	// resource of the entry span. Instance is empty when the resource has none.
	// For a synthetic service node, Service is the name that RFC 0023, section
	// 3.3 gives the callee and Instance is empty.
	Service  string
	Instance string
	// Endpoint is the name of the entry span, or the name of the caller span
	// for a synthetic service node.
	Endpoint string
	// IsSynthetic reports whether the service node stands for a callee that
	// reported no spans.
	IsSynthetic bool
	// Duration is the duration of the entry span, or of the caller span for a
	// synthetic service node.
	Duration time.Duration
	// SelfTime is Duration minus the time during which the service node waits
	// for its child service nodes, by RFC 0023, section 4.2.
	SelfTime time.Duration
	// HasError reports whether the service node counts as an error: its entry
	// span has an error status, or its caller span is a CLIENT or PRODUCER span
	// with an error status.
	HasError bool
}

// span holds what SplitIntoServiceNodes reads from a span of the trace.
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

// SplitIntoServiceNodes splits a trace into service nodes by the rules of RFC
// 0023, sections 3.2 and 3.3. The service nodes are in depth-first order: a
// service node comes before its children, and the service nodes without a
// parent and the children of one service node are sorted by the start time of
// their entry span and then by its ID. A synthetic service node is sorted by
// its caller span. For a trace with unique span IDs and no cycle of parent span
// IDs, the result does not depend on the order of the spans in the trace.
//
// SplitIntoServiceNodes does not recurse, so the depth of the trace does not
// grow the stack.
func SplitIntoServiceNodes(traces ptrace.Traces) []ServiceNode {
	forest := newSpanForest(readSpans(traces))
	spans, parentOf := forest.spans, forest.parentOf

	var serviceNodes []ServiceNode
	// timingSpanOf[n] is the index of the span that gives service node n its
	// interval and its place among its siblings: the entry span, or the caller
	// span of a synthetic service node.
	var timingSpanOf []int
	serviceNodeOf := make([]int, len(spans))
	for _, i := range forest.parentsFirst {
		if !isEntrySpan(spans, parentOf, i) {
			serviceNodeOf[i] = serviceNodeOf[parentOf[i]]
			continue
		}
		serviceNodeOf[i] = len(serviceNodes)
		timingSpanOf = append(timingSpanOf, i)
		serviceNode := ServiceNode{
			EntrySpan:   spans[i].id,
			ParentIndex: NoParent,
			Service:     spans[i].service,
			Instance:    spans[i].instance,
			Endpoint:    spans[i].name,
		}
		if parent := parentOf[i]; parent != noSpan {
			serviceNode.ParentIndex = serviceNodeOf[parent]
			serviceNode.CallerSpan = spans[parent].id
		}
		serviceNodes = append(serviceNodes, serviceNode)
	}
	// isEntry is built before the synthetic service nodes are added, while every
	// service node has an entry span.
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
	// spansOf[n] holds the indexes of the spans of service node n.
	// Count spans per service node so we allocate a single backing slice instead of len(serviceNodes) slices.
	spanCounts := make([]int, len(serviceNodes))
	for i := range spans {
		spanCounts[serviceNodeOf[i]]++
	}
	offsets := make([]int, len(serviceNodes)+1)
	for n, c := range spanCounts {
		offsets[n+1] = offsets[n] + c
	}
	flatSpans := make([]int, len(spans))
	cursor := make([]int, len(serviceNodes))
	copy(cursor, offsets[:len(serviceNodes)])
	for i := range spans {
		n := serviceNodeOf[i]
		flatSpans[cursor[n]] = i
		cursor[n]++
	}
	// All service nodes share the allServiceNodeSpans backing array; callers must not mutate ServiceNode.Spans in place.
	allServiceNodeSpans := make([]pcommon.SpanID, len(spans))
	for serviceNodeIndex := range serviceNodes {
		start, end := offsets[serviceNodeIndex], offsets[serviceNodeIndex+1]
		spanIndexes := flatSpans[start:end]
		slices.SortFunc(spanIndexes, compareSpans)
		serviceNodeSpans := allServiceNodeSpans[start:end:end]
		for j, i := range spanIndexes {
			serviceNodeSpans[j] = spans[i].id
		}
		serviceNodes[serviceNodeIndex].Spans = serviceNodeSpans
	}

	for _, caller := range syntheticServiceNodeCallers(forest, isEntry, compareSpans) {
		timingSpanOf = append(timingSpanOf, caller.index)
		serviceNodes = append(serviceNodes, ServiceNode{
			ParentIndex: serviceNodeOf[caller.index],
			CallerSpan:  spans[caller.index].id,
			Service:     caller.calleeService,
			Endpoint:    spans[caller.index].name,
			IsSynthetic: true,
		})
	}
	setStatistics(serviceNodes, forest, timingSpanOf)
	return depthFirstOrder(serviceNodes, func(a, b int) int {
		return compareSpans(timingSpanOf[a], timingSpanOf[b])
	})
}

// readSpans returns the spans of the trace with the fields that
// SplitIntoServiceNodes reads.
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

// isEntrySpan reports whether the span at index i received a call from its
// parent, or has no parent in the trace.
func isEntrySpan(spans []span, parentOf []int, i int) bool {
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

// depthFirstOrder returns the service nodes in depth-first order, with a
// service node before its children and with the service nodes without a parent
// and the children of one service node in the order of compareServiceNodes,
// which compares two service nodes by their indexes. It rewrites the
// ParentIndex values to the new order.
func depthFirstOrder(serviceNodes []ServiceNode, compareServiceNodes func(a, b int) int) []ServiceNode {
	childCounts := make([]int, len(serviceNodes))
	rootCount := 0
	for i := range serviceNodes {
		if parent := serviceNodes[i].ParentIndex; parent == NoParent {
			rootCount++
		} else {
			childCounts[parent]++
		}
	}
	offsets := make([]int, len(serviceNodes)+1)
	for i, c := range childCounts {
		offsets[i+1] = offsets[i] + c
	}
	// Parent child-lists share the flatChildren backing array; each slice is sorted/reversed in place and consumed once.
	flatChildren := make([]int, len(serviceNodes)-rootCount)
	cursor := make([]int, len(serviceNodes))
	copy(cursor, offsets[:len(serviceNodes)])
	roots := make([]int, 0, rootCount)
	for i := range serviceNodes {
		if parent := serviceNodes[i].ParentIndex; parent == NoParent {
			roots = append(roots, i)
		} else {
			flatChildren[cursor[parent]] = i
			cursor[parent]++
		}
	}

	slices.SortFunc(roots, compareServiceNodes)
	slices.Reverse(roots)
	pendingServiceNodes := roots
	newIndexOf := make([]int, len(serviceNodes))
	orderedServiceNodes := make([]ServiceNode, 0, len(serviceNodes))
	for len(pendingServiceNodes) > 0 {
		current := pendingServiceNodes[len(pendingServiceNodes)-1]
		pendingServiceNodes = pendingServiceNodes[:len(pendingServiceNodes)-1]
		newIndexOf[current] = len(orderedServiceNodes)
		serviceNode := serviceNodes[current]
		if serviceNode.ParentIndex != NoParent {
			serviceNode.ParentIndex = newIndexOf[serviceNode.ParentIndex]
		}
		orderedServiceNodes = append(orderedServiceNodes, serviceNode)
		children := flatChildren[offsets[current]:offsets[current+1]]
		slices.SortFunc(children, compareServiceNodes)
		slices.Reverse(children)
		pendingServiceNodes = append(pendingServiceNodes, children...)
	}
	return orderedServiceNodes
}
