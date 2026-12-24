// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package traceguard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestValidateProtobufDefaultSpanLimit(t *testing.T) {
	require.NoError(t, validateProtobuf(traceRequestWithSpans(DefaultMaxSpans, 2), defaultLimits))
	require.ErrorIs(t, validateProtobuf(traceRequestWithSpans(DefaultMaxSpans+1, 2), defaultLimits), errMaxSpans)
}

func TestValidateProtobufDeprecatedScopeSpans(t *testing.T) {
	limits := defaultLimits
	limits.maxSpans = 1
	require.NoError(t, validateProtobuf(traceRequestWithSpans(1, 1000), limits))
	require.ErrorIs(t, validateProtobuf(traceRequestWithSpans(2, 1000), limits), errMaxSpans)
}

func TestValidateProtobufTypedLimits(t *testing.T) {
	tests := []struct {
		name   string
		data   []byte
		adjust func(*limits)
		err    error
	}{
		{
			name: "resource spans",
			data: append(bytesField(1, nil), bytesField(1, nil)...),
			adjust: func(limits *limits) {
				limits.maxResourceSpans = 1
			},
			err: errMaxResourceSpans,
		},
		{
			name: "scope spans",
			data: bytesField(1, append(bytesField(2, nil), bytesField(2, nil)...)),
			adjust: func(limits *limits) {
				limits.maxScopeSpans = 1
			},
			err: errMaxScopeSpans,
		},
		{
			name: "spans",
			data: traceRequestWithSpans(2, 2),
			adjust: func(limits *limits) {
				limits.maxSpans = 1
			},
			err: errMaxSpans,
		},
		{
			name: "events",
			data: requestWithSpan(append(bytesField(11, nil), bytesField(11, nil)...)),
			adjust: func(limits *limits) {
				limits.maxEvents = 1
			},
			err: errMaxEvents,
		},
		{
			name: "links",
			data: requestWithSpan(append(bytesField(13, nil), bytesField(13, nil)...)),
			adjust: func(limits *limits) {
				limits.maxLinks = 1
			},
			err: errMaxLinks,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := defaultLimits
			test.adjust(&limits)
			require.ErrorIs(t, validateProtobuf(test.data, limits), test.err)
		})
	}
}

func TestValidateProtobufTotalAllocationLimit(t *testing.T) {
	anyValue := appendVarintField(nil, 2, 1)
	keyValue := bytesField(2, anyValue)
	payload := requestWithSpan(bytesField(9, keyValue))

	// Root, ResourceSpans, ScopeSpans, Span, KeyValue, AnyValue, and the
	// AnyValue oneof wrapper are allocation-bearing nodes.
	limits := defaultLimits
	limits.maxNodes = 7
	require.NoError(t, validateProtobuf(payload, limits))
	limits.maxNodes = 6
	require.ErrorIs(t, validateProtobuf(payload, limits), errMaxNodes)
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

	require.NoError(t, validateProtobuf(bytesField(1, resourceSpans), defaultLimits))
}

func TestValidateProtobufCountsEveryAllocation(t *testing.T) {
	t.Run("duplicate AnyValue oneofs", func(t *testing.T) {
		anyValue := bytes.Repeat(appendVarintField(nil, 2, 1), 3)
		payload := requestWithSpan(bytesField(9, bytesField(2, anyValue)))
		limits := defaultLimits
		limits.maxNodes = 8
		require.ErrorIs(t, validateProtobuf(payload, limits), errMaxNodes)
	})

	t.Run("EntityRef repeated strings", func(t *testing.T) {
		entityRef := append(bytesField(3, nil), bytesField(4, nil)...)
		payload := bytesField(1, bytesField(1, bytesField(3, entityRef)))
		limits := defaultLimits
		limits.maxNodes = 4
		require.ErrorIs(t, validateProtobuf(payload, limits), errMaxNodes)
	})
}

func TestValidateProtobufDepth(t *testing.T) {
	innerAnyValue := appendVarintField(nil, 2, 1)
	outerAnyValue := bytesField(5, bytesField(1, innerAnyValue))
	payload := requestWithSpan(bytesField(9, bytesField(2, outerAnyValue)))

	limits := defaultLimits
	limits.maxDepth = 8
	require.NoError(t, validateProtobuf(payload, limits))
	limits.maxDepth = 7
	require.ErrorIs(t, validateProtobuf(payload, limits), errMaxDepth)

	innerKeyValue := bytesField(2, innerAnyValue)
	listAnyValue := bytesField(6, bytesField(1, innerKeyValue))
	payload = requestWithSpan(bytesField(9, bytesField(2, listAnyValue)))
	limits.maxDepth = 9
	require.NoError(t, validateProtobuf(payload, limits))
	limits.maxDepth = 8
	require.ErrorIs(t, validateProtobuf(payload, limits), errMaxDepth)
}

func TestValidateProtobufUnknownFieldsAndGroups(t *testing.T) {
	payload := appendVarintField(nil, 99, 1)
	payload = append(payload, bytesField(100, []byte{0xff, 0xff})...)
	require.NoError(t, validateProtobuf(payload, defaultLimits))

	group := protowire.AppendTag(nil, 50, protowire.StartGroupType)
	group = appendVarintField(group, 1, 1)
	group = protowire.AppendTag(group, 50, protowire.EndGroupType)
	require.NoError(t, validateProtobuf(group, defaultLimits))

	limits := defaultLimits
	limits.maxDepth = 1
	require.ErrorIs(t, validateProtobuf(group, limits), errMaxDepth)
}

func TestValidateProtobufMalformed(t *testing.T) {
	tests := map[string][]byte{
		"bad tag":               {0x80},
		"truncated child":       protowire.AppendTag(nil, 1, protowire.BytesType),
		"wrong child wire type": appendVarintField(nil, 1, 1),
		"unexpected end group":  protowire.AppendTag(nil, 20, protowire.EndGroupType),
		"unclosed group":        protowire.AppendTag(nil, 20, protowire.StartGroupType),
		"mismatched group": append(
			protowire.AppendTag(nil, 20, protowire.StartGroupType),
			protowire.AppendTag(nil, 21, protowire.EndGroupType)...,
		),
	}
	for name, payload := range tests {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, validateProtobuf(payload, defaultLimits), "malformed OTLP protobuf payload")
		})
	}
}

func TestValidateProtobufEdgeBranches(t *testing.T) {
	t.Run("invalid limits", func(t *testing.T) {
		limits := defaultLimits
		limits.maxNodes = 0
		require.Error(t, validateProtobuf(nil, limits))
	})

	t.Run("nested AnyValue wrapper exceeds total", func(t *testing.T) {
		payload := requestWithSpan(bytesField(9, bytesField(2, bytesField(5, nil))))
		limits := defaultLimits
		limits.maxNodes = 6
		require.ErrorIs(t, validateProtobuf(payload, limits), errMaxNodes)
	})

	t.Run("malformed unknown scalar", func(t *testing.T) {
		payload := protowire.AppendTag(nil, 99, protowire.Fixed32Type)
		require.Error(t, validateProtobuf(payload, defaultLimits))
	})

	t.Run("malformed tag inside group", func(t *testing.T) {
		payload := append(protowire.AppendTag(nil, 50, protowire.StartGroupType), 0x80)
		require.Error(t, validateProtobuf(payload, defaultLimits))
	})

	t.Run("nested group exceeds depth", func(t *testing.T) {
		payload := protowire.AppendTag(nil, 50, protowire.StartGroupType)
		payload = protowire.AppendTag(payload, 51, protowire.StartGroupType)
		payload = protowire.AppendTag(payload, 51, protowire.EndGroupType)
		payload = protowire.AppendTag(payload, 50, protowire.EndGroupType)
		limits := defaultLimits
		limits.maxDepth = 2
		require.ErrorIs(t, validateProtobuf(payload, limits), errMaxDepth)
	})

	t.Run("malformed scalar inside group", func(t *testing.T) {
		payload := protowire.AppendTag(nil, 50, protowire.StartGroupType)
		payload = protowire.AppendTag(payload, 51, protowire.Fixed64Type)
		require.Error(t, validateProtobuf(payload, defaultLimits))
	})
}

func TestProtobufAllocationClassification(t *testing.T) {
	tests := []struct {
		parent   messageKind
		field    protowire.Number
		wireType protowire.Type
		expected bool
	}{
		{parent: messageEntityRef, field: 3, wireType: protowire.BytesType, expected: true},
		{parent: messageEntityRef, field: 3, wireType: protowire.VarintType, expected: false},
		{parent: messageAnyValue, field: 1, wireType: protowire.BytesType, expected: true},
		{parent: messageAnyValue, field: 7, wireType: protowire.BytesType, expected: true},
		{parent: messageAnyValue, field: 2, wireType: protowire.VarintType, expected: true},
		{parent: messageAnyValue, field: 3, wireType: protowire.VarintType, expected: true},
		{parent: messageAnyValue, field: 8, wireType: protowire.VarintType, expected: true},
		{parent: messageAnyValue, field: 4, wireType: protowire.Fixed64Type, expected: true},
		{parent: messageAnyValue, field: 4, wireType: protowire.VarintType, expected: false},
		{parent: messageSpan, field: 1, wireType: protowire.BytesType, expected: false},
		{parent: messageAnyValue, field: 99, wireType: protowire.BytesType, expected: false},
	}
	for _, test := range tests {
		require.Equal(t, test.expected, protobufAllocation(test.parent, test.field, test.wireType))
	}
}

func TestValidateProtobufDefaultLimitBoundaries(t *testing.T) {
	repeated := func(field protowire.Number, count int) []byte {
		return bytes.Repeat(bytesField(field, nil), count)
	}
	tests := []struct {
		name    string
		payload func(count int) []byte
		limit   int
		err     error
	}{
		{name: "resource spans", payload: func(n int) []byte { return repeated(1, n) }, limit: DefaultMaxResourceSpans, err: errMaxResourceSpans},
		{name: "scope spans", payload: func(n int) []byte { return bytesField(1, repeated(2, n)) }, limit: DefaultMaxScopeSpans, err: errMaxScopeSpans},
		{name: "events", payload: func(n int) []byte { return requestWithSpan(repeated(11, n)) }, limit: DefaultMaxEvents, err: errMaxEvents},
		{name: "links", payload: func(n int) []byte { return requestWithSpan(repeated(13, n)) }, limit: DefaultMaxLinks, err: errMaxLinks},
		// The request, ResourceSpans, ScopeSpans and Span use four nodes.
		{name: "nodes", payload: func(n int) []byte { return requestWithSpan(repeated(9, n-4)) }, limit: DefaultMaxNodes, err: errMaxNodes},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, validateProtobuf(test.payload(test.limit), defaultLimits))
			require.ErrorIs(t, validateProtobuf(test.payload(test.limit+1), defaultLimits), test.err)
		})
	}
}

type realisticSpanShape struct {
	attributes      int
	events          int
	eventAttributes int
	links           int
	linkAttributes  int
	// resourcePerSpan gives every span its own ResourceSpans with five
	// resource attributes, as after per-pod resource enrichment.
	resourcePerSpan bool
}

// realisticTraces returns as many spans of the given shape as fit in maxSize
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
		{events: 3, links: 2},
		{attributes: 5, events: 3, eventAttributes: 1, links: 2, linkAttributes: 1},
		{attributes: 10, events: 3, eventAttributes: 2, links: 2, linkAttributes: 1},
		{attributes: 2, resourcePerSpan: true},
	}
	for _, shape := range shapes {
		t.Run(fmt.Sprintf("%+v", shape), func(t *testing.T) {
			payload := realisticTraces(t, shape, int(defaultMaxRequestBodySize))

			// Equivalent to validateProtobuf, keeping the counts.
			used := &budget{limits: defaultLimits}
			require.NoError(t, walkProtobuf(payload, messageExportRequest, used, 1))
			withinHeadroom := func(count, limit int) bool { return count*5 <= limit*4 }
			assert.True(t, withinHeadroom(used.nodes, DefaultMaxNodes), "nodes %d", used.nodes)
			assert.True(t, withinHeadroom(used.spans, DefaultMaxSpans), "spans %d", used.spans)
			assert.True(t, withinHeadroom(used.events, DefaultMaxEvents), "events %d", used.events)
			assert.True(t, withinHeadroom(used.links, DefaultMaxLinks), "links %d", used.links)
			assert.True(t, withinHeadroom(used.resourceSpans, DefaultMaxResourceSpans), "resource spans %d", used.resourceSpans)
			assert.True(t, withinHeadroom(used.scopeSpans, DefaultMaxScopeSpans), "scope spans %d", used.scopeSpans)
		})
	}
}

func TestValidateJSONLimitsAndAliases(t *testing.T) {
	aliases := []string{
		`{"resourceSpans":[{"scopeSpans":[{"spans":[{}]}]}]}`,
		`{"resource_spans":[{"scope_spans":[{"spans":[{}]}]}]}`,
		`{"resourceSpans":[{"deprecatedScopeSpans":[{"spans":[{}]}]}]}`,
		`{"resourceSpans":[{"deprecated_scope_spans":[{"spans":[{}]}]}]}`,
	}
	for _, payload := range aliases {
		require.NoError(t, validateJSON([]byte(payload), defaultLimits), payload)
	}

	limits := defaultLimits
	limits.maxSpans = 1
	require.NoError(t, validateJSON([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{}]}]}]}`), limits))
	require.ErrorIs(t, validateJSON([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{},{}]}]}]}`), limits), errMaxSpans)
	require.ErrorIs(t, validateJSON([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[null,null]}]}]}`), limits), errMaxSpans)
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
	require.NoError(t, validateJSON([]byte(payload), defaultLimits))
}

func TestValidateJSONCountsEveryAllocation(t *testing.T) {
	t.Run("duplicate AnyValue oneofs", func(t *testing.T) {
		payload := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"attributes":[{"value":{"boolValue":true,"bool_value":false,"intValue":"1"}}]}]}]}]}`
		limits := defaultLimits
		limits.maxNodes = 8
		require.ErrorIs(t, validateJSON([]byte(payload), limits), errMaxNodes)
	})

	t.Run("EntityRef repeated strings", func(t *testing.T) {
		payload := `{"resourceSpans":[{"resource":{"entityRefs":[{"idKeys":["",""],"description_keys":[""]}]}}]}`
		limits := defaultLimits
		limits.maxNodes = 5
		require.ErrorIs(t, validateJSON([]byte(payload), limits), errMaxNodes)
	})
}

func TestValidateJSONDepth(t *testing.T) {
	known := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"attributes":[{"value":{"arrayValue":{"values":[{"boolValue":true}]}}}]}]}]}]}`
	limits := defaultLimits
	limits.maxDepth = 8
	require.NoError(t, validateJSON([]byte(known), limits))
	limits.maxDepth = 7
	require.ErrorIs(t, validateJSON([]byte(known), limits), errMaxDepth)

	limits = defaultLimits
	limits.maxDepth = 3
	require.NoError(t, validateJSON([]byte(`{"unknown":{"nested":{}}}`), limits))
	limits.maxDepth = 2
	require.ErrorIs(t, validateJSON([]byte(`{"unknown":{"nested":{}}}`), limits), errMaxDepth)
}

func TestValidateJSONMalformed(t *testing.T) {
	tests := []string{
		``,
		`{`,
		`[]`,
		`{} {}`,
		`{} x`,
		`{"resourceSpans":{}}`,
		`{"resourceSpans":[1]}`,
		`{"unknown":]}`,
	}
	for index, payload := range tests {
		t.Run(fmt.Sprintf("case_%d", index), func(t *testing.T) {
			require.Error(t, validateJSON([]byte(payload), defaultLimits))
		})
	}
}

func TestValidateJSONEdgeBranches(t *testing.T) {
	t.Run("invalid limits", func(t *testing.T) {
		limits := defaultLimits
		limits.maxDepth = 0
		require.Error(t, validateJSON(nil, limits))
	})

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

	t.Run("nested oneof wrapper exceeds total", func(t *testing.T) {
		payload := []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"attributes":[{"value":{"arrayValue":null}}]}]}]}]}`)
		limits := defaultLimits
		limits.maxNodes = 6
		require.ErrorIs(t, validateJSON(payload, limits), errMaxNodes)
	})

	t.Run("allocation array variants", func(t *testing.T) {
		limits := defaultLimits
		allocationBudget := &jsonBudget{budget: budget{limits: limits}}

		decoder := json.NewDecoder(strings.NewReader(``))
		require.Error(t, walkJSONAllocationArray(decoder, allocationBudget, 1))
		decoder = json.NewDecoder(strings.NewReader(`null`))
		require.NoError(t, walkJSONAllocationArray(decoder, allocationBudget, 1))
		decoder = json.NewDecoder(strings.NewReader(`{}`))
		require.Error(t, walkJSONAllocationArray(decoder, allocationBudget, 1))
		decoder = json.NewDecoder(strings.NewReader(`[`))
		require.Error(t, walkJSONAllocationArray(decoder, allocationBudget, 1))

		limited := defaultLimits
		limited.maxNodes = 1
		limitedBudget := &jsonBudget{budget: budget{limits: limited, nodes: 1}}
		decoder = json.NewDecoder(strings.NewReader(`[""]`))
		require.ErrorIs(t, walkJSONAllocationArray(decoder, limitedBudget, 1), errMaxNodes)
	})

	t.Run("message array variants", func(t *testing.T) {
		budget := &jsonBudget{budget: budget{limits: defaultLimits}}
		decoder := json.NewDecoder(strings.NewReader(``))
		require.Error(t, walkJSONArray(decoder, messageSpan, budget, 1))
		decoder = json.NewDecoder(strings.NewReader(`null`))
		require.NoError(t, walkJSONArray(decoder, messageSpan, budget, 1))
		decoder = json.NewDecoder(strings.NewReader(`{}`))
		require.Error(t, walkJSONArray(decoder, messageSpan, budget, 1))
		decoder = json.NewDecoder(strings.NewReader(`[`))
		require.Error(t, walkJSONArray(decoder, messageSpan, budget, 1))
	})

	t.Run("skip invalid delimiter", func(t *testing.T) {
		budget := &jsonBudget{budget: budget{limits: defaultLimits}}
		require.Error(t, skipJSONValue(json.NewDecoder(strings.NewReader(`}`)), budget, 1))
	})

	t.Run("skipped depth ignores delimiters inside strings", func(t *testing.T) {
		limits := defaultLimits
		limits.maxDepth = 3
		require.NoError(t, validateJSON([]byte(`{"unknown":["[[[{{{\"\\",{"k":"]]]}}}"}]}`), limits))
		require.ErrorIs(t, validateJSON([]byte(`{"unknown":["\\",[[]]]}`), limits), errMaxDepth)
	})

	t.Run("allocation classification fallback", func(t *testing.T) {
		require.False(t, jsonAllocation(messageSpan, "boolValue"))
		require.False(t, jsonAllocation(messageAnyValue, "unknown"))
	})
}

func TestValidateLimits(t *testing.T) {
	fields := []func(*limits){
		func(value *limits) { value.maxNodes = 0 },
		func(value *limits) { value.maxResourceSpans = 0 },
		func(value *limits) { value.maxScopeSpans = 0 },
		func(value *limits) { value.maxSpans = 0 },
		func(value *limits) { value.maxEvents = 0 },
		func(value *limits) { value.maxLinks = 0 },
		func(value *limits) { value.maxDepth = 0 },
	}
	for index, adjust := range fields {
		t.Run(fmt.Sprintf("case_%d", index), func(t *testing.T) {
			limits := defaultLimits
			adjust(&limits)
			require.Error(t, validateLimits(limits))
		})
	}
}

func TestNew(t *testing.T) {
	guard, err := New(HTTPConfig{})
	require.NoError(t, err)
	require.Equal(t, defaultTracesURL, guard.tracesURLPath)
	require.Equal(t, defaultMaxRequestBodySize, guard.maxRequestBodySize)
	guard, err = New(HTTPConfig{TracesURLPath: "/custom/traces", MaxRequestBodySize: 10})
	require.NoError(t, err)
	require.Equal(t, "/custom/traces", guard.tracesURLPath)
	require.Equal(t, int64(10), guard.maxRequestBodySize)

	invalid := defaultLimits
	invalid.maxSpans = 0
	_, err = newGuard(HTTPConfig{}, invalid)
	require.Error(t, err)
	require.Equal(t, "jaeger_otlp_trace_guard", ID.String())
	require.Equal(t, 2_000_000, DefaultMaxNodes)
}

func bytesField(number protowire.Number, value []byte) []byte {
	result := protowire.AppendTag(nil, number, protowire.BytesType)
	return protowire.AppendBytes(result, value)
}

func appendVarintField(destination []byte, number protowire.Number, value uint64) []byte {
	destination = protowire.AppendTag(destination, number, protowire.VarintType)
	return protowire.AppendVarint(destination, value)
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
	f.Fuzz(func(_ *testing.T, payload []byte) {
		_ = validateProtobuf(payload, defaultLimits)
	})
}

func FuzzValidateJSON(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{}]}]}]}`))
	f.Add([]byte(`{"unknown":[[[null]]]}`))
	f.Fuzz(func(_ *testing.T, payload []byte) {
		_ = validateJSON(payload, defaultLimits)
	})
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

func TestJSONErrorsDescribeTokensWithoutValues(t *testing.T) {
	tests := []struct {
		token    json.Token
		expected string
	}{
		{token: json.Delim('{'), expected: "start of object"},
		{token: json.Delim('}'), expected: "end of object"},
		{token: json.Delim('['), expected: "start of array"},
		{token: json.Delim(']'), expected: "end of array"},
		{token: json.Delim(':'), expected: "delimiter"},
		{token: "secret", expected: "string"},
		{token: json.Number("12"), expected: "number"},
		{token: 1.5, expected: "number"},
		{token: true, expected: "boolean"},
		{token: nil, expected: "null"},
		{token: struct{}{}, expected: "token"},
	}
	for _, test := range tests {
		require.Equal(t, test.expected, jsonTokenKind(test.token))
	}

	err := unexpectedJSONToken("secret", "message object")
	require.ErrorIs(t, err, errMalformedJSON)
	require.EqualError(t, err, "malformed OTLP JSON payload: unexpected string, expected message object")

	require.EqualError(t, malformedJSON(&json.SyntaxError{Offset: 7}), "malformed OTLP JSON payload: syntax error at offset 7")
	require.EqualError(t, malformedJSON(io.ErrUnexpectedEOF), "malformed OTLP JSON payload: unexpected end of input")
	require.EqualError(t, malformedJSON(errors.New("value \"secret\"")), "malformed OTLP JSON payload: invalid JSON")
}

// pdata decodes every occurrence of a non-repeated field, so each occurrence
// after the first in one message counts as a node.
func TestValidateProtobufCountsRepeatedSingularFields(t *testing.T) {
	name := protowire.AppendBytes(protowire.AppendTag(nil, 5, protowire.BytesType), []byte("checkout"))
	status := bytesField(15, nil)
	tests := []struct {
		name    string
		payload []byte
		// nodes is the request, ResourceSpans, ScopeSpans and Span plus one
		// for each repeated singular field occurrence.
		nodes int
	}{
		{name: "name once", payload: requestWithSpan(name), nodes: 4},
		{name: "name three times", payload: requestWithSpan(bytes.Repeat(name, 3)), nodes: 6},
		{name: "status twice", payload: requestWithSpan(append(status, status...)), nodes: 5},
		{name: "one name in each of two spans", payload: bytesField(1, bytesField(2, append(bytesField(2, name), bytesField(2, name)...))), nodes: 5},
		{name: "unknown field twice", payload: requestWithSpan(append(bytesField(100, nil), bytesField(100, nil)...)), nodes: 4},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := defaultLimits
			limits.maxNodes = test.nodes
			require.NoError(t, validateProtobuf(test.payload, limits))
			limits.maxNodes = test.nodes - 1
			require.ErrorIs(t, validateProtobuf(test.payload, limits), errMaxNodes)
		})
	}
}

func TestValidateJSONCountsRepeatedSingularFields(t *testing.T) {
	span := func(fields string) string {
		return `{"resourceSpans":[{"scopeSpans":[{"spans":[` + fields + `]}]}]}`
	}
	tests := []struct {
		name    string
		payload string
		nodes   int
	}{
		{name: "name once", payload: span(`{"name":"checkout"}`), nodes: 4},
		{name: "name three times", payload: span(`{"name":"checkout","name":"checkout","name":"checkout"}`), nodes: 6},
		{name: "field and its alias", payload: span(`{"traceState":"a","trace_state":"b"}`), nodes: 5},
		{name: "status twice", payload: span(`{"status":{},"status":{}}`), nodes: 5},
		{name: "one name in each of two spans", payload: span(`{"name":"checkout"},{"name":"checkout"}`), nodes: 5},
		// pdata allocates the name of each unknown field it skips.
		{name: "unknown field twice", payload: span(`{"other":1,"other":1}`), nodes: 6},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := defaultLimits
			limits.maxNodes = test.nodes
			require.NoError(t, validateJSON([]byte(test.payload), limits))
			limits.maxNodes = test.nodes - 1
			require.ErrorIs(t, validateJSON([]byte(test.payload), limits), errMaxNodes)
		})
	}
}

func TestFieldSetIgnoresUntrackedFields(t *testing.T) {
	for _, field := range singularFields {
		require.LessOrEqual(t, field.number, protowire.Number(maxSingularFieldNumber))
	}
	var seen fieldSet
	require.False(t, seen.observe(messageSpan, 5))
	require.True(t, seen.observe(messageSpan, 5))
	require.False(t, seen.observe(messageSpan, 9), "repeated field")
	require.False(t, seen.observe(messageSpan, 9), "repeated field")
	require.False(t, seen.observe(messageSpan, maxSingularFieldNumber+1))
	require.False(t, seen.observe(messageAnyValue, 1), "oneof field")
	known, repeated := seen.observeJSON(messageSpan, "unknown")
	require.False(t, known)
	require.False(t, repeated)
}

// pdata reads the name of every repeated field occurrence, even when the
// array is empty and adds no elements, so each occurrence after the first in
// one message counts as a node.
func TestValidateJSONCountsRepeatedRepeatedFields(t *testing.T) {
	span := func(fields string) string {
		return `{"resourceSpans":[{"scopeSpans":[{"spans":[` + fields + `]}]}]}`
	}
	tests := []struct {
		name    string
		payload string
		nodes   int
	}{
		{name: "links once", payload: span(`{"links":[]}`), nodes: 4},
		{name: "links three times", payload: span(`{"links":[],"links":[],"links":[]}`), nodes: 6},
		{name: "links with elements", payload: span(`{"links":[{}],"links":[{}]}`), nodes: 7},
		{name: "events twice and attributes twice", payload: span(`{"events":[],"attributes":[],"events":[],"attributes":[]}`), nodes: 6},
		{name: "one links in each of two spans", payload: span(`{"links":[]},{"links":[]}`), nodes: 5},
		{
			name:    "field and its alias",
			payload: `{"resourceSpans":[{"scopeSpans":[]}],"resource_spans":[]}`,
			nodes:   3,
		},
		{
			name:    "deprecated scope spans and its alias",
			payload: `{"resourceSpans":[{"scopeSpans":[],"deprecatedScopeSpans":[],"deprecated_scope_spans":[]}]}`,
			nodes:   3,
		},
		{
			name:    "scope spans and deprecated scope spans are different fields",
			payload: `{"resourceSpans":[{"scopeSpans":[],"deprecatedScopeSpans":[]}]}`,
			nodes:   2,
		},
		{
			name:    "EntityRef repeated strings by alias",
			payload: `{"resourceSpans":[{"resource":{"entityRefs":[{"idKeys":[],"id_keys":[],"descriptionKeys":[""]}]}}]}`,
			nodes:   5,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limits := defaultLimits
			limits.maxNodes = test.nodes
			require.NoError(t, validateJSON([]byte(test.payload), limits))
			limits.maxNodes = test.nodes - 1
			require.ErrorIs(t, validateJSON([]byte(test.payload), limits), errMaxNodes)
		})
	}
}

// Copilot's example: a span with 1,999,996 empty attributes and 1,000,000
// occurrences of "links":[] fits within the default limits unless the repeated
// "links" names are counted.
func TestValidateJSONRejectsReviewerEmptyRepeatedFieldPayload(t *testing.T) {
	attributes := strings.Repeat("{},", 1_999_996)
	attributes = attributes[:len(attributes)-1]
	links := strings.Repeat(`"links":[],`, 1_000_000)
	payload := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"attributes":[` + attributes + `],` + links + `"name":"x"}]}]}]}`
	require.Less(t, len(payload), int(defaultMaxRequestBodySize))
	require.ErrorIs(t, validateJSON([]byte(payload), defaultLimits), errMaxNodes)
}
