// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package criticalpath

import (
	"cmp"
	"slices"

	"go.opentelemetry.io/collector/pdata/pcommon"
)

type orderedChild struct {
	span     CPSpan
	position int
}

// childrenByFinishTime keeps the children of a span sorted so the one that finished last
// comes first. Children that finish at the same time stay in their ChildSpanIDs order.
type childrenByFinishTime struct {
	children []orderedChild
	index    int
}

func newChildrenByFinishTime(spanMap map[pcommon.SpanID]CPSpan, parent CPSpan) childrenByFinishTime {
	children := make([]orderedChild, 0, len(parent.ChildSpanIDs))
	for position, id := range parent.ChildSpanIDs {
		if child, ok := spanMap[id]; ok {
			children = append(children, orderedChild{span: child, position: position})
		}
	}
	slices.SortFunc(children, func(a, b orderedChild) int {
		if order := cmp.Compare(b.span.StartTime+b.span.Duration, a.span.StartTime+a.span.Duration); order != 0 {
			return order
		}
		// The original scan chooses the first child when finish times are equal.
		return cmp.Compare(a.position, b.position)
	})
	return childrenByFinishTime{children: children}
}

// lastFinishingBefore gives back the child that finished last before
// returningChildStartTime. If the time is nil, it gives back the child that
// finished last overall. It returns nil when there is nothing left to pick.
//
// Once a call returns a child, the next call has to pass a time no later than that
// child's start time, and only the first call can pass nil. Children that get
// returned or skipped are dropped and never looked at again, so a later time would
// give the wrong answer. computeCriticalPath already works this way: when it comes
// back to the parent, the time it passes is the start time of the child it just left.
func (c *childrenByFinishTime) lastFinishingBefore(returningChildStartTime *uint64) *CPSpan {
	for c.index < len(c.children) {
		child := &c.children[c.index].span
		c.index++
		if childFinishesBefore(*child, returningChildStartTime) {
			return child
		}
	}
	return nil
}

func childFinishesBefore(child CPSpan, boundary *uint64) bool {
	endTime := child.StartTime + child.Duration
	return endTime > 0 && (boundary == nil || (child.StartTime < *boundary && endTime <= *boundary))
}
