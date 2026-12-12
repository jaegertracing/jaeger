// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// Package traceguard rejects OTLP trace requests whose wire structure would
// cause excessive allocations while pdata unmarshals them.
package traceguard

import (
	"context"
	"net/http"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/extension/extensionmiddleware"
)

const (
	// DefaultMaxNodes is the maximum number of allocation-bearing structural
	// nodes represented by one OTLP ExportTraceServiceRequest.
	DefaultMaxNodes = 750_000

	DefaultMaxResourceSpans = 10_000
	DefaultMaxScopeSpans    = 10_000
	DefaultMaxSpans         = 10_000
	DefaultMaxEvents        = 100_000
	DefaultMaxLinks         = 100_000
	DefaultMaxDepth         = 64

	defaultTracesURL = "/v1/traces"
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
	limits        limits
	tracesURLPath string
	tracesMux     *http.ServeMux
}

var (
	_ component.Component            = (*Guard)(nil)
	_ extensionmiddleware.HTTPServer = (*Guard)(nil)
	_ extensionmiddleware.GRPCServer = (*Guard)(nil)
)

// New creates a guard for the configured OTLP/HTTP traces path. An empty path
// selects the OTLP default, /v1/traces.
func New(tracesURLPath string) *Guard {
	if tracesURLPath == "" {
		tracesURLPath = defaultTracesURL
	}
	return newGuard(tracesURLPath, defaultLimits)
}

func newGuard(tracesURLPath string, limits limits) *Guard {
	tracesMux := http.NewServeMux()
	tracesMux.HandleFunc(tracesURLPath, func(http.ResponseWriter, *http.Request) {})
	return &Guard{
		limits:        limits,
		tracesURLPath: tracesURLPath,
		tracesMux:     tracesMux,
	}
}

// Start implements component.Component.
func (*Guard) Start(context.Context, component.Host) error {
	return nil
}

// Shutdown implements component.Component.
func (*Guard) Shutdown(context.Context) error {
	return nil
}
