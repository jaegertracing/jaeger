// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"testing"

	"github.com/stretchr/testify/require"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestScannerMatchesOTLPTraceDescriptors(t *testing.T) {
	kinds := map[protoreflect.MessageDescriptor]messageKind{
		(&collectortracev1.ExportTraceServiceRequest{}).ProtoReflect().Descriptor(): messageExportRequest,
		(&tracev1.ResourceSpans{}).ProtoReflect().Descriptor():                      messageResourceSpans,
		(&resourcev1.Resource{}).ProtoReflect().Descriptor():                        messageResource,
		(&tracev1.ScopeSpans{}).ProtoReflect().Descriptor():                         messageScopeSpans,
		(&commonv1.InstrumentationScope{}).ProtoReflect().Descriptor():              messageInstrumentationScope,
		(&tracev1.Span{}).ProtoReflect().Descriptor():                               messageSpan,
		(&tracev1.Span_Event{}).ProtoReflect().Descriptor():                         messageSpanEvent,
		(&tracev1.Span_Link{}).ProtoReflect().Descriptor():                          messageSpanLink,
		(&tracev1.Status{}).ProtoReflect().Descriptor():                             messageStatus,
		(&commonv1.KeyValue{}).ProtoReflect().Descriptor():                          messageKeyValue,
		(&commonv1.AnyValue{}).ProtoReflect().Descriptor():                          messageAnyValue,
		(&commonv1.ArrayValue{}).ProtoReflect().Descriptor():                        messageArrayValue,
		(&commonv1.KeyValueList{}).ProtoReflect().Descriptor():                      messageKeyValueList,
		(&commonv1.EntityRef{}).ProtoReflect().Descriptor():                         messageEntityRef,
	}

	visited := make(map[protoreflect.FullName]bool)
	singularNames := 0
	var walk func(protoreflect.MessageDescriptor)
	walk = func(message protoreflect.MessageDescriptor) {
		if visited[message.FullName()] {
			return
		}
		visited[message.FullName()] = true
		parentKind, ok := kinds[message]
		require.Truef(t, ok, "missing scanner kind for %s", message.FullName())

		fields := message.Fields()
		for index := 0; index < fields.Len(); index++ {
			field := fields.Get(index)
			number := protowire.Number(field.Number())
			singular := field.Cardinality() != protoreflect.Repeated && field.ContainingOneof() == nil
			require.Equalf(t, singular, protobufSingular[parentKind]&(fieldSet(1)<<number) != 0,
				"singular tracking of %s", field.FullName())
			for _, name := range []string{field.JSONName(), field.TextName()} {
				jsonNumber, tracked := jsonSingular[parentKind][name]
				require.Equalf(t, singular, tracked, "JSON singular tracking of %s as %q", field.FullName(), name)
				if tracked {
					require.Equal(t, number, jsonNumber, field.FullName())
					singularNames++
				}
			}
			_, repeatedName := jsonRepeated[parentKind][field.JSONName()]
			require.Equalf(t, field.Cardinality() == protoreflect.Repeated, repeatedName,
				"JSON repeated-field tracking of %s", field.FullName())
			if field.TextName() != field.JSONName() {
				_, aliasRepeatedName := jsonRepeated[parentKind][field.TextName()]
				require.Equalf(t, repeatedName, aliasRepeatedName, "JSON repeated-field tracking of alias %s", field.FullName())
			}

			childKind, recognized := protobufChild(parentKind, protowire.Number(field.Number()))
			if field.Message() == nil {
				require.Falsef(t, recognized, "scalar field %s is incorrectly mapped as a message", field.FullName())
				if field.Cardinality() == protoreflect.Repeated {
					require.Truef(
						t,
						protobufAllocation(parentKind, protowire.Number(field.Number()), protowire.BytesType),
						"repeated scalar field %s is not guarded",
						field.FullName(),
					)
					require.Truef(
						t,
						jsonAllocationArray(parentKind, field.JSONName()),
						"JSON repeated scalar field %s is not guarded",
						field.FullName(),
					)
				}
				continue
			}

			expectedKind, exists := kinds[field.Message()]
			require.Truef(t, exists, "missing scanner kind for child %s", field.Message().FullName())
			require.Truef(t, recognized, "message field %s is not guarded", field.FullName())
			require.Equal(t, expectedKind, childKind, field.FullName())

			jsonKind, repeated, jsonRecognized := jsonChild(parentKind, field.JSONName())
			require.Truef(t, jsonRecognized, "JSON message field %s is not guarded", field.FullName())
			require.Equal(t, expectedKind, jsonKind, field.FullName())
			require.Equal(t, field.Cardinality() == protoreflect.Repeated, repeated, field.FullName())
			if field.TextName() != field.JSONName() {
				aliasKind, aliasRepeated, aliasRecognized := jsonChild(parentKind, field.TextName())
				require.Truef(t, aliasRecognized, "JSON alias %s is not guarded", field.TextName())
				require.Equal(t, expectedKind, aliasKind, field.FullName())
				require.Equal(t, repeated, aliasRepeated, field.FullName())
			}
			walk(field.Message())
		}
	}

	walk((&collectortracev1.ExportTraceServiceRequest{}).ProtoReflect().Descriptor())
	require.Len(t, visited, len(kinds))
	// Every tracked singular field and JSON alias exists in the descriptors.
	// A field whose JSON and proto names match is counted twice above.
	tableNames := 0
	for _, field := range singularFields {
		tableNames += len(field.names)
		if len(field.names) == 1 {
			tableNames++
		}
	}
	require.Equal(t, tableNames, singularNames)

	// Every JSON name tracked as a repeated field belongs to a repeated field
	// of that message, and repeated ids are distinct bits within a message.
	ids := map[messageKind]map[uint8]bool{}
	for _, field := range repeatedJSONFields {
		require.Less(t, field.id, uint8(64))
		if ids[field.kind] == nil {
			ids[field.kind] = map[uint8]bool{}
		}
		require.Falsef(t, ids[field.kind][field.id], "duplicate repeated id %d", field.id)
		ids[field.kind][field.id] = true
		for _, name := range field.names {
			if field.kind == messageResourceSpans && (name == "deprecatedScopeSpans" || name == "deprecated_scope_spans") {
				continue
			}
			_, singularName := jsonSingular[field.kind][name]
			require.Falsef(t, singularName, "%q is tracked as both singular and repeated", name)
			_, _, known := jsonChild(field.kind, name)
			require.Truef(t, known || jsonAllocationArray(field.kind, name), "%q is not a known repeated field", name)
		}
	}
	require.Contains(t, jsonRepeated[messageResourceSpans], "deprecated_scope_spans")

	// pdata temporarily accepts this migration-only field even though it is not
	// present in the canonical OTLP descriptor.
	kind, ok := protobufChild(messageResourceSpans, 1000)
	require.True(t, ok)
	require.Equal(t, messageScopeSpans, kind)
	jsonKind, repeated, ok := jsonChild(messageResourceSpans, "deprecated_scope_spans")
	require.True(t, ok)
	require.True(t, repeated)
	require.Equal(t, messageScopeSpans, jsonKind)
}
