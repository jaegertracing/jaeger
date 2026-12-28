// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// Package traceguard enforces structural limits on OTLP trace requests before
// they are unmarshaled.
package traceguard

import (
	"context"
	"fmt"
	"net/http"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/extension/extensionmiddleware"
	"go.opentelemetry.io/collector/featuregate"
)

// FeatureGate controls whether the OTLP receiver and the remote-storage server
// install the guard.
var FeatureGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.otlp.boundTraceRequests",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled (the default), an OTLP trace request is rejected before it is decoded "+
			"if it has more than 100,000 resource spans, 100,000 scope spans, 300,000 spans, "+
			"400,000 span events, 400,000 span links, or 2,000,000 elements in total, "+
			"including attributes and the values of arrays, or if the encoding of an attribute "+
			"nests more than 100 messages (32 maps or 49 arrays). Disabling the gate removes these "+
			"limits, except the one on nesting in protobuf, which the decoder enforces too.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10451"),
)

const (
	// DefaultMaxElements is the maximum number of elements in one request. Every
	// element of a repeated field is one, such as a span, an attribute or a value
	// in an array. A field that pdata can allocate for although it adds no element
	// also counts as one: a further occurrence of a field that is not repeated
	// and, in JSON, an unknown field or a further occurrence of a repeated one.
	DefaultMaxElements = 2_000_000

	DefaultMaxResourceSpans = 100_000
	DefaultMaxScopeSpans    = 100_000
	DefaultMaxSpans         = 300_000
	DefaultMaxEvents        = 400_000
	DefaultMaxLinks         = 400_000

	// DefaultMaxDepth is the limit that pdata has for the nesting of messages in
	// an attribute in protobuf. A lower one would refuse a whole batch for one
	// attribute that pdata decodes. pdata has no such limit for JSON, so a higher
	// one would accept a JSON request that the next service cannot decode when it
	// is forwarded in protobuf.
	DefaultMaxDepth = 100

	defaultTracesURL = "/v1/traces"
)

// ID is the component ID under which the guard is exposed to Collector server
// middleware configuration.
var ID = component.MustNewID("jaeger_otlp_trace_guard")

type limits struct {
	maxElements      int
	maxResourceSpans int
	maxScopeSpans    int
	maxSpans         int
	maxEvents        int
	maxLinks         int
	maxDepth         int
}

var defaultLimits = limits{
	maxElements:      DefaultMaxElements,
	maxResourceSpans: DefaultMaxResourceSpans,
	maxScopeSpans:    DefaultMaxScopeSpans,
	maxSpans:         DefaultMaxSpans,
	maxEvents:        DefaultMaxEvents,
	maxLinks:         DefaultMaxLinks,
	maxDepth:         DefaultMaxDepth,
}

// Guard supplies pre-unmarshal HTTP and gRPC checks for OTLP trace requests.
type Guard struct {
	limits        limits
	tracesURLPath string
	tracesMux     *http.ServeMux
}

var (
	_ component.Component            = (*Guard)(nil)
	_ extensionmiddleware.HTTPServer = (*Guard)(nil)
	_ extensionmiddleware.GRPCServer = (*Guard)(nil)
)

// HTTPConfig describes the OTLP/HTTP server that the guard is installed on.
type HTTPConfig struct {
	// TracesURLPath is the receiver's traces route. Empty selects the OTLP
	// default, /v1/traces.
	TracesURLPath string
	// OtherURLPaths are the receiver's other enabled HTTP routes. A request is
	// guarded only when the traces route is the one the receiver's mux would
	// select for it.
	OtherURLPaths []string
}

// New creates a guard for the given OTLP/HTTP server configuration. It returns
// an error if a route is not a valid http.ServeMux pattern or two routes
// conflict.
func New(cfg HTTPConfig) (*Guard, error) {
	return newGuard(cfg, defaultLimits)
}

func newGuard(cfg HTTPConfig, limits limits) (*Guard, error) {
	tracesURLPath := cfg.TracesURLPath
	if tracesURLPath == "" {
		tracesURLPath = defaultTracesURL
	}

	tracesMux := http.NewServeMux()
	for _, path := range append([]string{tracesURLPath}, cfg.OtherURLPaths...) {
		if err := registerRoute(tracesMux, path); err != nil {
			return nil, err
		}
	}
	return &Guard{
		limits:        limits,
		tracesURLPath: tracesURLPath,
		tracesMux:     tracesMux,
	}, nil
}

// registerRoute adds pattern to mux, converting the panic that http.ServeMux
// raises for an invalid, conflicting or duplicate pattern into an error. The
// upstream receiver registers the same patterns and would panic during Start.
func registerRoute(mux *http.ServeMux, pattern string) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("invalid OTLP HTTP route %q: %v", pattern, recovered)
		}
	}()
	mux.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) {})
	return nil
}

// Start implements component.Component.
func (*Guard) Start(context.Context, component.Host) error {
	return nil
}

// Shutdown implements component.Component.
func (*Guard) Shutdown(context.Context) error {
	return nil
}
