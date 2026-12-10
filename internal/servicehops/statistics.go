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

// setStatistics sets the Duration, SelfTime and HasError of every node by RFC
// 0023, section 4.2. forest holds the spans of the trace, and timingSpanOf[n]
// is the index of the span whose interval is the interval of nodes[n]: the
// entry span, or the caller span of a synthetic node.
func setStatistics(nodes []Node, forest spanForest, timingSpanOf []int) {
	spans := forest.spans
	intervalOf := make([]interval, len(nodes))
	for i := range nodes {
		timingSpan := spans[timingSpanOf[i]]
		intervalOf[i] = interval{
			start: timingSpan.start,
			// A span that ends before it starts has no duration.
			end: max(timingSpan.start, timingSpan.end),
		}
	}

	// waitingIntervalsOf[n] holds the intervals during which nodes[n] waits
	// for a child node, each clipped to the interval of nodes[n].
	waitingIntervalsOf := make([][]interval, len(nodes))
	for i := range nodes {
		node := &nodes[i]
		timingSpan := spans[timingSpanOf[i]]
		node.Duration = intervalOf[i].duration()
		node.HasError = timingSpan.hasError
		if node.Parent == NoParent {
			continue
		}
		if !node.Synthetic {
			// The caller span of a node with an entry span is the parent of
			// the entry span.
			callerSpan := spans[forest.parentOf[timingSpanOf[i]]]
			if callerSpan.makesCall() && callerSpan.hasError {
				node.HasError = true
			}
		}
		// The caller does not wait for a node that a message started.
		if timingSpan.kind == ptrace.SpanKindConsumer {
			continue
		}
		parentInterval := intervalOf[node.Parent]
		waitingInterval := interval{
			start: max(intervalOf[i].start, parentInterval.start),
			end:   min(intervalOf[i].end, parentInterval.end),
		}
		if waitingInterval.start < waitingInterval.end {
			waitingIntervalsOf[node.Parent] = append(waitingIntervalsOf[node.Parent], waitingInterval)
		}
	}
	for i := range nodes {
		nodes[i].SelfTime = nodes[i].Duration - unionDuration(waitingIntervalsOf[i])
	}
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
