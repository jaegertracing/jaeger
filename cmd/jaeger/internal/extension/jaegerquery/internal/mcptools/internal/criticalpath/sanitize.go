// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package criticalpath

import (
	"cmp"
	"slices"

	"go.opentelemetry.io/collector/pdata/pcommon"
)

// removeOverflowingChildren removes or adjusts child spans that overflow their parent's time range.
// An overflowing child span is one whose time range falls outside its parent span's time range.
// The function adjusts the start time and duration of overflowing child spans
// to ensure they fit within the time range of their parent span.
func removeOverflowingChildren(spanMap map[pcommon.SpanID]CPSpan) map[pcommon.SpanID]CPSpan {
	// Get all span IDs, ordered so that a span follows its parent: a span
	// is sanitized against its parent's bounds, so the parent must already
	// have its final bounds when the child is processed.
	spanIDs := spanIDsInParentFirstOrder(spanMap)

	for _, spanID := range spanIDs {
		span, ok := spanMap[spanID]
		if !ok || span.ParentSpanID.IsEmpty() {
			continue
		}

		// parentSpan will be undefined when its parent was dropped previously
		parentSpan, parentExists := spanMap[span.ParentSpanID]
		if !parentExists {
			// Drop the child spans of dropped parent span
			delete(spanMap, span.SpanID)
			continue
		}

		childEndTime := span.StartTime + span.Duration
		parentEndTime := parentSpan.StartTime + parentSpan.Duration

		if span.StartTime >= parentSpan.StartTime {
			if span.StartTime >= parentEndTime {
				// child outside of parent range => drop the child span
				//      |----parent----|
				//                        |----child--|
				delete(spanMap, span.SpanID)

				// Remove the childSpanId from its parent span
				filteredChildren := make([]pcommon.SpanID, 0, len(parentSpan.ChildSpanIDs))
				for _, childID := range parentSpan.ChildSpanIDs {
					if childID != span.SpanID {
						filteredChildren = append(filteredChildren, childID)
					}
				}
				parentSpan.ChildSpanIDs = filteredChildren
				spanMap[parentSpan.SpanID] = parentSpan
				continue
			}
			if childEndTime > parentEndTime {
				// child end after parent, truncate is needed
				//      |----parent----|
				//              |----child--|
				span.Duration = parentEndTime - span.StartTime
				spanMap[span.SpanID] = span
				continue
			}
			// everything looks good
			// |----parent----|
			//   |----child--|
			continue
		}

		switch {
		case childEndTime <= parentSpan.StartTime:
			// child outside of parent range => drop the child span
			//                      |----parent----|
			//       |----child--|
			delete(spanMap, span.SpanID)

			// Remove the childSpanId from its parent span
			filteredChildren := make([]pcommon.SpanID, 0, len(parentSpan.ChildSpanIDs))
			for _, childID := range parentSpan.ChildSpanIDs {
				if childID != span.SpanID {
					filteredChildren = append(filteredChildren, childID)
				}
			}
			parentSpan.ChildSpanIDs = filteredChildren
			spanMap[parentSpan.SpanID] = parentSpan
		case childEndTime <= parentEndTime:
			// child start before parent, truncate is needed
			//      |----parent----|
			//   |----child--|
			span.StartTime = parentSpan.StartTime
			span.Duration = childEndTime - parentSpan.StartTime
			spanMap[span.SpanID] = span
		default:
			// child start before parent and end after parent, truncate is needed
			//      |----parent----|
			//  |---------child---------|
			span.StartTime = parentSpan.StartTime
			span.Duration = parentEndTime - parentSpan.StartTime
			spanMap[span.SpanID] = span
		}
	}

	return spanMap
}

// spanIDsInParentFirstOrder returns the span IDs of spanMap ordered so
// that a span follows its parent: a span is sanitized against its
// parent's bounds, so the parent must already have its final bounds
// when the child is processed.
func spanIDsInParentFirstOrder(spanMap map[pcommon.SpanID]CPSpan) []pcommon.SpanID {
	spanIDs := make([]pcommon.SpanID, 0, len(spanMap))
	depth := spanDepths(spanMap)
	for spanID := range spanMap {
		spanIDs = append(spanIDs, spanID)
	}
	slices.SortFunc(spanIDs, func(a, b pcommon.SpanID) int {
		return cmp.Compare(depth[a], depth[b])
	})
	return spanIDs
}

// spanDepths returns the depth of every span of spanMap: a root, a span
// whose parent is missing from spanMap, or a span of a cycle has depth 0.
// The depths are computed breadth-first over the child links, so the cost
// is linear in the number of spans.
func spanDepths(spanMap map[pcommon.SpanID]CPSpan) map[pcommon.SpanID]int {
	depth := make(map[pcommon.SpanID]int, len(spanMap))
	queue := make([]pcommon.SpanID, 0, len(spanMap))
	for spanID, span := range spanMap {
		if span.ParentSpanID.IsEmpty() {
			depth[spanID] = 0
			queue = append(queue, spanID)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		span, ok := spanMap[cur]
		if !ok {
			continue
		}
		for _, childID := range span.ChildSpanIDs {
			if _, ok := spanMap[childID]; !ok {
				continue
			}
			if _, ok := depth[childID]; ok {
				continue
			}
			depth[childID] = depth[cur] + 1
			queue = append(queue, childID)
		}
	}
	// A span whose parent is missing from spanMap is ordered as if it had
	// no parent; the loop above reaches it only if some other span lists
	// it as a child.
	for spanID := range spanMap {
		if _, ok := depth[spanID]; !ok {
			depth[spanID] = 0
		}
	}
	return depth
}
