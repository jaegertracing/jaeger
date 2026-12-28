// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestFieldsMatchOTLPDescriptors(t *testing.T) {
	kinds := map[protoreflect.Name]messageKind{
		"ExportTraceServiceRequest": messageExportRequest,
		"ResourceSpans":             messageResourceSpans,
		"Resource":                  messageResource,
		"ScopeSpans":                messageScopeSpans,
		"InstrumentationScope":      messageInstrumentationScope,
		"Span":                      messageSpan,
		"Event":                     messageSpanEvent,
		"Link":                      messageSpanLink,
		"Status":                    messageStatus,
		"KeyValue":                  messageKeyValue,
		"AnyValue":                  messageAnyValue,
		"ArrayValue":                messageArrayValue,
		"KeyValueList":              messageKeyValueList,
		"EntityRef":                 messageEntityRef,
	}
	visited := map[messageKind]bool{}
	var walk func(protoreflect.MessageDescriptor)
	walk = func(message protoreflect.MessageDescriptor) {
		kind, ok := kinds[message.Name()]
		require.Truef(t, ok, "no message kind for %s", message.FullName())
		if visited[kind] {
			return
		}
		visited[kind] = true
		described := message.Fields()
		expected := described.Len()
		if kind == messageResourceSpans {
			expected++ // deprecated_scope_spans, which only pdata has
		}
		require.Len(t, otlpFields[kind], expected, message.FullName())
		for index := range described.Len() {
			descriptor := described.Get(index)
			field := fieldsByNumber[kind][descriptor.Number()]
			require.NotNil(t, field, descriptor.FullName())
			require.Same(t, field, fieldsByName[kind][descriptor.JSONName()], descriptor.FullName())
			require.Same(t, field, fieldsByName[kind][descriptor.TextName()], descriptor.FullName())
			require.Equal(t, descriptor.IsList(), field.repeated, descriptor.FullName())
			require.Equal(t, kind == messageAnyValue, descriptor.ContainingOneof() != nil, descriptor.FullName())
			if descriptor.Message() == nil {
				require.Equal(t, notMessage, field.child, descriptor.FullName())
				require.NotNil(t, field.json, descriptor.FullName())
				continue
			}
			walk(descriptor.Message())
			require.Equal(t, kinds[descriptor.Message().Name()], field.child, descriptor.FullName())
		}
	}
	walk((&collectortracev1.ExportTraceServiceRequest{}).ProtoReflect().Descriptor())
	require.Len(t, visited, len(kinds))
}

// pdata and the descriptors come from different modules, so an upgrade of pdata
// can add a field that the descriptors do not have yet. The guard would not see
// the elements of such a field.
func TestFieldsMatchPdataTypes(t *testing.T) {
	kinds := map[string]messageKind{
		"ExportTraceServiceRequest": messageExportRequest,
		"ResourceSpans":             messageResourceSpans,
		"Resource":                  messageResource,
		"ScopeSpans":                messageScopeSpans,
		"InstrumentationScope":      messageInstrumentationScope,
		"Span":                      messageSpan,
		"SpanEvent":                 messageSpanEvent,
		"SpanLink":                  messageSpanLink,
		"Status":                    messageStatus,
		"KeyValue":                  messageKeyValue,
		"AnyValue":                  messageAnyValue,
		"ArrayValue":                messageArrayValue,
		"KeyValueList":              messageKeyValueList,
		"EntityRef":                 messageEntityRef,
	}
	visited := map[messageKind]bool{}
	var walk func(reflect.Type)
	walk = func(message reflect.Type) {
		for message.Kind() == reflect.Pointer || message.Kind() == reflect.Slice {
			message = message.Elem()
		}
		if message.Kind() != reflect.Struct {
			return
		}
		kind, ok := kinds[message.Name()]
		require.Truef(t, ok, "no message kind for %s", message)
		if visited[kind] {
			return
		}
		visited[kind] = true
		var expected, names []string
		for index := range message.NumField() {
			field := message.Field(index)
			if field.Type.Kind() != reflect.Interface {
				expected = append(expected, strings.ToLower(field.Name))
				walk(field.Type)
				continue
			}
			// A oneof is an interface, and each of its members has a getter.
			getters := reflect.PointerTo(message)
			for index := range getters.NumMethod() {
				if name, ok := strings.CutPrefix(getters.Method(index).Name, "Get"); ok && name != field.Name {
					expected = append(expected, strings.ToLower(name))
				}
			}
		}
		for _, field := range otlpFields[kind] {
			names = append(names, strings.ToLower(field.names[0]))
		}
		require.ElementsMatch(t, expected, names, message)
	}
	walk(reflect.ValueOf(ptraceotlp.NewExportRequest()).FieldByName("orig").Type())
	for _, value := range []pcommon.Value{pcommon.NewValueSlice(), pcommon.NewValueMap()} {
		member := reflect.ValueOf(value).FieldByName("orig").Elem().FieldByName("Value").Elem()
		walk(member.Elem().Field(0).Type())
	}
	require.Len(t, visited, len(kinds))
}
