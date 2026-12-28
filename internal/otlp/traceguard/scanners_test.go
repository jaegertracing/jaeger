// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestCountLimits(t *testing.T) {
	inRequest := func(elements []byte) []byte { return elements }
	inResourceSpans := func(elements []byte) []byte { return bytesField(1, elements) }
	inScopeSpans := func(elements []byte) []byte { return bytesField(1, bytesField(2, elements)) }
	tests := []struct {
		name string
		// documented is the default limit that the READMEs of remote storage state.
		documented int
		limit      func(*limits) *int
		err        error
		// An element is a field with this number in the message that wrap builds,
		// and a message of this kind in JSON.
		number protowire.Number
		wrap   func(elements []byte) []byte
		kind   messageKind
		// others is how many other elements the limit counts.
		others int
	}{
		{
			name: "resource spans", documented: 100_000, err: errMaxResourceSpans,
			limit:  func(limits *limits) *int { return &limits.maxResourceSpans },
			number: 1, wrap: inRequest, kind: messageResourceSpans,
		},
		{
			name: "scope spans", documented: 100_000, err: errMaxScopeSpans,
			limit:  func(limits *limits) *int { return &limits.maxScopeSpans },
			number: 2, wrap: inResourceSpans, kind: messageScopeSpans,
		},
		{
			name: "spans", documented: 300_000, err: errMaxSpans,
			limit:  func(limits *limits) *int { return &limits.maxSpans },
			number: 2, wrap: inScopeSpans, kind: messageSpan,
		},
		{
			name: "events", documented: 400_000, err: errMaxEvents,
			limit:  func(limits *limits) *int { return &limits.maxEvents },
			number: 11, wrap: requestWithSpan, kind: messageSpanEvent,
		},
		{
			name: "links", documented: 400_000, err: errMaxLinks,
			limit:  func(limits *limits) *int { return &limits.maxLinks },
			number: 13, wrap: requestWithSpan, kind: messageSpanLink,
		},
		{
			name: "all elements", documented: 2_000_000, err: errMaxElements,
			limit:  func(limits *limits) *int { return &limits.maxElements },
			number: 1, wrap: func(elements []byte) []byte { return bytesField(1, bytesField(1, elements)) }, kind: messageKeyValue,
			others: 1, // the ResourceSpans that holds the attributes
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			check := func(limits limits, maximum int) {
				count := maximum - test.others
				protobuf := func(count int) []byte {
					return test.wrap(bytes.Repeat(bytesField(test.number, nil), count))
				}
				require.NoError(t, validateProtobuf(protobuf(count), limits))
				require.ErrorIs(t, validateProtobuf(protobuf(count+1), limits), test.err)

				json := func(count int) []byte {
					return fmt.Appendf(nil, jsonRequestsWith[test.kind], "{}"+strings.Repeat(",{}", count-1))
				}
				require.NoError(t, validateJSON(json(count), limits))
				require.ErrorIs(t, validateJSON(json(count+1), limits), test.err)
			}
			check(defaultLimits, test.documented)
			lowered := defaultLimits
			*test.limit(&lowered) = 3
			check(lowered, 3)
		})
	}
}

func TestValidateProtobufDeprecatedScopeSpans(t *testing.T) {
	limits := defaultLimits
	limits.maxSpans = 1
	require.NoError(t, validateProtobuf(traceRequestWithSpans(1, 1000), limits))
	require.ErrorIs(t, validateProtobuf(traceRequestWithSpans(2, 1000), limits), errMaxSpans)
}

// Fields of one message that differ do not count, except those of an AnyValue,
// which are one oneof. Every field that comes again counts.
func TestValidateProtobufCountsRepetitions(t *testing.T) {
	for index, fields := range otlpFields {
		kind := messageKind(index)
		var once []byte
		count := 0
		for _, field := range fields {
			if !field.repeated {
				once = append(once, bytesField(field.number, nil)...)
				count++
			}
		}
		again := 0
		if kind == messageAnyValue {
			again = count - 1
		}
		used := &budget{limits: defaultLimits}
		require.NoError(t, walkProtobuf(once, kind, used, 1))
		require.Equal(t, again, used.elements, "message kind %d", kind)
		used = &budget{limits: defaultLimits}
		require.NoError(t, walkProtobuf(append(once, once...), kind, used, 1))
		require.Equal(t, again+count, used.elements, "message kind %d", kind)
	}
}

func TestValidateProtobufFullTree(t *testing.T) {
	scalarAnyValue := appendVarintField(nil, 2, 1)
	scalarKeyValue := bytesField(2, scalarAnyValue)
	arrayValue := bytesField(1, scalarAnyValue)
	arrayKeyValue := bytesField(2, bytesField(5, arrayValue))
	keyValueList := bytesField(1, scalarKeyValue)
	listKeyValue := bytesField(2, bytesField(6, keyValueList))

	entityRef := append(bytesField(3, nil), bytesField(4, nil)...)
	resource := append(bytesField(1, arrayKeyValue), bytesField(3, entityRef)...)
	instrumentationScope := bytesField(3, listKeyValue)
	event := bytesField(3, scalarKeyValue)
	link := bytesField(4, scalarKeyValue)
	span := bytesField(9, scalarKeyValue)
	span = append(span, bytesField(11, event)...)
	span = append(span, bytesField(13, link)...)
	span = append(span, bytesField(15, nil)...)
	scopeSpans := append(bytesField(1, instrumentationScope), bytesField(2, span)...)
	resourceSpans := append(bytesField(1, resource), bytesField(2, scopeSpans)...)
	resourceSpans = append(resourceSpans, bytesField(1000, nil)...)

	limits := defaultLimits
	limits.maxElements = 16
	require.NoError(t, validateProtobuf(bytesField(1, resourceSpans), limits))
	limits.maxElements = 15
	require.ErrorIs(t, validateProtobuf(bytesField(1, resourceSpans), limits), errMaxElements)
}

func TestValidateProtobufCountsOneofsAndStrings(t *testing.T) {
	t.Run("duplicate AnyValue oneofs", func(t *testing.T) {
		anyValue := bytes.Repeat(appendVarintField(nil, 2, 1), 2)
		anyValue = append(anyValue, bytesField(5, nil)...)
		anyValue = append(anyValue, bytesField(6, nil)...)
		payload := requestWithSpan(bytesField(9, bytesField(2, anyValue)))
		limits := defaultLimits
		limits.maxElements = 7
		require.NoError(t, validateProtobuf(payload, limits))
		limits.maxElements = 6
		require.ErrorIs(t, validateProtobuf(payload, limits), errMaxElements)
	})

	t.Run("EntityRef repeated strings", func(t *testing.T) {
		entityRef := append(bytesField(3, nil), bytesField(4, nil)...)
		payload := bytesField(1, bytesField(1, bytesField(3, entityRef)))
		limits := defaultLimits
		limits.maxElements = 4
		require.NoError(t, validateProtobuf(payload, limits))
		limits.maxElements = 3
		require.ErrorIs(t, validateProtobuf(payload, limits), errMaxElements)
	})
}

func TestValidateProtobufDepth(t *testing.T) {
	keyValue := bytesField(2, appendVarintField(nil, 2, 1))
	nested := bytesField(2, bytesField(6, bytesField(1, keyValue)))
	payload := requestWithSpan(bytesField(9, nested))

	limits := defaultLimits
	limits.maxDepth = 5
	require.NoError(t, validateProtobuf(payload, limits))
	limits.maxDepth = 4
	require.ErrorIs(t, validateProtobuf(payload, limits), errMaxDepth)
}

func TestValidateProtobufUnknownFields(t *testing.T) {
	payload := appendVarintField(nil, 99, 1)
	payload = append(payload, bytesField(100, []byte{0xff, 0xff})...)
	require.NoError(t, validateProtobuf(payload, defaultLimits))
}

// pdata ends an unknown group at its first field that is not a group itself, and
// decodes the rest of it as fields of the enclosing message, so a group must not
// hide spans from the guard.
func TestValidateProtobufRejectsGroups(t *testing.T) {
	scalarAndSpans := append(appendVarintField(nil, 1, 0), bytes.Repeat(bytesField(2, nil), 2)...)
	tests := map[string][]byte{
		"empty":                groupField(nil),
		"scalar":               groupField(appendVarintField(nil, 1, 0)),
		"spans":                groupField(scalarAndSpans),
		"spans in inner group": groupField(groupField(scalarAndSpans)),
	}
	limits := defaultLimits
	limits.maxSpans = 1
	for name, scopeSpans := range tests {
		t.Run(name, func(t *testing.T) {
			payload := bytesField(1, bytesField(2, scopeSpans))
			require.EqualError(t, validateProtobuf(payload, limits), "malformed OTLP protobuf payload: unexpected group field 50")
		})
	}
}

func TestValidateProtobufMalformed(t *testing.T) {
	tests := map[string][]byte{
		"bad tag":               {0x80},
		"wrapped field number":  {0x8a, 0x80, 0x80, 0x80, 0x80, 0x01, 0x00}, // 1<<32 + 1, which pdata reads as 1
		"truncated child":       protowire.AppendTag(nil, 1, protowire.BytesType),
		"wrong child wire type": appendVarintField(nil, 1, 0),
		"unexpected end group":  protowire.AppendTag(nil, 20, protowire.EndGroupType),
		"unclosed group":        protowire.AppendTag(nil, 20, protowire.StartGroupType),
		"truncated scalar":      protowire.AppendTag(nil, 99, protowire.Fixed32Type),
	}
	for name, payload := range tests {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, validateProtobuf(payload, defaultLimits), "malformed OTLP protobuf payload")
		})
	}
}

// The guard must accept every attribute that pdata decodes from protobuf, because
// it refuses the whole request for one attribute. It must accept no other one,
// also in JSON, because the next service gets the request in protobuf.
func TestDefaultDepthLimitIsThatOfPdata(t *testing.T) {
	places := map[string]func(ptrace.ResourceSpans) pcommon.Map{
		"resource": func(resourceSpans ptrace.ResourceSpans) pcommon.Map {
			return resourceSpans.Resource().Attributes()
		},
		"scope": func(resourceSpans ptrace.ResourceSpans) pcommon.Map {
			return resourceSpans.ScopeSpans().AppendEmpty().Scope().Attributes()
		},
		"span": func(resourceSpans ptrace.ResourceSpans) pcommon.Map {
			return resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty().Attributes()
		},
		"event": func(resourceSpans ptrace.ResourceSpans) pcommon.Map {
			return resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty().Events().AppendEmpty().Attributes()
		},
		"link": func(resourceSpans ptrace.ResourceSpans) pcommon.Map {
			return resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty().Links().AppendEmpty().Attributes()
		},
	}
	shapes := map[string]struct {
		nest func(pcommon.Value) pcommon.Value
		// documented is the limit that the READMEs of remote storage state.
		documented int
	}{
		"arrays": {
			nest:       func(value pcommon.Value) pcommon.Value { return value.SetEmptySlice().AppendEmpty() },
			documented: 49,
		},
		"maps": {
			nest:       func(value pcommon.Value) pcommon.Value { return value.SetEmptyMap().PutEmpty("k") },
			documented: 32,
		},
	}
	for place, attributesOf := range places {
		for name, shape := range shapes {
			t.Run(place+" "+name, func(t *testing.T) {
				traces := ptrace.NewTraces()
				value := attributesOf(traces.ResourceSpans().AppendEmpty()).PutEmpty("k")
				request := ptraceotlp.NewExportRequestFromTraces(traces)
				nested := 0
				var expected error
				for expected == nil {
					value = shape.nest(value)
					nested++
					encoded, err := request.MarshalProto()
					require.NoError(t, err)
					encodedJSON, err := request.MarshalJSON()
					require.NoError(t, err)
					if ptraceotlp.NewExportRequest().UnmarshalProto(encoded) != nil {
						expected = errMaxDepth
					}
					require.ErrorIs(t, validateProtobuf(encoded, defaultLimits), expected)
					require.ErrorIs(t, validateJSON(encodedJSON, defaultLimits), expected)
				}
				assert.Equal(t, shape.documented+1, nested)
			})
		}
	}
}

// defaultHTTPBodyLimit is the max_request_body_size that confighttp uses when
// the configuration has none.
const defaultHTTPBodyLimit = 20 * 1024 * 1024

// httpServerAttributes are the attributes of an HTTP server span in version
// 1.12 of the semantic conventions. They are short, so a batch of such spans
// has more elements per byte than one with the generated attributes.
var httpServerAttributes = map[string]any{
	"http.method":      "GET",
	"http.scheme":      "http",
	"http.target":      "/orders/42",
	"http.route":       "/orders/{id}",
	"http.status_code": 200,
	"http.flavor":      "1.1",
	"http.client_ip":   "10.1.2.3",
	"http.user_agent":  "okhttp/4.12.0",
	"net.transport":    "ip_tcp",
	"net.host.name":    "checkout",
	"net.host.port":    8080,
	"net.peer.ip":      "10.1.2.3",
	"net.peer.port":    51324,
	"thread.id":        12,
	"thread.name":      "main",
}

// Every number of an embedding vector is an element, and takes 11 bytes. A batch
// that has little else must pass the default limits.
func TestDefaultLimitsAllowVectorsAtHTTPBodyLimit(t *testing.T) {
	number := bytesField(1, protowire.AppendFixed64(protowire.AppendTag(nil, 4, protowire.Fixed64Type), math.Float64bits(0.5)))
	vector := bytesField(9, bytesField(2, bytesField(5, bytes.Repeat(number, 1536))))
	span := bytesField(2, bytes.Repeat(vector, 100))
	payload := bytesField(1, bytesField(2, bytes.Repeat(span, defaultHTTPBodyLimit/len(span))))
	require.Greater(t, len(payload), defaultHTTPBodyLimit*9/10)
	require.NoError(t, validateProtobuf(payload, defaultLimits))
}

type realisticSpanShape struct {
	attributes      int
	httpAttributes  bool
	events          int
	eventAttributes int
	links           int
	linkAttributes  int
	// resourcePerSpan gives every span its own ResourceSpans with five
	// resource attributes, as after per-pod resource enrichment.
	resourcePerSpan bool
}

// realisticTraces returns spans of the given shape that take about 97% of maxSize
// bytes of protobuf.
func realisticTraces(t *testing.T, shape realisticSpanShape, maxSize int) []byte {
	build := func(count int) []byte {
		traces := ptrace.NewTraces()
		var scopeSpans ptrace.ScopeSpans
		for i := range count {
			if i == 0 || shape.resourcePerSpan {
				resourceSpans := traces.ResourceSpans().AppendEmpty()
				resourceSpans.Resource().Attributes().PutStr("service.name", "checkout")
				if shape.resourcePerSpan {
					for attribute := range 4 {
						resourceSpans.Resource().Attributes().PutStr(fmt.Sprintf("k8s.attribute.%d", attribute), "resource-value")
					}
				}
				scopeSpans = resourceSpans.ScopeSpans().AppendEmpty()
				scopeSpans.Scope().SetName("io.opentelemetry.http")
			}
			span := scopeSpans.Spans().AppendEmpty()
			span.SetTraceID(pcommon.TraceID{0: 1, 15: byte(i)})
			span.SetSpanID(pcommon.SpanID{0: 1, 7: byte(i)})
			span.SetParentSpanID(pcommon.SpanID{0: 1})
			span.SetName("GET /api/v1/orders/{id}")
			span.SetKind(ptrace.SpanKindServer)
			span.SetStartTimestamp(1_700_000_000_000_000_000)
			span.SetEndTimestamp(1_700_000_000_123_456_789)
			for attribute := range shape.attributes {
				span.Attributes().PutStr(fmt.Sprintf("http.attribute.%02d", attribute), "value-of-moderate-size")
			}
			if shape.httpAttributes {
				require.NoError(t, span.Attributes().FromRaw(httpServerAttributes))
			}
			for range shape.events {
				event := span.Events().AppendEmpty()
				event.SetName("exception")
				event.SetTimestamp(1_700_000_000_000_000_001)
				for attribute := range shape.eventAttributes {
					event.Attributes().PutStr(fmt.Sprintf("event.attribute.%d", attribute), "event-value")
				}
			}
			for range shape.links {
				link := span.Links().AppendEmpty()
				link.SetTraceID(pcommon.TraceID{0: 9, 15: byte(i)})
				link.SetSpanID(pcommon.SpanID{0: 9, 7: byte(i)})
				for attribute := range shape.linkAttributes {
					link.Attributes().PutStr(fmt.Sprintf("link.attribute.%d", attribute), "link-value")
				}
			}
		}
		payload, err := ptraceotlp.NewExportRequestFromTraces(traces).MarshalProto()
		require.NoError(t, err)
		return payload
	}
	// pdata encodes one span; the batch repeats its encoding so that large
	// batches stay cheap to build under the race detector.
	resourceSpans := protobufField(t, build(1), 1)
	var payload []byte
	if shape.resourcePerSpan {
		unit := bytesField(1, resourceSpans)
		payload = bytes.Repeat(unit, maxSize*97/100/len(unit))
	} else {
		resource := bytesField(1, protobufField(t, resourceSpans, 1))
		scopeSpans := protobufField(t, resourceSpans, 2)
		scope := bytesField(1, protobufField(t, scopeSpans, 1))
		span := bytesField(2, protobufField(t, scopeSpans, 2))
		spans := bytes.Repeat(span, maxSize*97/100/len(span))
		payload = bytesField(1, append(resource, bytesField(2, append(scope, spans...))...))
	}
	require.Greater(t, len(payload), maxSize*9/10)
	require.LessOrEqual(t, len(payload), maxSize)
	return payload
}

// protobufField returns the value of the only occurrence of a length-delimited
// field in message.
func protobufField(t *testing.T, message []byte, field protowire.Number) []byte {
	var value []byte
	found := 0
	for len(message) > 0 {
		number, wireType, tagLen := protowire.ConsumeTag(message)
		require.GreaterOrEqual(t, tagLen, 0)
		message = message[tagLen:]
		fieldLen := protowire.ConsumeFieldValue(number, wireType, message)
		require.GreaterOrEqual(t, fieldLen, 0)
		if number == field {
			require.Equal(t, protowire.BytesType, wireType)
			value, _ = protowire.ConsumeBytes(message)
			found++
		}
		message = message[fieldLen:]
	}
	require.Equal(t, 1, found, "field %d", field)
	return value
}

// Batches of ordinary spans that fill the default OTLP/HTTP body limit
// (20 MiB, five times the default gRPC message size) must pass the default
// limits with headroom: no budget may be more than 80% used.
func TestDefaultLimitsAllowRealisticBatchesAtHTTPBodyLimit(t *testing.T) {
	shapes := []realisticSpanShape{
		{attributes: 0},
		{attributes: 2},
		{attributes: 5},
		{attributes: 10},
		{attributes: 20},
		{httpAttributes: true},
		{events: 3, links: 2},
		{attributes: 5, events: 3, eventAttributes: 1, links: 2, linkAttributes: 1},
		{attributes: 10, events: 3, eventAttributes: 2, links: 2, linkAttributes: 1},
		{attributes: 2, resourcePerSpan: true},
	}
	for _, shape := range shapes {
		t.Run(fmt.Sprintf("%+v", shape), func(t *testing.T) {
			payload := realisticTraces(t, shape, defaultHTTPBodyLimit)

			// Equivalent to validateProtobuf, keeping the counts.
			used := &budget{limits: defaultLimits}
			require.NoError(t, walkProtobuf(payload, messageExportRequest, used, 1))
			withinHeadroom := func(count, limit int) bool { return count*5 <= limit*4 }
			assert.True(t, withinHeadroom(used.elements, DefaultMaxElements), "elements %d", used.elements)
			assert.True(t, withinHeadroom(used.spans, DefaultMaxSpans), "spans %d", used.spans)
			assert.True(t, withinHeadroom(used.events, DefaultMaxEvents), "events %d", used.events)
			assert.True(t, withinHeadroom(used.links, DefaultMaxLinks), "links %d", used.links)
			assert.True(t, withinHeadroom(used.resourceSpans, DefaultMaxResourceSpans), "resource spans %d", used.resourceSpans)
			assert.True(t, withinHeadroom(used.scopeSpans, DefaultMaxScopeSpans), "scope spans %d", used.scopeSpans)
		})
	}
}

func TestValidateJSONLimitsAndAliases(t *testing.T) {
	limits := defaultLimits
	limits.maxSpans = 1
	for _, format := range []string{
		`{"resourceSpans":[{"scopeSpans":[{"spans":[%s]}]}]}`,
		`{"resource_spans":[{"scope_spans":[{"spans":[%s]}]}]}`,
		`{"resourceSpans":[{"deprecatedScopeSpans":[{"spans":[%s]}]}]}`,
		`{"resourceSpans":[{"deprecated_scope_spans":[{"spans":[%s]}]}]}`,
	} {
		require.NoError(t, validateJSON(fmt.Appendf(nil, format, `{}`), limits), format)
		require.ErrorIs(t, validateJSON(fmt.Appendf(nil, format, `{},{}`), limits), errMaxSpans, format)
		require.ErrorIs(t, validateJSON(fmt.Appendf(nil, format, `null,null`), limits), errMaxSpans, format)
	}
}

func TestValidateJSONFullTreeAndAliases(t *testing.T) {
	payload := `{
		"resource_spans":[{
			"resource":{"attributes":[{"value":{"array_value":{"values":[{"bool_value":true}]}}}],"entity_refs":[{"id_keys":["a"],"descriptionKeys":["b"]}]},
			"scope_spans":[{
				"scope":{"attributes":[{"value":{"kvlist_value":{"values":[{"value":{"intValue":"1"}}]}}}]},
				"spans":[{"attributes":[{"value":{"string_value":"v"}}],"events":[{"attributes":[{"value":{"doubleValue":1}}]}],"links":[{"attributes":[{"value":{"bytes_value":""}}]}],"status":{}}]
			}],
			"deprecated_scope_spans":[null]
		}]
	}`
	limits := defaultLimits
	limits.maxElements = 16
	require.NoError(t, validateJSON([]byte(payload), limits))
	limits.maxElements = 15
	require.ErrorIs(t, validateJSON([]byte(payload), limits), errMaxElements)
}

func TestValidateJSONCountsOneofsAndStrings(t *testing.T) {
	t.Run("duplicate AnyValue oneofs", func(t *testing.T) {
		payload := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"attributes":[{"value":{"boolValue":true,"bool_value":false,"arrayValue":null,"kvlistValue":{}}}]}]}]}]}`
		limits := defaultLimits
		limits.maxElements = 7
		require.NoError(t, validateJSON([]byte(payload), limits))
		limits.maxElements = 6
		require.ErrorIs(t, validateJSON([]byte(payload), limits), errMaxElements)
	})

	t.Run("EntityRef repeated strings", func(t *testing.T) {
		payload := `{"resourceSpans":[{"resource":{"entityRefs":[{"idKeys":["",""],"description_keys":[""]}]}}]}`
		limits := defaultLimits
		limits.maxElements = 5
		require.NoError(t, validateJSON([]byte(payload), limits))
		limits.maxElements = 4
		require.ErrorIs(t, validateJSON([]byte(payload), limits), errMaxElements)
	})
}

func TestValidateJSONDepth(t *testing.T) {
	nested := `{"value":{"kvlistValue":{"values":[{"value":{"boolValue":true}}]}}}`
	payload := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"attributes":[` + nested + `]}]}]}]}`
	limits := defaultLimits
	limits.maxDepth = 5
	require.NoError(t, validateJSON([]byte(payload), limits))
	limits.maxDepth = 4
	require.ErrorIs(t, validateJSON([]byte(payload), limits), errMaxDepth)

	// pdata builds nothing from the value of an unknown field.
	require.NoError(t, validateJSON([]byte(`{"unknown":[[[[[[]]]]]]}`), limits))
}

func TestValidateJSONMalformed(t *testing.T) {
	tests := []string{
		``,
		`{`,
		`[]`,
		`{"resourceSpans":{}}`,
		`{"resourceSpans":[1]}`,
		`{"unknown":]}`,
		`{]`,
		`{1:null}`,
		`{"resourceSpans":[}`,
		`{"resourceSpans":[{"resource":{"entityRefs":[{"idKeys":[}]}}]}`,
	}
	for index, payload := range tests {
		t.Run(fmt.Sprintf("case_%d", index), func(t *testing.T) {
			require.Error(t, validateJSON([]byte(payload), defaultLimits))
		})
	}
}

func TestValidateJSONEdgeBranches(t *testing.T) {
	t.Run("null arrays", func(t *testing.T) {
		require.NoError(t, validateJSON([]byte(`{"resourceSpans":null}`), defaultLimits))
		require.NoError(t, validateJSON([]byte(`{"resourceSpans":[{"resource":{"entityRefs":[{"idKeys":null}]}}]}`), defaultLimits))
	})

	t.Run("truncated field name", func(t *testing.T) {
		require.Error(t, validateJSON([]byte(`{"unknown"`), defaultLimits))
	})

	t.Run("truncated unknown value", func(t *testing.T) {
		require.Error(t, validateJSON([]byte(`{"unknown":`), defaultLimits))
	})

	t.Run("unknown container is truncated", func(t *testing.T) {
		require.Error(t, validateJSON([]byte(`{"unknown":{`), defaultLimits))
	})

	t.Run("string array variants", func(t *testing.T) {
		idKeys := func(value string) []byte {
			return []byte(`{"resourceSpans":[{"resource":{"entityRefs":[{"idKeys":` + value + `}]}}]}`)
		}
		require.NoError(t, validateJSON(idKeys(`null`), defaultLimits))
		require.NoError(t, validateJSON(idKeys(`["a",null]`), defaultLimits))
		require.ErrorIs(t, validateJSON(idKeys(``), defaultLimits), errMalformedJSON)
		require.ErrorIs(t, validateJSON(idKeys(`{}`), defaultLimits), errMalformedJSON)
		require.ErrorIs(t, validateJSON(idKeys(`[1]`), defaultLimits), errMalformedJSON)
		require.ErrorIs(t, validateJSON(idKeys(`[`), defaultLimits), errMalformedJSON)

		// ResourceSpans and EntityRef use two elements.
		limits := defaultLimits
		limits.maxElements = 2
		require.NoError(t, validateJSON(idKeys(`[]`), limits))
		require.ErrorIs(t, validateJSON(idKeys(`[""]`), limits), errMaxElements)
	})

	t.Run("message array variants", func(t *testing.T) {
		require.NoError(t, validateJSON([]byte(`{"resourceSpans":[null]}`), defaultLimits))
		require.ErrorIs(t, validateJSON([]byte(`{"resourceSpans":`), defaultLimits), errMalformedJSON)
		require.ErrorIs(t, validateJSON([]byte(`{"resourceSpans":[`), defaultLimits), errMalformedJSON)
		require.ErrorIs(t, validateJSON([]byte(`{"resourceSpans":[{}`), defaultLimits), errMalformedJSON)
	})
}

// pdata does not stop at an error, but goes on to build elements from whatever
// follows, and it takes an empty field name for the end of the object. Each of
// these spans makes pdata build at least two spans or events that a parser with
// other rules would not see.
func TestValidateJSONFindsElementsWherePdataDoes(t *testing.T) {
	tests := []struct {
		name string
		span string
		rest string // follows the request
		err  error
	}{
		{name: "in the value of an empty field name", span: `{"":[{},{},{}]}`, err: errMaxSpans},
		{name: "in a field of the parent after an empty field name", span: `{"":null,"spans":[{},{},{}]}`, err: errMaxSpans},
		{name: "in an array that stands for a string", span: `{"name":[{},{},{}]}`, err: errMalformedJSON},
		{name: "in a field name after a number that stands for a string", span: `{"name":12,",{},{},{}":1}`, err: errMalformedJSON},
		{name: "in a field name after an invalid ID", span: `{"traceId":"zz","events":[{",{},{},{}":1}]}`, err: errMalformedJSON},
		{name: "in a field name after an unknown field out of range", span: `{"other":1e999,"events":[{",{},{},{}":1}]}`, err: errMalformedJSON},
		{name: "after the request", span: `{"attributes":[{"value":{"boolValue":"}}]}],"}}]}`, rest: `":null,"spans":[{},{},{}]`, err: errMalformedJSON},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := `{"resourceSpans":[{"scopeSpans":[{"spans":[` + test.span + `]}]}]}` + test.rest
			require.ErrorIs(t, validateJSON([]byte(payload), lowLimits()), test.err)
		})
	}
}

func TestValidateJSONStopsAtFirstError(t *testing.T) {
	limits := defaultLimits
	limits.maxElements = 3 // exceeded by what follows the error
	for _, payload := range []string{
		fmt.Sprintf(jsonRequestsWith[messageAnyValue], `{"bytesValue":"!","boolValue":true,"boolValue":true}`),
		fmt.Sprintf(jsonRequestsWith[messageEntityRef], `{"idKeys":["\x,,,,"]}`),
		fmt.Sprintf(jsonRequestsWith[messageAnyValue], `{"other":1e999,"other":1,"other":1}`),
		fmt.Sprintf(jsonRequestsWith[messageAnyValue], `{"other" 1,"other":1,"other":1}`),
	} {
		require.ErrorIs(t, validateJSON([]byte(payload), limits), errMalformedJSON, payload)
	}
}

// jsonRequestsWith has, for every message, a request with %s in the place of
// one such message.
var jsonRequestsWith = map[messageKind]string{
	messageExportRequest:        `%s`,
	messageResourceSpans:        `{"resourceSpans":[%s]}`,
	messageResource:             `{"resourceSpans":[{"resource":%s}]}`,
	messageEntityRef:            `{"resourceSpans":[{"resource":{"entityRefs":[%s]}}]}`,
	messageScopeSpans:           `{"resourceSpans":[{"scopeSpans":[%s]}]}`,
	messageInstrumentationScope: `{"resourceSpans":[{"scopeSpans":[{"scope":%s}]}]}`,
	messageSpan:                 `{"resourceSpans":[{"scopeSpans":[{"spans":[%s]}]}]}`,
	messageSpanEvent:            `{"resourceSpans":[{"scopeSpans":[{"spans":[{"events":[%s]}]}]}]}`,
	messageSpanLink:             `{"resourceSpans":[{"scopeSpans":[{"spans":[{"links":[%s]}]}]}]}`,
	messageStatus:               `{"resourceSpans":[{"scopeSpans":[{"spans":[{"status":%s}]}]}]}`,
	messageKeyValue:             `{"resourceSpans":[{"resource":{"attributes":[%s]}}]}`,
	messageAnyValue:             `{"resourceSpans":[{"resource":{"attributes":[{"value":%s}]}}]}`,
	messageArrayValue:           `{"resourceSpans":[{"resource":{"attributes":[{"value":{"arrayValue":%s}}]}}]}`,
	messageKeyValueList:         `{"resourceSpans":[{"resource":{"attributes":[{"value":{"kvlistValue":%s}}]}}]}`,
}

// The guard must fail on every value on which pdata fails, because pdata would
// go on after the error to elements that the guard has not counted. It must not
// fail on any other value.
func TestValidateJSONFailsWherePdataDoes(t *testing.T) {
	values := []string{
		``, `null`, `nul`, `true`, `false`, `tru`, `{}`, `[]`, `[null]`, `[{}]`, `[""]`, `{"a":[1,"b",{"c":null}]}`,
		`0`, `7`, `-1`, `-`, `+1`, `01`, `1.`, `1.5`, `0.5`, `1e3`, `1e999`, `0.1e40`,
		`2147483648`, `4294967296`, `9223372036854775808`, `18446744073709551616`,
		`""`, `"7"`, `"-1"`, `"1.5"`, `"1e999"`, `"NaN"`, `"Infinity"`, `"\u0037"`,
		`"2147483648"`, `"4294967296"`, `"9223372036854775808"`, `"18446744073709551616"`,
		`"a\nb"`, "\"a\nb\"", "\"\\n\t\"", `"\x"`, `"a`, `'a'`,
		`"AQID"`, `"AQ=="`, `"AQ"`, "\"AQ\nID\"",
		`"0102030405060708"`, `"010203040506070G"`, `"010203040506070"`,
		`"0102030405060708090A0b0c0d0e0f10"`, `"0102030405060708090a0b0c0d0e0f1"`,
		`"SPAN_KIND_CONSUMER"`, `"STATUS_CODE_ERROR"`, `"SPAN_KIND"`,
	}
	agree := func(payload string) {
		pdataErr := ptraceotlp.NewExportRequest().UnmarshalJSON([]byte(payload))
		guardErr := validateJSON([]byte(payload), defaultLimits)
		assert.Equalf(t, pdataErr != nil, guardErr != nil, "%s\npdata: %v\nguard: %v", payload, pdataErr, guardErr)
	}
	for kind, request := range jsonRequestsWith {
		names := []string{"", "other"}
		for _, field := range otlpFields[kind] {
			names = append(names, field.names...)
		}
		for _, value := range values {
			agree(fmt.Sprintf(request, value))
			for _, name := range names {
				agree(fmt.Sprintf(request, `{"`+name+`":`+value+`}`))
			}
		}
	}
	// pdata reads nothing after the request.
	for _, rest := range []string{" ", "\n", "{}", "\n{}", "x", "}", ",", "\x00"} {
		agree(`{"resourceSpans":[{}]}` + rest)
	}
}

func TestJSONErrorsNameOnlyFieldsOfOTLP(t *testing.T) {
	tests := []struct {
		payload string
		message string
	}{
		{payload: `secret`, message: `malformed OTLP JSON payload`},
		{payload: `{"secret":secret}`, message: `malformed OTLP JSON payload`},
		{payload: `{"resourceSpans":[{"secret":secret}]}`, message: `malformed OTLP JSON payload near field "resourceSpans"`},
		{payload: `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"secret"}]}]}]}`, message: `malformed OTLP JSON payload near field "traceId"`},
	}
	for _, test := range tests {
		err := validateJSON([]byte(test.payload), defaultLimits)
		require.ErrorIs(t, err, errMalformedJSON)
		require.EqualError(t, err, test.message)
	}
}

func TestNew(t *testing.T) {
	guard, err := New(HTTPConfig{})
	require.NoError(t, err)
	require.Equal(t, defaultTracesURL, guard.tracesURLPath)
	guard, err = New(HTTPConfig{TracesURLPath: "/custom/traces"})
	require.NoError(t, err)
	require.Equal(t, "/custom/traces", guard.tracesURLPath)

	require.Equal(t, "jaeger_otlp_trace_guard", ID.String())
}

func bytesField(number protowire.Number, value []byte) []byte {
	result := protowire.AppendTag(nil, number, protowire.BytesType)
	return protowire.AppendBytes(result, value)
}

func appendVarintField(destination []byte, number protowire.Number, value uint64) []byte {
	destination = protowire.AppendTag(destination, number, protowire.VarintType)
	return protowire.AppendVarint(destination, value)
}

// groupField wraps content in a group that no OTLP message defines.
func groupField(content []byte) []byte {
	result := append(protowire.AppendTag(nil, 50, protowire.StartGroupType), content...)
	return protowire.AppendTag(result, 50, protowire.EndGroupType)
}

func requestWithSpan(span []byte) []byte {
	return bytesField(1, bytesField(2, bytesField(2, span)))
}

func traceRequestWithSpans(count int, scopeSpansField protowire.Number) []byte {
	spans := bytes.Repeat(bytesField(2, nil), count)
	return bytesField(1, bytesField(scopeSpansField, spans))
}

func FuzzValidateProtobuf(f *testing.F) {
	f.Add([]byte{})
	f.Add(traceRequestWithSpans(2, 2))
	f.Add([]byte{0x0a, 0xff})
	f.Add(bytesField(1, bytesField(2, groupField(append(appendVarintField(nil, 1, 0), bytes.Repeat(bytesField(2, nil), 3)...)))))
	attribute := bytesField(2, appendVarintField(nil, 2, 1))
	f.Add(requestWithSpan(bytesField(9, bytesField(2, bytesField(5, bytes.Repeat(bytesField(1, appendVarintField(nil, 2, 1)), 13))))))
	f.Add(requestWithSpan(bytesField(9, bytesField(2, bytesField(6, bytesField(1, bytesField(2, bytesField(6, bytesField(1, attribute)))))))))
	limits := lowLimits()
	f.Fuzz(func(t *testing.T, payload []byte) {
		if validateProtobuf(payload, limits) == nil {
			request := ptraceotlp.NewExportRequest()
			_ = request.UnmarshalProto(payload)
			requireWithinLimits(t, request, limits)
		}
	})
}

func FuzzValidateJSON(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{}]}]}]}`))
	f.Add([]byte(`{"unknown":[[[null]]]}`))
	f.Add([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"":[{},{},{}]}]}]}]}`))
	f.Add([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"name":12,",{},{},{}":1}]}]}]}`))
	f.Add([]byte(`{"resourceSpans":[{"resource":{"attributes":[{"value":{"arrayValue":{"values":[` + strings.Repeat(`{"intValue":1},`, 14) + `{}]}}}]}}]}`))
	f.Add([]byte(`{"resourceSpans":[{"resource":{"attributes":[{"value":{"arrayValue":{"values":[{"arrayValue":{"values":[{"intValue":1}]}}]}}}]}}]}`))
	limits := lowLimits()
	f.Fuzz(func(t *testing.T, payload []byte) {
		err := validateJSON(payload, limits)
		if isLimitError(err) {
			return
		}
		request := ptraceotlp.NewExportRequest()
		require.Equal(t, request.UnmarshalJSON(payload) != nil, err != nil)
		if err == nil {
			requireWithinLimits(t, request, limits)
		}
	})
}

// lowLimits returns limits that a short payload can exceed.
func lowLimits() limits {
	limits := defaultLimits
	limits.maxResourceSpans = 2
	limits.maxScopeSpans = 2
	limits.maxSpans = 2
	limits.maxEvents = 2
	limits.maxLinks = 2
	limits.maxElements = 16
	limits.maxDepth = 5
	return limits
}

// requireWithinLimits checks what pdata built from a payload that the guard
// accepted. A payload that pdata fails to decode counts too, because pdata
// allocates everything that precedes the failure.
func requireWithinLimits(t *testing.T, request ptraceotlp.ExportRequest, limits limits) {
	var scopeSpans, spans, events, links int
	var built builtAttributes
	resourceSpans := request.Traces().ResourceSpans()
	for _, resource := range resourceSpans.All() {
		built.addMap(resource.Resource().Attributes(), 1)
		scopeSpans += resource.ScopeSpans().Len()
		for _, scope := range resource.ScopeSpans().All() {
			built.addMap(scope.Scope().Attributes(), 1)
			spans += scope.Spans().Len()
			for _, span := range scope.Spans().All() {
				built.addMap(span.Attributes(), 1)
				events += span.Events().Len()
				for _, event := range span.Events().All() {
					built.addMap(event.Attributes(), 1)
				}
				links += span.Links().Len()
				for _, link := range span.Links().All() {
					built.addMap(link.Attributes(), 1)
				}
			}
		}
	}
	require.LessOrEqual(t, resourceSpans.Len(), limits.maxResourceSpans)
	require.LessOrEqual(t, scopeSpans, limits.maxScopeSpans)
	require.LessOrEqual(t, spans, limits.maxSpans)
	require.LessOrEqual(t, events, limits.maxEvents)
	require.LessOrEqual(t, links, limits.maxLinks)
	require.LessOrEqual(t, resourceSpans.Len()+scopeSpans+spans+events+links+built.elements, limits.maxElements)
	require.LessOrEqual(t, built.depth, limits.maxDepth)
}

// builtAttributes counts the attributes and array values that pdata built, and
// how deep the messages of an attribute nest.
type builtAttributes struct {
	elements int
	depth    int
}

// addMap adds attributes whose KeyValue messages are at the given depth.
func (b *builtAttributes) addMap(attributes pcommon.Map, depth int) {
	for _, value := range attributes.All() {
		b.elements++
		b.depth = max(b.depth, depth)
		b.addValue(value, depth+1)
	}
}

// addValue adds what an AnyValue message at the given depth holds.
func (b *builtAttributes) addValue(value pcommon.Value, depth int) {
	switch value.Type() {
	case pcommon.ValueTypeEmpty: // or no AnyValue at all
	case pcommon.ValueTypeMap:
		b.depth = max(b.depth, depth+1)
		b.addMap(value.Map(), depth+2)
	case pcommon.ValueTypeSlice:
		b.depth = max(b.depth, depth+1)
		for _, element := range value.Slice().All() {
			b.elements++
			b.depth = max(b.depth, depth+2)
			b.addValue(element, depth+2)
		}
	default:
		b.depth = max(b.depth, depth)
	}
}

// Skipping an unknown array must not allocate per element.
func TestValidateJSONSkipsLargeUnknownArrayWithoutPerElementAllocations(t *testing.T) {
	small := unknownStringArrayJSON(10)
	large := unknownStringArrayJSON(100_000)
	smallAllocs := testing.AllocsPerRun(5, func() {
		require.NoError(t, validateJSON(small, defaultLimits))
	})
	largeAllocs := testing.AllocsPerRun(5, func() {
		require.NoError(t, validateJSON(large, defaultLimits))
	})
	require.Less(t, largeAllocs, smallAllocs+50)
}

func BenchmarkValidateJSONLargeUnknownArray(b *testing.B) {
	payload := unknownStringArrayJSON(1_000_000)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := validateJSON(payload, defaultLimits); err != nil {
			b.Fatal(err)
		}
	}
}

func unknownStringArrayJSON(count int) []byte {
	elements := strings.TrimSuffix(strings.Repeat(`"ab",`, count), ",")
	return []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"unknown":[` + elements + `]}]}]}]}`)
}

func BenchmarkValidateProtobufDefaultBatch(b *testing.B) {
	anyValue := appendVarintField(nil, 2, 1)
	keyValue := bytesField(2, anyValue)
	span := bytes.Repeat(bytesField(9, keyValue), 25)
	payload := bytesField(1, bytesField(2, bytes.Repeat(bytesField(2, span), 8_192)))
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		if err := validateProtobuf(payload, defaultLimits); err != nil {
			b.Fatal(err)
		}
	}
}

// pdata decodes every occurrence of a non-repeated field, so each occurrence
// after the first in one message counts as an element.
func TestValidateProtobufCountsRepeatedSingularFields(t *testing.T) {
	name := protowire.AppendBytes(protowire.AppendTag(nil, 5, protowire.BytesType), []byte("checkout"))
	status := bytesField(15, nil)
	tests := []struct {
		name    string
		payload []byte
		// elements is the ResourceSpans, ScopeSpans and Span plus one for each
		// repeated singular field occurrence.
		elements int
	}{
		{name: "name once", payload: requestWithSpan(name), elements: 3},
		{name: "name three times", payload: requestWithSpan(bytes.Repeat(name, 3)), elements: 5},
		{name: "status twice", payload: requestWithSpan(append(status, status...)), elements: 4},
		{name: "one name in each of two spans", payload: bytesField(1, bytesField(2, append(bytesField(2, name), bytesField(2, name)...))), elements: 4},
		{name: "unknown field twice", payload: requestWithSpan(append(bytesField(100, nil), bytesField(100, nil)...)), elements: 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := defaultLimits
			limits.maxElements = test.elements
			require.NoError(t, validateProtobuf(test.payload, limits))
			limits.maxElements = test.elements - 1
			require.ErrorIs(t, validateProtobuf(test.payload, limits), errMaxElements)
		})
	}
}

func TestValidateJSONCountsRepeatedSingularFields(t *testing.T) {
	span := func(fields string) string {
		return `{"resourceSpans":[{"scopeSpans":[{"spans":[` + fields + `]}]}]}`
	}
	tests := []struct {
		name     string
		payload  string
		elements int
	}{
		{name: "name once", payload: span(`{"name":"checkout"}`), elements: 3},
		{name: "name three times", payload: span(`{"name":"checkout","name":"checkout","name":"checkout"}`), elements: 5},
		{name: "field and its alias", payload: span(`{"traceState":"a","trace_state":"b"}`), elements: 4},
		{name: "status twice", payload: span(`{"status":{},"status":{}}`), elements: 4},
		{name: "one name in each of two spans", payload: span(`{"name":"checkout"},{"name":"checkout"}`), elements: 4},
		// pdata allocates the name of each unknown field it skips.
		{name: "unknown field twice", payload: span(`{"other":1,"other":1}`), elements: 5},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := defaultLimits
			limits.maxElements = test.elements
			require.NoError(t, validateJSON([]byte(test.payload), limits))
			limits.maxElements = test.elements - 1
			require.ErrorIs(t, validateJSON([]byte(test.payload), limits), errMaxElements)
		})
	}
}

// pdata reads the name of every repeated field occurrence, even when the
// array is empty and adds no elements, so each occurrence after the first in
// one message counts as an element.
func TestValidateJSONCountsRepeatedRepeatedFields(t *testing.T) {
	span := func(fields string) string {
		return `{"resourceSpans":[{"scopeSpans":[{"spans":[` + fields + `]}]}]}`
	}
	tests := []struct {
		name     string
		payload  string
		elements int
	}{
		{name: "links once", payload: span(`{"links":[]}`), elements: 3},
		{name: "links three times", payload: span(`{"links":[],"links":[],"links":[]}`), elements: 5},
		{name: "links with elements", payload: span(`{"links":[{}],"links":[{}]}`), elements: 6},
		{name: "events twice and attributes twice", payload: span(`{"events":[],"attributes":[],"events":[],"attributes":[]}`), elements: 5},
		{name: "one links in each of two spans", payload: span(`{"links":[]},{"links":[]}`), elements: 4},
		{
			name:     "field and its alias",
			payload:  `{"resourceSpans":[{"scopeSpans":[]}],"resource_spans":[]}`,
			elements: 2,
		},
		{
			name:     "deprecated scope spans and its alias",
			payload:  `{"resourceSpans":[{"scopeSpans":[],"deprecatedScopeSpans":[],"deprecated_scope_spans":[]}]}`,
			elements: 2,
		},
		{
			name:     "scope spans and deprecated scope spans are different fields",
			payload:  `{"resourceSpans":[{"scopeSpans":[],"deprecatedScopeSpans":[]}]}`,
			elements: 1,
		},
		{
			name:     "EntityRef repeated strings by alias",
			payload:  `{"resourceSpans":[{"resource":{"entityRefs":[{"idKeys":[],"id_keys":[],"descriptionKeys":[""]}]}}]}`,
			elements: 4,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := defaultLimits
			limits.maxElements = test.elements
			require.NoError(t, validateJSON([]byte(test.payload), limits))
			limits.maxElements = test.elements - 1
			require.ErrorIs(t, validateJSON([]byte(test.payload), limits), errMaxElements)
		})
	}
}

// A span with 1,999,996 empty attributes and 1,000,000 occurrences of
// "links":[] fits within the default limits unless the repeated "links" names
// are counted.
func TestValidateJSONCountsEmptyRepeatedFieldsAtDefaultLimits(t *testing.T) {
	attributes := strings.Repeat("{},", 1_999_996)
	attributes = attributes[:len(attributes)-1]
	links := strings.Repeat(`"links":[],`, 1_000_000)
	payload := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"attributes":[` + attributes + `],` + links + `"name":"x"}]}]}]}`
	require.Less(t, len(payload), defaultHTTPBodyLimit)
	require.ErrorIs(t, validateJSON([]byte(payload), defaultLimits), errMaxElements)
}
