// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"google.golang.org/protobuf/encoding/protowire"
)

// singularField is a non-repeated field outside a oneof. pdata decodes every
// occurrence of such a field (the last one wins), so each occurrence after the
// first in one message counts against the node budget. AnyValue has no entry
// because each of its oneof fields is already counted on every occurrence.
type singularField struct {
	kind   messageKind
	number protowire.Number
	// names are the field's JSON name and, when different, its proto name;
	// pdata accepts both.
	names []string
}

var singularFields = []singularField{
	{messageResourceSpans, 1, []string{"resource"}},
	{messageResourceSpans, 3, []string{"schemaUrl", "schema_url"}},
	{messageResource, 2, []string{"droppedAttributesCount", "dropped_attributes_count"}},
	{messageScopeSpans, 1, []string{"scope"}},
	{messageScopeSpans, 3, []string{"schemaUrl", "schema_url"}},
	{messageInstrumentationScope, 1, []string{"name"}},
	{messageInstrumentationScope, 2, []string{"version"}},
	{messageInstrumentationScope, 4, []string{"droppedAttributesCount", "dropped_attributes_count"}},
	{messageSpan, 1, []string{"traceId", "trace_id"}},
	{messageSpan, 2, []string{"spanId", "span_id"}},
	{messageSpan, 3, []string{"traceState", "trace_state"}},
	{messageSpan, 4, []string{"parentSpanId", "parent_span_id"}},
	{messageSpan, 5, []string{"name"}},
	{messageSpan, 6, []string{"kind"}},
	{messageSpan, 7, []string{"startTimeUnixNano", "start_time_unix_nano"}},
	{messageSpan, 8, []string{"endTimeUnixNano", "end_time_unix_nano"}},
	{messageSpan, 10, []string{"droppedAttributesCount", "dropped_attributes_count"}},
	{messageSpan, 12, []string{"droppedEventsCount", "dropped_events_count"}},
	{messageSpan, 14, []string{"droppedLinksCount", "dropped_links_count"}},
	{messageSpan, 15, []string{"status"}},
	{messageSpan, 16, []string{"flags"}},
	{messageSpanEvent, 1, []string{"timeUnixNano", "time_unix_nano"}},
	{messageSpanEvent, 2, []string{"name"}},
	{messageSpanEvent, 4, []string{"droppedAttributesCount", "dropped_attributes_count"}},
	{messageSpanLink, 1, []string{"traceId", "trace_id"}},
	{messageSpanLink, 2, []string{"spanId", "span_id"}},
	{messageSpanLink, 3, []string{"traceState", "trace_state"}},
	{messageSpanLink, 5, []string{"droppedAttributesCount", "dropped_attributes_count"}},
	{messageSpanLink, 6, []string{"flags"}},
	{messageStatus, 2, []string{"message"}},
	{messageStatus, 3, []string{"code"}},
	{messageKeyValue, 1, []string{"key"}},
	{messageKeyValue, 2, []string{"value"}},
	{messageKeyValue, 3, []string{"keyStrindex", "key_strindex"}},
	{messageEntityRef, 1, []string{"schemaUrl", "schema_url"}},
	{messageEntityRef, 2, []string{"type"}},
}

// maxSingularFieldNumber bounds the field numbers tracked in a fieldSet.
const maxSingularFieldNumber = 63

var (
	protobufSingular = map[messageKind]fieldSet{}
	jsonSingular     = map[messageKind]map[string]protowire.Number{}
)

func init() {
	for _, field := range singularFields {
		protobufSingular[field.kind] |= fieldSet(1) << field.number
		if jsonSingular[field.kind] == nil {
			jsonSingular[field.kind] = map[string]protowire.Number{}
		}
		for _, name := range field.names {
			jsonSingular[field.kind][name] = field.number
		}
	}
}

// fieldSet records which singular fields one message instance has seen.
type fieldSet uint64

// observe records an occurrence of field number in a message of the given kind
// and reports whether it repeats a singular field already seen.
func (s *fieldSet) observe(kind messageKind, number protowire.Number) bool {
	if number > maxSingularFieldNumber || protobufSingular[kind]&(fieldSet(1)<<number) == 0 {
		return false
	}
	bit := fieldSet(1) << number
	repeated := *s&bit != 0
	*s |= bit
	return repeated
}

// observeJSON is observe for a JSON field name. known reports whether name is
// one of the message's singular fields.
func (s *fieldSet) observeJSON(kind messageKind, name string) (known, repeated bool) {
	number, ok := jsonSingular[kind][name]
	if !ok {
		return false, false
	}
	return true, s.observe(kind, number)
}
