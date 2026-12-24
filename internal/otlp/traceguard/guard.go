// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// Package traceguard enforces structural limits on OTLP trace requests before
// they are unmarshaled.
package traceguard

import (
	"context"
	"errors"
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
	featuregate.WithRegisterDescription("Rejects OTLP trace requests whose structure (span, event, link and attribute counts, nesting depth) exceeds fixed limits before they are unmarshaled."),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10451"),
)

const (
	// DefaultMaxNodes is the maximum number of allocation-bearing structural
	// nodes represented by one OTLP ExportTraceServiceRequest.
	DefaultMaxNodes = 2_000_000

	DefaultMaxResourceSpans = 100_000
	DefaultMaxScopeSpans    = 100_000
	DefaultMaxSpans         = 300_000
	DefaultMaxEvents        = 400_000
	DefaultMaxLinks         = 400_000
	DefaultMaxDepth         = 64

	defaultTracesURL = "/v1/traces"

	// defaultMaxRequestBodySize mirrors the confighttp server default that
	// applies when max_request_body_size is not set.
	defaultMaxRequestBodySize int64 = 20 * 1024 * 1024
)

// ID is the component ID under which the guard is exposed to Collector server
// middleware configuration.
var ID = component.MustNewID("jaeger_otlp_trace_guard")

type limits struct {
	maxNodes         int
	maxResourceSpans int
	maxScopeSpans    int
	maxSpans         int
	maxEvents        int
	maxLinks         int
	maxDepth         int
}

var defaultLimits = limits{
	maxNodes:         DefaultMaxNodes,
	maxResourceSpans: DefaultMaxResourceSpans,
	maxScopeSpans:    DefaultMaxScopeSpans,
	maxSpans:         DefaultMaxSpans,
	maxEvents:        DefaultMaxEvents,
	maxLinks:         DefaultMaxLinks,
	maxDepth:         DefaultMaxDepth,
}

// Guard supplies pre-unmarshal HTTP and gRPC checks for OTLP trace requests.
type Guard struct {
	limits             limits
	tracesURLPath      string
	tracesMux          *http.ServeMux
	maxRequestBodySize int64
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
	// MaxRequestBodySize bounds how many (decompressed) body bytes the guard
	// reads. Zero or negative selects the confighttp default of 20 MiB.
	MaxRequestBodySize int64
}

// New creates a guard for the given OTLP/HTTP server configuration. It returns
// an error if a route is not a valid http.ServeMux pattern or two routes
// conflict.
func New(cfg HTTPConfig) (*Guard, error) {
	return newGuard(cfg, defaultLimits)
}

func newGuard(cfg HTTPConfig, limits limits) (*Guard, error) {
	if err := validateLimits(limits); err != nil {
		return nil, err
	}
	tracesURLPath := cfg.TracesURLPath
	if tracesURLPath == "" {
		tracesURLPath = defaultTracesURL
	}
	maxRequestBodySize := cfg.MaxRequestBodySize
	if maxRequestBodySize <= 0 {
		maxRequestBodySize = defaultMaxRequestBodySize
	}

	tracesMux := http.NewServeMux()
	registered := map[string]bool{}
	for _, path := range append([]string{tracesURLPath}, cfg.OtherURLPaths...) {
		if registered[path] {
			// The upstream receiver registers every enabled signal route, so a
			// path shared by two signals makes it panic during Start.
			return nil, fmt.Errorf("invalid OTLP HTTP route %q: registered more than once", path)
		}
		registered[path] = true
		if err := registerRoute(tracesMux, path); err != nil {
			return nil, err
		}
	}
	return &Guard{
		limits:             limits,
		tracesURLPath:      tracesURLPath,
		tracesMux:          tracesMux,
		maxRequestBodySize: maxRequestBodySize,
	}, nil
}

// registerRoute adds pattern to mux, converting the panic that http.ServeMux
// raises for an invalid or conflicting pattern into an error.
func registerRoute(mux *http.ServeMux, pattern string) (err error) {
	if pattern == "" {
		return errors.New("invalid OTLP HTTP route: empty path")
	}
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
