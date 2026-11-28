// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package adjuster

import (
	"errors"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

var errTooManySpans = errors.New("cannot assign unique span ID, too many spans in the trace")

// DeduplicateClientServerSpanIDs returns an adjuster that changes span ids for server
// spans (i.e. spans with tag: span.kind == server) if there is another
// client span that shares the same span ID. This is needed to deal with
// Zipkin-style clients that reuse the same span ID for both client and server
// side of an RPC call. Jaeger UI expects all spans to have unique IDs.
//
// A child of that shared ID keeps the client span as its parent when its
// service.name is the client's and the client and server are different
// services. Every other child is parented to the new server span. When the
// client and server are in the same service, or neither has a service.name,
// every child follows the server span, because the two sides cannot be told
// apart.
//
// Any issues encountered during adjustment are recorded as warnings in the
// span.
func DeduplicateClientServerSpanIDs() Adjuster {
	return Func(func(traces ptrace.Traces) {
		adjuster := spanIDDeduper{
			hasClientSpanByID: make(map[pcommon.SpanID]bool),
			clientServiceByID: make(map[pcommon.SpanID]string),
			maxUsedID:         pcommon.NewSpanIDEmpty(),
		}
		adjuster.adjust(traces)
	})
}

// sharedSpanRewrite is the new ID assigned to a server span that shared its
// ID with a client span, plus whether children should follow that server span.
type sharedSpanRewrite struct {
	newID         pcommon.SpanID
	clientService string
	// sameService is set when the client and server spans have the same
	// service.name, including when both are missing. Children cannot be
	// assigned by service in that case, so every child follows the server span.
	sameService bool
}

type spanIDDeduper struct {
	// A key's presence means the span ID is in use; its value says whether a client span uses it.
	hasClientSpanByID map[pcommon.SpanID]bool
	// clientServiceByID is the service.name of the client span that uses the span ID.
	// An entry is present only after a client span is seen, so an empty value means
	// the client span has no service.name rather than that no client span was seen.
	clientServiceByID map[pcommon.SpanID]string
	maxUsedID         pcommon.SpanID
}

func (d *spanIDDeduper) adjust(traces ptrace.Traces) {
	if d.clientServiceByID == nil {
		d.clientServiceByID = make(map[pcommon.SpanID]string)
	}
	d.groupSpansByID(traces)
	d.uniquifyServerSpanIDs(traces)
}

// groupSpansByID records every span ID in the trace and whether a client span uses it.
func (d *spanIDDeduper) groupSpansByID(traces ptrace.Traces) {
	resourceSpans := traces.ResourceSpans()
	for i := 0; i < resourceSpans.Len(); i++ {
		rs := resourceSpans.At(i)
		scopeSpans := rs.ScopeSpans()
		for j := 0; j < scopeSpans.Len(); j++ {
			ss := scopeSpans.At(j)
			spans := ss.Spans()
			for k := 0; k < spans.Len(); k++ {
				span := spans.At(k)
				spanID := span.SpanID()
				isClient := span.Kind() == ptrace.SpanKindClient
				if isClient {
					if _, seen := d.clientServiceByID[spanID]; !seen {
						d.clientServiceByID[spanID] = serviceName(rs.Resource())
					}
				}
				d.hasClientSpanByID[spanID] = d.hasClientSpanByID[spanID] || isClient
			}
		}
	}
}

func (d *spanIDDeduper) isSharedWithClientSpan(spanID pcommon.SpanID) bool {
	return d.hasClientSpanByID[spanID]
}

func (d *spanIDDeduper) uniquifyServerSpanIDs(traces ptrace.Traces) {
	oldToNewSpanIDs := make(map[pcommon.SpanID]sharedSpanRewrite)
	resourceSpans := traces.ResourceSpans()
	for i := 0; i < resourceSpans.Len(); i++ {
		rs := resourceSpans.At(i)
		scopeSpans := rs.ScopeSpans()
		for j := 0; j < scopeSpans.Len(); j++ {
			ss := scopeSpans.At(j)
			spans := ss.Spans()
			for k := 0; k < spans.Len(); k++ {
				span := spans.At(k)
				// only replace span IDs for server-side spans that share the ID with something else
				if span.Kind() == ptrace.SpanKindServer && d.isSharedWithClientSpan(span.SpanID()) {
					newID, err := d.makeUniqueSpanID()
					if err != nil {
						jptrace.AddWarnings(span, err.Error())
						continue
					}
					serverService := serviceName(rs.Resource())
					clientService := d.clientServiceByID[span.SpanID()]
					oldToNewSpanIDs[span.SpanID()] = sharedSpanRewrite{
						newID:         newID,
						clientService: clientService,
						sameService:   serverService == clientService,
					}
					span.SetParentSpanID(span.SpanID()) // previously shared ID is the new parent
					span.SetSpanID(newID)
				}
			}
		}
	}
	d.swapParentIDs(traces, oldToNewSpanIDs)
}

// swapParentIDs corrects ParentSpanID of spans that are children of a shared
// client/server span. A child keeps the client span as its parent when its
// service.name is the client's and the two sides are different services.
// Every other child follows the server span's new ID. The server span itself
// is left parented to the original shared ID.
func (*spanIDDeduper) swapParentIDs(
	traces ptrace.Traces,
	oldToNewSpanIDs map[pcommon.SpanID]sharedSpanRewrite,
) {
	resourceSpans := traces.ResourceSpans()
	for i := 0; i < resourceSpans.Len(); i++ {
		rs := resourceSpans.At(i)
		scopeSpans := rs.ScopeSpans()
		for j := 0; j < scopeSpans.Len(); j++ {
			ss := scopeSpans.At(j)
			spans := ss.Spans()
			for k := 0; k < spans.Len(); k++ {
				span := spans.At(k)
				rewrite, ok := oldToNewSpanIDs[span.ParentSpanID()]
				if !ok || span.SpanID() == rewrite.newID {
					continue
				}
				if rewrite.sameService || serviceName(rs.Resource()) != rewrite.clientService {
					span.SetParentSpanID(rewrite.newID)
				}
			}
		}
	}
}

func serviceName(resource pcommon.Resource) string {
	v, ok := resource.Attributes().Get(otelsemconv.ServiceNameKey)
	if !ok {
		return ""
	}
	return v.Str()
}

// makeUniqueSpanID returns a new ID that is not used in the trace,
// or an error if such ID cannot be generated, which is unlikely,
// given that the whole space of span IDs is 2^64.
func (d *spanIDDeduper) makeUniqueSpanID() (pcommon.SpanID, error) {
	id := incrementSpanID(d.maxUsedID)
	for id != pcommon.NewSpanIDEmpty() {
		if _, exists := d.hasClientSpanByID[id]; !exists {
			d.maxUsedID = id
			return id, nil
		}
		id = incrementSpanID(id)
	}
	return pcommon.NewSpanIDEmpty(), errTooManySpans
}

func incrementSpanID(spanID pcommon.SpanID) pcommon.SpanID {
	newID := spanID
	for i := len(newID) - 1; i >= 0; i-- {
		newID[i]++
		if newID[i] != 0 {
			break
		}
	}
	return newID
}
