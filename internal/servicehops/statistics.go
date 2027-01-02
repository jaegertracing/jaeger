// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package servicehops

import (
	"cmp"
	"slices"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// interval is the time between the start and the end of a span.
type interval struct {
	start pcommon.Timestamp
	end   pcommon.Timestamp
}

// setStatistics sets the Duration, SelfTime and HasError of every service node
// by RFC 0023, section 4.2. forest holds the spans of the trace, and
// timingSpanOf[n] is the index of the span whose interval is the interval of
// serviceNodes[n]: the entry span, or the caller span of a synthetic service
// node.
func setStatistics(serviceNodes []ServiceNode, forest spanForest, timingSpanOf []int) {
	spans := forest.spans
	intervalOf := make([]interval, len(serviceNodes))
	for i := range serviceNodes {
		timingSpan := spans[timingSpanOf[i]]
		intervalOf[i] = interval{
			start: timingSpan.start,
			// A span that ends before it starts has no duration.
			end: max(timingSpan.start, timingSpan.end),
		}
	}

	// Pass 1: set Duration and HasError, and count valid waiting intervals per parent
	// so we can allocate a single backing slice instead of len(serviceNodes) slices.
	waitCounts := make([]int, len(serviceNodes))
	totalWaits := 0
	for i := range serviceNodes {
		serviceNode := &serviceNodes[i]
		timingSpan := spans[timingSpanOf[i]]
		serviceNode.Duration = intervalOf[i].duration()
		serviceNode.HasError = timingSpan.hasError
		if serviceNode.ParentIndex == NoParent {
			continue
		}
		if !serviceNode.IsSynthetic {
			// The caller span of a service node with an entry span is the
			// parent of the entry span.
			callerSpan := spans[forest.parentOf[timingSpanOf[i]]]
			if callerSpan.makesCall() && callerSpan.hasError {
				serviceNode.HasError = true
			}
		}
		// The caller does not wait for a service node that a message started.
		if timingSpan.kind == ptrace.SpanKindConsumer {
			continue
		}
		if _, ok := clipInterval(intervalOf[i], intervalOf[serviceNode.ParentIndex]); ok {
			waitCounts[serviceNode.ParentIndex]++
			totalWaits++
		}
	}

	offsets := make([]int, len(serviceNodes)+1)
	for i, c := range waitCounts {
		offsets[i+1] = offsets[i] + c
	}
	flatIntervals := make([]interval, totalWaits)
	cursor := make([]int, len(serviceNodes))
	copy(cursor, offsets[:len(serviceNodes)])

	// Pass 2: populate flatIntervals in a single contiguous backing array.
	for i := range serviceNodes {
		serviceNode := &serviceNodes[i]
		if serviceNode.ParentIndex == NoParent || spans[timingSpanOf[i]].kind == ptrace.SpanKindConsumer {
			continue
		}
		if waitingInterval, ok := clipInterval(intervalOf[i], intervalOf[serviceNode.ParentIndex]); ok {
			flatIntervals[cursor[serviceNode.ParentIndex]] = waitingInterval
			cursor[serviceNode.ParentIndex]++
		}
	}

	for i := range serviceNodes {
		serviceNodes[i].SelfTime = serviceNodes[i].Duration - unionDuration(flatIntervals[offsets[i]:offsets[i+1]])
	}
}

func clipInterval(child, parent interval) (interval, bool) {
	clipped := interval{
		start: max(child.start, parent.start),
		end:   min(child.end, parent.end),
	}
	return clipped, clipped.start < clipped.end
}

func (i interval) duration() time.Duration {
	return i.end.AsTime().Sub(i.start.AsTime())
}

// unionDuration returns the total time that the intervals cover, counting the
// time that several of them cover once. It sorts the intervals.
func unionDuration(intervals []interval) time.Duration {
	slices.SortFunc(intervals, func(a, b interval) int {
		return cmp.Compare(a.start, b.start)
	})
	var coveredDuration time.Duration
	var coveredUntil pcommon.Timestamp
	for _, currentInterval := range intervals {
		if currentInterval.end <= coveredUntil {
			continue
		}
		uncoveredInterval := interval{
			start: max(currentInterval.start, coveredUntil),
			end:   currentInterval.end,
		}
		coveredDuration += uncoveredInterval.duration()
		coveredUntil = currentInterval.end
	}
	return coveredDuration
}
