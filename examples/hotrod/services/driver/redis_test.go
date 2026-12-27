// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/examples/hotrod/pkg/log"
)

func TestRedisSpansAreServerSpans(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	redis := &Redis{
		tracer: tracerProvider.Tracer("test"),
		logger: log.NewFactory(zap.NewNop()),
	}

	redis.FindDriverIDs(context.Background(), "728,326")
	// The error simulator fails the first call, and the span ends either way.
	_, _ = redis.GetDriver(context.Background(), "T712345C")

	spans := recorder.Ended()
	require.Len(t, spans, 2)
	for _, span := range spans {
		assert.Equal(t, trace.SpanKindServer, span.SpanKind(), span.Name())
	}
}
