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

// repeatedJSONField is a repeated field. pdata appends the elements of every
// occurrence of a repeated field's JSON name, so an empty array adds no
// elements, but pdata's iterator still allocates the field name each time it
// reads it. Each occurrence after the first in one message therefore counts
// against the node budget. Protobuf has no such gap: every occurrence of a
// repeated field there is one element, and each element is already counted.
//
// id is a bit index within the message, not the protobuf field number, because
// the migration-only deprecated_scope_spans field is numbered 1000.
type repeatedJSONField struct {
	kind  messageKind
	id    uint8
	names []string
}

var repeatedJSONFields = []repeatedJSONField{
	{messageExportRequest, 0, []string{"resourceSpans", "resource_spans"}},
	{messageResourceSpans, 0, []string{"scopeSpans", "scope_spans"}},
	{messageResourceSpans, 1, []string{"deprecatedScopeSpans", "deprecated_scope_spans"}},
	{messageResource, 0, []string{"attributes"}},
	{messageResource, 1, []string{"entityRefs", "entity_refs"}},
	{messageScopeSpans, 0, []string{"spans"}},
	{messageInstrumentationScope, 0, []string{"attributes"}},
	{messageSpan, 0, []string{"attributes"}},
	{messageSpan, 1, []string{"events"}},
	{messageSpan, 2, []string{"links"}},
	{messageSpanEvent, 0, []string{"attributes"}},
	{messageSpanLink, 0, []string{"attributes"}},
	{messageArrayValue, 0, []string{"values"}},
	{messageKeyValueList, 0, []string{"values"}},
	{messageEntityRef, 0, []string{"idKeys", "id_keys"}},
	{messageEntityRef, 1, []string{"descriptionKeys", "description_keys"}},
}

// maxSingularFieldNumber bounds the field numbers tracked in a fieldSet.
const maxSingularFieldNumber = 63

var (
	protobufSingular = map[messageKind]fieldSet{}
	jsonSingular     = map[messageKind]map[string]protowire.Number{}
	jsonRepeated     = map[messageKind]map[string]uint8{}
)

func init() {
	for _, field := range repeatedJSONFields {
		if jsonRepeated[field.kind] == nil {
			jsonRepeated[field.kind] = map[string]uint8{}
		}
		for _, name := range field.names {
			jsonRepeated[field.kind][name] = field.id
		}
	}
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

// fieldSet records which singular fields, or which repeated JSON fields, one
// message instance has seen.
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

// observeRepeatedJSON records an occurrence of a JSON field name in a message
// of the given kind and reports whether it repeats a repeated field already
// seen. A field's JSON name and its proto-name alias share one bit.
func (s *fieldSet) observeRepeatedJSON(kind messageKind, name string) bool {
	id, ok := jsonRepeated[kind][name]
	if !ok {
		return false
	}
	bit := fieldSet(1) << id
	repeated := *s&bit != 0
	*s |= bit
	return repeated
}
