// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jptrace

import (
	"iter"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// AggregateTraces aggregates a sequence of trace batches into individual traces.
//
// The `tracesSeq` input must adhere to the chunking requirements of tracestore.Reader.GetTraces.
func AggregateTraces(tracesSeq iter.Seq2[[]ptrace.Traces, error]) iter.Seq2[ptrace.Traces, error] {
	return func(yield func(trace ptrace.Traces, err error) bool) {
		currentTrace := ptrace.NewTraces()
		currentTraceID := pcommon.NewTraceIDEmpty()
		canYield := true

		tracesSeq(func(traces []ptrace.Traces, err error) bool {
			if err != nil {
				canYield = yield(ptrace.NewTraces(), err)
				return false
			}
			for _, trace := range traces {
				if trace.SpanCount() == 0 {
					continue
				}
				traceID := GetTraceID(trace)
				if currentTraceID == traceID {
					// same trace as current, merge it into the current trace
					MergeTraces(currentTrace, trace)
				} else {
					if currentTrace.SpanCount() > 0 {
						if !yield(currentTrace, nil) {
							canYield = false
							return false
						}
					}
					currentTraceID = traceID
					currentTrace = trace
				}
			}
			return true
		})
		// Emit the last accumulated trace if non-empty.
		// `canYield` guards against calling yield after consumer already returned false.
		if canYield && currentTrace.SpanCount() > 0 {
			yield(currentTrace, nil)
		}
	}
}

// CopySpansUpToLimit appends the first limit spans of src to dest, with their resources and scopes.
func CopySpansUpToLimit(dest, src ptrace.Traces, limit int) {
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
