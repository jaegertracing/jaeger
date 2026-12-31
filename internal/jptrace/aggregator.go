// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jptrace

import (
	"fmt"
	"iter"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// AggregateTraces aggregates a sequence of trace batches into individual traces.
//
// The `tracesSeq` input must adhere to the chunking requirements of tracestore.Reader.GetTraces.
func AggregateTraces(tracesSeq iter.Seq2[[]ptrace.Traces, error]) iter.Seq2[ptrace.Traces, error] {
	return AggregateTracesWithLimit(tracesSeq, 0)
}

// AggregateTracesWithLimit aggregates a sequence of trace batches into individual traces
// but limits each trace size to maxSize spans. If maxSize is 0 or negative, there is no
// limit and all spans will be included in the aggregated trace.
//
// The `tracesSeq` input must adhere to the chunking requirements of tracestore.Reader.GetTraces.
func AggregateTracesWithLimit(tracesSeq iter.Seq2[[]ptrace.Traces, error], maxSize int) iter.Seq2[ptrace.Traces, error] {
	return aggregateWithLimit(tracesSeq, maxSize, false)
}

// AggregateSingleTraceWithLimit is AggregateTracesWithLimit for a sequence that holds one
// trace. It stops consuming tracesSeq as soon as the trace exceeds maxSize, which
// AggregateTracesWithLimit cannot do, because the sequence gives it no way to skip to
// the next trace.
func AggregateSingleTraceWithLimit(tracesSeq iter.Seq2[[]ptrace.Traces, error], maxSize int) iter.Seq2[ptrace.Traces, error] {
	return aggregateWithLimit(tracesSeq, maxSize, true)
}

func aggregateWithLimit(
	tracesSeq iter.Seq2[[]ptrace.Traces, error],
	maxSize int,
	stopWhenTruncated bool,
) iter.Seq2[ptrace.Traces, error] {
	return func(yield func(trace ptrace.Traces, err error) bool) {
		agg := &traceAggregator{
			maxSize:           maxSize,
			stopWhenTruncated: stopWhenTruncated,
			yield:             yield,
			currentTrace:      ptrace.NewTraces(),
			currentTraceID:    pcommon.NewTraceIDEmpty(),
			canYield:          true,
		}
		tracesSeq(agg.processBatch)
		// Emit the last accumulated trace if non-empty.
		// `canYield` guards against calling yield after consumer already returned false.
		if agg.canYield && agg.currentSpanCount > 0 {
			yield(agg.currentTrace, nil)
		}
	}
}

type traceAggregator struct {
	maxSize           int
	stopWhenTruncated bool
	yield             func(trace ptrace.Traces, err error) bool

	currentTrace     ptrace.Traces
	currentTraceID   pcommon.TraceID
	currentSpanCount int
	currentTruncated bool
	canYield         bool
}

func (a *traceAggregator) processBatch(traces []ptrace.Traces, err error) bool {
	if err != nil {
		a.canYield = a.yield(ptrace.NewTraces(), err)
		return false
	}
	for _, trace := range traces {
		if !a.processTrace(trace) {
			return false
		}
	}
	return true
}

func (a *traceAggregator) processTrace(trace ptrace.Traces) bool {
	incomingSpanCount := trace.SpanCount()
	if incomingSpanCount == 0 {
		return true
	}
	traceID := GetTraceID(trace)
	if a.currentTraceID == traceID {
		// same trace as current, merge it into the current trace, respecting the maxSize limit
		var truncated bool
		a.currentSpanCount, truncated = mergeTracesWithLimit(a.currentTrace, a.currentSpanCount, trace, incomingSpanCount, a.maxSize)
		if truncated && !a.currentTruncated {
			markTraceTruncated(a.currentTrace, a.maxSize)
			a.currentTruncated = true
		}
	} else if !a.startNextTrace(trace, traceID, incomingSpanCount) {
		return false
	}
	// canYield stays true, so the truncated trace is still emitted after the loop.
	return !a.stopWhenTruncated || !a.currentTruncated
}

func (a *traceAggregator) startNextTrace(trace ptrace.Traces, traceID pcommon.TraceID, incomingSpanCount int) bool {
	if a.currentSpanCount > 0 && !a.yield(a.currentTrace, nil) {
		a.canYield = false
		return false
	}
	a.currentTraceID = traceID
	a.currentTruncated = false
	if a.maxSize > 0 && incomingSpanCount > a.maxSize {
		a.currentTrace = ptrace.NewTraces()
		copySpansUpToLimit(a.currentTrace, trace, a.maxSize)
		a.currentSpanCount = a.maxSize
		markTraceTruncated(a.currentTrace, a.maxSize)
		a.currentTruncated = true
		return true
	}
	// Optimization: when incoming trace fits within the limit (or there is no limit),
	// we can skip the copy and use it directly as the current trace.
	a.currentTrace = trace
	a.currentSpanCount = incomingSpanCount
	return true
}

// mergeTracesWithLimit merges src into dest, respecting the maxSize span limit.
// destCount and srcCount are the pre-computed span counts for dest and src respectively.
// Returns the updated span count of dest and whether the trace was truncated (true if
// src spans were dropped due to the limit). If maxSize <= 0, all spans are merged without limit.
func mergeTracesWithLimit(dest ptrace.Traces, destCount int, src ptrace.Traces, srcCount int, maxSize int) (int, bool) {
	// early exit if already at max
	if maxSize > 0 && destCount >= maxSize {
		return destCount, true
	}

	// check if we can merge all spans without exceeding limit
	if maxSize <= 0 || destCount+srcCount <= maxSize {
		MergeTraces(dest, src)
		return destCount + srcCount, false
	}

	// partial copy: only copy the spans that fit
	copySpansUpToLimit(dest, src, maxSize-destCount)
	return maxSize, true
}

func copySpansUpToLimit(dest, src ptrace.Traces, limit int) {
	copied := 0

	for _, srcResource := range src.ResourceSpans().All() {
		if copied >= limit {
			return
		}
		var destResource ptrace.ResourceSpans
		resourceAdded := false

		for _, srcScope := range srcResource.ScopeSpans().All() {
			if copied >= limit {
				return
			}
			var destScope ptrace.ScopeSpans
			scopeAdded := false

			for _, span := range srcScope.Spans().All() {
				if copied >= limit {
					return
				}
				// Lazily create resource and scope containers only when a span is actually copied,
				// to avoid leaving empty container artifacts in dest.
				if !resourceAdded {
					destResource = dest.ResourceSpans().AppendEmpty()
					srcResource.Resource().CopyTo(destResource.Resource())
					destResource.SetSchemaUrl(srcResource.SchemaUrl())
					resourceAdded = true
				}
				if !scopeAdded {
					destScope = destResource.ScopeSpans().AppendEmpty()
					srcScope.Scope().CopyTo(destScope.Scope())
					destScope.SetSchemaUrl(srcScope.SchemaUrl())
					scopeAdded = true
				}
				span.CopyTo(destScope.Spans().AppendEmpty())
				copied++
			}
		}
	}
}

// MergeTraces merges src trace into dest trace.
// This is useful when multiple iterations return parts of the same trace.
func MergeTraces(dest, src ptrace.Traces) {
	resources := src.ResourceSpans()
	for i := 0; i < resources.Len(); i++ {
		resource := resources.At(i)
		resource.CopyTo(dest.ResourceSpans().AppendEmpty())
	}
}

func markTraceTruncated(trace ptrace.Traces, maxSize int) {
	for _, span := range SpanIter(trace) {
		AddWarnings(
			span,
			fmt.Sprintf("trace has more than %d spans, showing first %d spans only", maxSize, maxSize),
		)
		return // stop after first span
	}
}
