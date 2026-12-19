// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerreceiver_test

import (
	"context"
	"net"
	"testing"
	"time"

	impl "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/jaegerreceiver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/components/ext/receiver/jaegerreceiver"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// TestReceiverPostSpansSpanLimit sends PostSpans over gRPC to a receiver built from the
// factory and checks that the span limit applies to the RPC.
func TestReceiverPostSpansSpanLimit(t *testing.T) {
	const maxSpans = 10_000

	sink := new(consumertest.TracesSink)
	client := startReceiver(t, sink)

	t.Run("at limit", func(t *testing.T) {
		sink.Reset()
		_, err := client.PostSpans(context.Background(), postSpansRequest(maxSpans))
		require.NoError(t, err)
		assert.Equal(t, maxSpans, sink.SpanCount())
	})

	t.Run("over limit", func(t *testing.T) {
		sink.Reset()
		_, err := client.PostSpans(context.Background(), postSpansRequest(maxSpans+1))
		require.Error(t, err)
		assert.Equal(t, codes.Internal, status.Code(err))
		assert.Contains(t, err.Error(), "safe decoding limits")
		assert.Zero(t, sink.SpanCount())
	})
}

func startReceiver(t *testing.T, sink *consumertest.TracesSink) api_v2.CollectorServiceClient {
	t.Helper()

	endpoint := freeLocalEndpoint(t)
	factory := jaegerreceiver.NewFactory()
	cfg, ok := factory.CreateDefaultConfig().(*impl.Config)
	require.True(t, ok)
	cfg.Protocols = impl.Protocols{
		GRPC: configoptional.Some(configgrpc.ServerConfig{
			NetAddr: confignet.AddrConfig{
				Endpoint:  endpoint,
				Transport: confignet.TransportTypeTCP,
			},
		}),
	}

	rcv, err := factory.CreateTraces(context.Background(), receivertest.NewNopSettings(factory.Type()), cfg, sink)
	require.NoError(t, err)
	require.NoError(t, rcv.Start(context.Background(), componenttest.NewNopHost()))
	t.Cleanup(func() { require.NoError(t, rcv.Shutdown(context.Background())) })

	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	client := api_v2.NewCollectorServiceClient(conn)
	require.Eventually(t, func() bool {
		_, err := client.PostSpans(context.Background(), postSpansRequest(1))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	return client
}

func freeLocalEndpoint(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	endpoint := ln.Addr().String()
	require.NoError(t, ln.Close())
	return endpoint
}

func postSpansRequest(spanCount int) *api_v2.PostSpansRequest {
	req := &api_v2.PostSpansRequest{Batch: model.Batch{
		Process: model.NewProcess("test-service", nil),
	}}
	for i := range spanCount {
		id := uint64(i + 1)
		req.Batch.Spans = append(req.Batch.Spans, &model.Span{
			TraceID:       model.NewTraceID(id, id),
			SpanID:        model.NewSpanID(id),
			OperationName: "op",
		})
	}
	return req
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
