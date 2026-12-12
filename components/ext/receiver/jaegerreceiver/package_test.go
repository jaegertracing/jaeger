// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerreceiver_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/encoding"
	grpcproto "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestFactoryRegistersLimitedGogoCodec(t *testing.T) {
	const spansBeyondLimit = 10_001

	span := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), nil)
	batch := bytes.Repeat(span, spansBeyondLimit)
	wire := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), batch)

	req := &api_v2.PostSpansRequest{}
	err := encoding.GetCodecV2(grpcproto.Name).Unmarshal(mem.BufferSlice{mem.SliceBuffer(wire)}, req)
	require.ErrorContains(t, err, "safe decoding limits")
	require.Empty(t, req.Batch.Spans)
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
