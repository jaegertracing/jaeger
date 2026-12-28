// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
)

type messageKind uint8

const (
	notMessage messageKind = iota
	messageExportRequest
	messageResourceSpans
	messageResource
	messageScopeSpans
	messageInstrumentationScope
	messageSpan
	messageSpanEvent
	messageSpanLink
	messageStatus
	messageKeyValue
	messageAnyValue
	messageArrayValue
	messageKeyValueList
	messageEntityRef
	messageKinds // the number of values above
)

// otlpField is a field of an OTLP message.
type otlpField struct {
	number protowire.Number
	// names are the JSON name of the field and, when different, its proto name.
	// pdata accepts both.
	names    []string
	repeated bool
	// child is the message that the field holds, or notMessage.
	child messageKind
	// json reads a JSON value of a field that holds no message.
	json jsonScalar
	// bit marks the field in the set of the fields that a message has had.
	bit uint64
}

// otlpFields has the fields of every message in a trace request. Tests compare
// it with the OTLP descriptors and with pdata's types.
var otlpFields = [messageKinds][]otlpField{
	messageExportRequest: {
		repeatedField(1, messageResourceSpans, "resourceSpans", "resource_spans"),
	},
	messageResourceSpans: {
		messageField(1, messageResource, "resource"),
		repeatedField(2, messageScopeSpans, "scopeSpans", "scope_spans"),
		scalarField(3, readJSONString, "schemaUrl", "schema_url"),
		// OTLP does not define this field. pdata accepts it for a migration.
		repeatedField(1000, messageScopeSpans, "deprecatedScopeSpans", "deprecated_scope_spans"),
	},
	messageResource: {
		repeatedField(1, messageKeyValue, "attributes"),
		scalarField(2, readJSONUint32, "droppedAttributesCount", "dropped_attributes_count"),
		repeatedField(3, messageEntityRef, "entityRefs", "entity_refs"),
	},
	messageScopeSpans: {
		messageField(1, messageInstrumentationScope, "scope"),
		repeatedField(2, messageSpan, "spans"),
		scalarField(3, readJSONString, "schemaUrl", "schema_url"),
	},
	messageInstrumentationScope: {
		scalarField(1, readJSONString, "name"),
		scalarField(2, readJSONString, "version"),
		repeatedField(3, messageKeyValue, "attributes"),
		scalarField(4, readJSONUint32, "droppedAttributesCount", "dropped_attributes_count"),
	},
	messageSpan: {
		scalarField(1, readJSONID(16), "traceId", "trace_id"),
		scalarField(2, readJSONID(8), "spanId", "span_id"),
		scalarField(3, readJSONString, "traceState", "trace_state"),
		scalarField(4, readJSONID(8), "parentSpanId", "parent_span_id"),
		scalarField(5, readJSONString, "name"),
		scalarField(6, readJSONEnum(tracev1.Span_SpanKind_value), "kind"),
		scalarField(7, readJSONUint64, "startTimeUnixNano", "start_time_unix_nano"),
		scalarField(8, readJSONUint64, "endTimeUnixNano", "end_time_unix_nano"),
		repeatedField(9, messageKeyValue, "attributes"),
		scalarField(10, readJSONUint32, "droppedAttributesCount", "dropped_attributes_count"),
		repeatedField(11, messageSpanEvent, "events"),
		scalarField(12, readJSONUint32, "droppedEventsCount", "dropped_events_count"),
		repeatedField(13, messageSpanLink, "links"),
		scalarField(14, readJSONUint32, "droppedLinksCount", "dropped_links_count"),
		messageField(15, messageStatus, "status"),
		scalarField(16, readJSONUint32, "flags"),
	},
	messageSpanEvent: {
		scalarField(1, readJSONUint64, "timeUnixNano", "time_unix_nano"),
		scalarField(2, readJSONString, "name"),
		repeatedField(3, messageKeyValue, "attributes"),
		scalarField(4, readJSONUint32, "droppedAttributesCount", "dropped_attributes_count"),
	},
	messageSpanLink: {
		scalarField(1, readJSONID(16), "traceId", "trace_id"),
		scalarField(2, readJSONID(8), "spanId", "span_id"),
		scalarField(3, readJSONString, "traceState", "trace_state"),
		repeatedField(4, messageKeyValue, "attributes"),
		scalarField(5, readJSONUint32, "droppedAttributesCount", "dropped_attributes_count"),
		scalarField(6, readJSONUint32, "flags"),
	},
	messageStatus: {
		scalarField(2, readJSONString, "message"),
		scalarField(3, readJSONEnum(tracev1.Status_StatusCode_value), "code"),
	},
	messageKeyValue: {
		scalarField(1, readJSONString, "key"),
		messageField(2, messageAnyValue, "value"),
		scalarField(3, readJSONInt32, "keyStrindex", "key_strindex"),
	},
	messageAnyValue: {
		scalarField(1, readJSONString, "stringValue", "string_value"),
		scalarField(2, readJSONBool, "boolValue", "bool_value"),
		scalarField(3, readJSONInt64, "intValue", "int_value"),
		scalarField(4, readJSONDouble, "doubleValue", "double_value"),
		messageField(5, messageArrayValue, "arrayValue", "array_value"),
		messageField(6, messageKeyValueList, "kvlistValue", "kvlist_value"),
		scalarField(7, readJSONBytes, "bytesValue", "bytes_value"),
		scalarField(8, readJSONInt32, "stringValueStrindex", "string_value_strindex"),
	},
	messageArrayValue: {
		repeatedField(1, messageAnyValue, "values"),
	},
	messageKeyValueList: {
		repeatedField(1, messageKeyValue, "values"),
	},
	messageEntityRef: {
		scalarField(1, readJSONString, "schemaUrl", "schema_url"),
		scalarField(2, readJSONString, "type"),
		repeatedStringField(3, "idKeys", "id_keys"),
		repeatedStringField(4, "descriptionKeys", "description_keys"),
	},
}

func scalarField(number protowire.Number, json jsonScalar, names ...string) otlpField {
	return otlpField{number: number, names: names, json: json}
}

func messageField(number protowire.Number, child messageKind, names ...string) otlpField {
	return otlpField{number: number, names: names, child: child}
}

func repeatedField(number protowire.Number, child messageKind, names ...string) otlpField {
	return otlpField{number: number, names: names, repeated: true, child: child}
}

func repeatedStringField(number protowire.Number, names ...string) otlpField {
	return otlpField{number: number, names: names, repeated: true, json: readJSONString}
}

var (
	fieldsByNumber [messageKinds]map[protowire.Number]*otlpField
	fieldsByName   [messageKinds]map[string]*otlpField
)

func init() {
	for kind, fields := range otlpFields {
		fieldsByNumber[kind] = map[protowire.Number]*otlpField{}
		fieldsByName[kind] = map[string]*otlpField{}
		for index := range fields {
			field := &fields[index]
			field.bit = 1 << index
			if messageKind(kind) == messageAnyValue {
				field.bit = 1 // The fields are one oneof, so any two of them are a repetition.
			}
			fieldsByNumber[kind][field.number] = field
			for _, name := range field.names {
				fieldsByName[kind][name] = field
			}
		}
	}
}
