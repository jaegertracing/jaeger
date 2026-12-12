// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package telemetryfactory

import (
	"context"

	"go.opentelemetry.io/collector/component"
	coltelemetry "go.opentelemetry.io/collector/service/telemetry"
	"go.opentelemetry.io/collector/service/telemetry/otelconftelemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	nooptrace "go.opentelemetry.io/otel/trace/noop"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/internal/jtracer"
)

// tracedComponents is the allowlist of component types that receive the real
// TracerProvider. It holds types and not IDs, so that a named extension such as
// jaeger_storage/a is traced like the unnamed one. All other components
// (receivers, processors, exporters,
// connectors, and extensions of other types) get a noop tracer, preventing recursive
// self-tracing loops when Jaeger's OTLP receiver is the export destination. Those
// components cannot be trusted with a real tracer selectively, because most of them
// come from the collector's own ecosystem and have nowhere to opt out.
//
// The listed extensions are Jaeger's own, and they serve queries, so they are given
// the real tracer and opt out where they write: tracing a span write would itself
// produce spans to write, so a write path passes a noop provider explicitly, as
// internal/storage/v2/grpc does for its writer connection.
var tracedComponents = map[component.Type]struct{}{
	jaegerquery.ID.Type():   {},
	jaegerstorage.ID.Type(): {},
}

var componentIDKey = attribute.Key("otelcol.component.id")

// filteringTracerProvider wraps a real trace.TracerProvider and returns a noop
// tracer for all components not in the tracedComponents allowlist.
//
// It embeds embedded.TracerProvider to satisfy the unexported marker method
// required by coltelemetry.TracerProvider (same pattern as the collector's own
// noopNoContextTracerProvider).
type filteringTracerProvider struct {
	embedded.TracerProvider
	real   trace.TracerProvider
	noop   trace.TracerProvider
	closer func(context.Context) error
}

var _ coltelemetry.TracerProvider = (*filteringTracerProvider)(nil)

// Tracer implements trace.TracerProvider. It inspects the otelcol.component.id
// instrumentation attribute injected by the collector framework and routes to
// the real provider only for allowlisted components.
func (f *filteringTracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	cfg := trace.NewTracerConfig(opts...)
	attrs := cfg.InstrumentationAttributes()
	idAttr, _ := attrs.Value(componentIDKey)
	var id component.ID
	if err := id.UnmarshalText([]byte(idAttr.AsString())); err != nil {
		return f.noop.Tracer(name, opts...)
	}
	if _, ok := tracedComponents[id.Type()]; ok {
		return f.real.Tracer(name, opts...)
	}
	return f.noop.Tracer(name, opts...)
}

// Shutdown flushes and shuts down the underlying real TracerProvider and any
// associated background goroutines (e.g. the jaeger_remote sampler poller).
func (f *filteringTracerProvider) Shutdown(ctx context.Context) error {
	if f.closer != nil {
		return f.closer(ctx)
	}
	return nil
}

// WrapFactory returns a telemetry.Factory that delegates everything to the given
// factory except CreateTracerProvider, which is replaced with Jaeger's filtering
// implementation. Use it in place of otelconftelemetry.NewFactory() in components.go.
func WrapFactory(delegate coltelemetry.Factory) coltelemetry.Factory {
	return coltelemetry.NewFactory(
		delegate.CreateDefaultConfig,
		coltelemetry.WithCreateResource(delegate.CreateResource),
		coltelemetry.WithCreateLogger(delegate.CreateLogger),
		coltelemetry.WithCreateMeterProvider(delegate.CreateMeterProvider),
		coltelemetry.WithCreateTracerProvider(createTracerProvider),
	)
}

// NewFactory returns the Jaeger telemetry factory (wrapping the default otelconf factory).
func NewFactory() coltelemetry.Factory {
	return WrapFactory(otelconftelemetry.NewFactory())
}

// createTracerProvider is the CreateTracerProviderFunc used by WrapFactory.
// It creates one real trace.TracerProvider via jtracer and wraps it in a
// filteringTracerProvider so only allowlisted components see real traces.
func createTracerProvider(ctx context.Context, _ coltelemetry.TracerSettings, _ component.Config) (coltelemetry.TracerProvider, error) {
	realTP, closer, err := jtracer.NewProvider(ctx, "jaeger")
	if err != nil {
		return nil, err
	}
	return &filteringTracerProvider{
		real:   realTP,
		noop:   nooptrace.NewTracerProvider(),
		closer: closer,
	}, nil
}
