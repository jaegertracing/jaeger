// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func newHandler() http.Handler {
	return traceResponseHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte{})
	}))
}

func TestTraceResponseHandler(t *testing.T) {
	handler := newHandler()

	exporter := tracetest.NewInMemoryExporter()
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exporter),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	tracer := tracerProvider.Tracer("test-tracer")
	ctx, span := tracer.Start(context.Background(), "test-span")
	defer span.End()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:8080", http.NoBody)
	require.NoError(t, err)

	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	traceResponse := w.Header().Get("traceresponse")
	parts := strings.Split(traceResponse, "-")
	require.Len(t, parts, 4)
}

func TestTraceResponseHandlerWithoutSpan(t *testing.T) {
	handler := newHandler()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost:8080", http.NoBody)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Empty(t, w.Header().Values("traceresponse"), "a request without a span must not get an empty traceresponse header")
}

func TestTraceResponseHandlerWithZeroSpanContext(t *testing.T) {
	handler := newHandler()

	ctx := trace.ContextWithSpanContext(context.Background(), trace.SpanContext{})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:8080", http.NoBody)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Empty(t, w.Header().Values("traceresponse"), "a request with a zero span context must not get an empty traceresponse header")
}
