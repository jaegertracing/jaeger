// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package gogocodec

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestCodecMarshallAndUnmarshall_jaeger_type(t *testing.T) {
	c := newCodec()
	s1 := &model.Span{OperationName: "foo", TraceID: model.NewTraceID(1, 2)}
	data, err := c.Marshal(s1)
	require.NoError(t, err)

	s2 := &model.Span{}
	err = c.Unmarshal(data, s2)
	require.NoError(t, err)
	assert.Equal(t, s1, s2)
}

func TestCodecMarshallAndUnmarshall_post_spans_request(t *testing.T) {
	c := newCodec()
	req1 := &api_v2.PostSpansRequest{
		Batch: model.Batch{
			Spans: []*model.Span{{OperationName: "foo"}},
		},
	}
	data, err := c.Marshal(req1)
	require.NoError(t, err)

	req2 := &api_v2.PostSpansRequest{}
	err = c.Unmarshal(data, req2)
	require.NoError(t, err)
	assert.Equal(t, req1, req2)
}

func TestCodecMarshallAndUnmarshall_no_jaeger_type(t *testing.T) {
	c := newCodec()
	msg1 := &timestamppb.Timestamp{Seconds: 42, Nanos: 24}
	data, err := c.Marshal(msg1)
	require.NoError(t, err)

	msg2 := &timestamppb.Timestamp{}
	err = c.Unmarshal(data, msg2)
	require.NoError(t, err)

	// Marshal function initializes some internal fields in msg1, like sizeCache.
	// To ensure the final assert.Equal, do a dummy marshal call on msg2.
	_, err = c.Marshal(msg2)
	require.NoError(t, err)

	assert.Equal(t, msg1, msg2)
}

func TestWireCompatibility(t *testing.T) {
	c := newCodec()
	s1 := &model.Span{OperationName: "foo", TraceID: model.NewTraceID(1, 2)}
	data, err := c.Marshal(s1)
	require.NoError(t, err)

	var goprotoMessage emptypb.Empty
	err = proto.Unmarshal(data.Materialize(), &goprotoMessage)
	require.NoError(t, err)

	data2, err := proto.Marshal(&goprotoMessage)
	require.NoError(t, err)

	s2 := &model.Span{}
	err = c.Unmarshal(mem.BufferSlice{mem.SliceBuffer(data2)}, s2)
	require.NoError(t, err)
	assert.Equal(t, s1, s2)
}

func TestUseGogo(t *testing.T) {
	assert.False(t, useGogo(nil))

	assert.True(t, useGogo(reflect.TypeFor[model.Span]()))
}

func TestValidatePostSpansRequestSpanLimit(t *testing.T) {
	atLimit := postSpansRequestWire(repeatedBytesField(1, nil, maxPostSpansRequestSpans))
	require.NoError(t, validatePostSpansRequest(atLimit))

	overLimit := postSpansRequestWire(repeatedBytesField(1, nil, maxPostSpansRequestSpans+1))
	require.ErrorIs(t, validatePostSpansRequest(overLimit), errPostSpansRequestTooLarge)
}

func TestValidatePostSpansRequestElementLimit(t *testing.T) {
	atLimitSpan := repeatedBytesField(12, nil, maxPostSpansRequestElements-1)
	require.NoError(t, validatePostSpansRequest(postSpansRequestWire(bytesField(1, atLimitSpan))))

	overLimitSpan := repeatedBytesField(12, nil, maxPostSpansRequestElements)
	require.ErrorIs(
		t,
		validatePostSpansRequest(postSpansRequestWire(bytesField(1, overLimitSpan))),
		errPostSpansRequestTooLarge,
	)
}

func TestValidatePostSpansRequestNestedElementLimits(t *testing.T) {
	tests := []struct {
		name         string
		span         []byte
		elementLimit int
	}{
		{name: "references", span: repeatedBytesField(4, nil, 2), elementLimit: 2},
		{name: "tags", span: repeatedBytesField(8, nil, 2), elementLimit: 2},
		{name: "logs", span: repeatedBytesField(9, nil, 2), elementLimit: 2},
		{name: "log fields", span: bytesField(9, repeatedBytesField(2, nil, 2)), elementLimit: 3},
		{name: "process tags", span: bytesField(10, repeatedBytesField(2, nil, 2)), elementLimit: 3},
		{name: "warnings", span: repeatedBytesField(12, nil, 2), elementLimit: 2},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := postSpansRequestWire(bytesField(1, test.span))
			err := validatePostSpansRequestWithLimits(request, 10, test.elementLimit)
			require.ErrorIs(t, err, errPostSpansRequestTooLarge)
		})
	}
}

func TestValidatePostSpansRequestBatchProcessTags(t *testing.T) {
	batch := bytesField(2, repeatedBytesField(2, nil, 2))
	err := validatePostSpansRequestWithLimits(postSpansRequestWire(batch), 10, 2)
	require.ErrorIs(t, err, errPostSpansRequestTooLarge)
}

func TestValidatePostSpansRequestObjectLimits(t *testing.T) {
	t.Run("batch process", func(t *testing.T) {
		err := validatePostSpansRequestWithLimits(postSpansRequestWire(bytesField(2, nil)), 10, 0)
		require.ErrorIs(t, err, errPostSpansRequestTooLarge)
	})

	t.Run("span process", func(t *testing.T) {
		span := bytesField(10, nil)
		err := validatePostSpansRequestWithLimits(postSpansRequestWire(bytesField(1, span)), 10, 1)
		require.ErrorIs(t, err, errPostSpansRequestTooLarge)
	})
}

func TestValidatePostSpansRequestAggregatesDuplicateBatches(t *testing.T) {
	batch := bytesField(1, nil)
	request := append(postSpansRequestWire(batch), postSpansRequestWire(batch)...)
	require.ErrorIs(t, validatePostSpansRequestWithLimits(request, 1, 10), errPostSpansRequestTooLarge)
}

func TestValidatePostSpansRequestMalformedWire(t *testing.T) {
	tests := []struct {
		name string
		wire []byte
	}{
		{name: "truncated tag", wire: []byte{0x80}},
		{name: "truncated request", wire: []byte{0x0a, 0x01}},
		{name: "truncated span", wire: postSpansRequestWire([]byte{0x0a, 0x01})},
		{name: "unterminated group", wire: protowire.AppendTag(nil, 99, protowire.StartGroupType)},
		{
			name: "truncated group tag",
			wire: append(protowire.AppendTag(nil, 99, protowire.StartGroupType), 0x80),
		},
		{
			name: "reserved group wire type",
			wire: protowire.AppendTag(
				protowire.AppendTag(nil, 99, protowire.StartGroupType),
				98,
				protowire.Type(6),
			),
		},
		{
			name: "mismatched end group",
			wire: protowire.AppendTag(
				protowire.AppendTag(nil, 99, protowire.StartGroupType),
				98,
				protowire.EndGroupType,
			),
		},
		{name: "unexpected end group", wire: protowire.AppendTag(nil, 99, protowire.EndGroupType)},
		{name: "reserved wire type", wire: protowire.AppendTag(nil, 99, protowire.Type(6))},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Error(t, validatePostSpansRequest(test.wire))
		})
	}
}

func TestValidatePostSpansRequestAllowsUnknownGroups(t *testing.T) {
	group := protowire.AppendTag(nil, 99, protowire.StartGroupType)
	group = protowire.AppendVarint(protowire.AppendTag(group, 1, protowire.VarintType), 42)
	group = protowire.AppendTag(group, 100, protowire.StartGroupType)
	group = protowire.AppendTag(group, 100, protowire.EndGroupType)
	group = protowire.AppendTag(group, 99, protowire.EndGroupType)

	req := &api_v2.PostSpansRequest{}
	err := newCodec().Unmarshal(mem.BufferSlice{mem.SliceBuffer(group)}, req)
	require.NoError(t, err)
}

func TestValidatePostSpansRequestIgnoresNonAllocatingFields(t *testing.T) {
	unknownBytes := bytesField(99, nil)
	unknownScalar := protowire.AppendVarint(
		protowire.AppendTag(nil, 98, protowire.VarintType),
		42,
	)
	unknownFields := append(unknownBytes, unknownScalar...)

	log := unknownFields
	process := unknownFields
	span := append([]byte{}, unknownFields...)
	span = append(span, bytesField(9, log)...)
	span = append(span, bytesField(10, process)...)
	span = append(span, bytesField(10, process)...)

	batch := append([]byte{}, unknownFields...)
	batch = append(batch, bytesField(1, span)...)
	batch = append(batch, bytesField(2, process)...)
	batch = append(batch, bytesField(2, process)...)

	request := append([]byte{}, unknownFields...)
	request = append(request, postSpansRequestWire(batch)...)
	require.NoError(t, validatePostSpansRequestWithLimits(request, 10, 10))
}

func TestCodecPostSpansSpanLimitBoundary(t *testing.T) {
	spanWithProcess := bytesField(10, nil)

	t.Run("at limit", func(t *testing.T) {
		wire := postSpansRequestWire(repeatedBytesField(1, spanWithProcess, maxPostSpansRequestSpans))
		req := &api_v2.PostSpansRequest{}
		require.NoError(t, newCodec().Unmarshal(mem.BufferSlice{mem.SliceBuffer(wire)}, req))
		require.Len(t, req.Batch.Spans, maxPostSpansRequestSpans)
	})

	t.Run("over limit", func(t *testing.T) {
		wire := postSpansRequestWire(repeatedBytesField(1, spanWithProcess, maxPostSpansRequestSpans+1))
		req := &api_v2.PostSpansRequest{}
		err := newCodec().Unmarshal(mem.BufferSlice{mem.SliceBuffer(wire)}, req)
		require.ErrorIs(t, err, errPostSpansRequestTooLarge)
		require.Empty(t, req.Batch.Spans)
	})
}

func TestCodecPostSpansLimitsFollowFeatureGate(t *testing.T) {
	wire := postSpansRequestWire(repeatedBytesField(1, nil, maxPostSpansRequestSpans+1))

	t.Run("enabled", func(t *testing.T) {
		testutils.SetFeatureGate(t, boundPostSpansDecodingGate, true)
		req := &api_v2.PostSpansRequest{}
		err := newCodec().Unmarshal(mem.BufferSlice{mem.SliceBuffer(wire)}, req)
		require.ErrorIs(t, err, errPostSpansRequestTooLarge)
		require.Empty(t, req.Batch.Spans)
	})

	t.Run("disabled", func(t *testing.T) {
		testutils.SetFeatureGate(t, boundPostSpansDecodingGate, false)
		req := &api_v2.PostSpansRequest{}
		err := newCodec().Unmarshal(mem.BufferSlice{mem.SliceBuffer(wire)}, req)
		require.NoError(t, err)
		require.Len(t, req.Batch.Spans, maxPostSpansRequestSpans+1)
	})
}

func TestCodecAcceptsRealisticMaxSpanBatchWithinDefaultMessageSize(t *testing.T) {
	newSpan := func(i int) *model.Span {
		id := uint64(i + 1)
		span := &model.Span{
			TraceID:       model.NewTraceID(id, id),
			SpanID:        model.NewSpanID(id),
			OperationName: "GET /api/orders",
			References:    []model.SpanRef{model.NewChildOfRef(model.NewTraceID(id, id), model.NewSpanID(id+1))},
		}
		for j := range 10 {
			span.Tags = append(span.Tags, model.String(fmt.Sprintf("tag.%d", j), "value"))
		}
		for range 2 {
			span.Logs = append(span.Logs, model.Log{Fields: []model.KeyValue{
				model.String("event", "retry"),
				model.Int64("attempt", 2),
				model.String("message", "upstream timeout"),
			}})
		}
		return span
	}

	req := &api_v2.PostSpansRequest{Batch: model.Batch{
		Process: model.NewProcess("orders", []model.KeyValue{
			model.String("hostname", "orders-1"),
			model.String("ip", "10.0.0.1"),
		}),
	}}
	for i := range maxPostSpansRequestSpans {
		req.Batch.Spans = append(req.Batch.Spans, newSpan(i))
	}
	// 1 span + 1 reference + 10 tags + 2 logs + 6 log fields = 20 elements per span.

	c := newCodec()
	data, err := c.Marshal(req)
	require.NoError(t, err)
	require.LessOrEqual(t, data.Len(), defaultMaxRecvMsgSize)

	decoded := &api_v2.PostSpansRequest{}
	require.NoError(t, c.Unmarshal(data, decoded))
	require.Len(t, decoded.Batch.Spans, maxPostSpansRequestSpans)
}

// defaultMaxRecvMsgSize is the default gRPC server max receive message size.
const defaultMaxRecvMsgSize = 4 * 1024 * 1024

func postSpansRequestWire(batch []byte) []byte {
	return bytesField(1, batch)
}

func repeatedBytesField(field protowire.Number, value []byte, count int) []byte {
	return bytes.Repeat(bytesField(field, value), count)
}

func bytesField(field protowire.Number, value []byte) []byte {
	wire := protowire.AppendTag(nil, field, protowire.BytesType)
	return protowire.AppendBytes(wire, value)
}

func BenchmarkCodecUnmarshal25Spans(b *testing.B) {
	const fileName = "../../internal/converter/thrift/jaeger/fixtures/domain_01.json"
	jsonFile, err := os.Open(fileName)
	require.NoError(b, err, "Failed to open json fixture file %s", fileName)
	var trace model.Trace
	require.NoError(b, jsonpb.Unmarshal(jsonFile, &trace), fileName)
	require.NotEmpty(b, trace.Spans)
	spans := make([]*model.Span, 25)
	for i := range spans {
		spans[i] = trace.Spans[0]
	}
	trace.Spans = spans
	c := newCodec()
	wireData, err := c.Marshal(&trace)
	require.NoError(b, err)

	for b.Loop() {
		var trace model.Trace
		err := c.Unmarshal(wireData, &trace)
		require.NoError(b, err)
	}
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
