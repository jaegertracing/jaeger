// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package otlpreceiver

import (
	"context"
	"fmt"
	"sync"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/config/configmiddleware"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/receiver"
	impl "go.opentelemetry.io/collector/receiver/otlpreceiver"
	"go.opentelemetry.io/collector/receiver/xreceiver"

	"github.com/jaegertracing/jaeger/internal/otlp/traceguard"
)

// profilesURLPath is the fixed OTLP/HTTP profiles route that the upstream
// receiver registers when profiles are enabled.
const profilesURLPath = "/v1development/profiles"

type signal uint8

const (
	signalTraces signal = 1 << iota
	signalMetrics
	signalLogs
	signalProfiles
)

// NewFactory wraps the upstream OTLP receiver with a transport middleware that
// rejects structurally excessive trace requests before pdata unmarshalling.
func NewFactory() receiver.Factory {
	base, ok := impl.NewFactory().(xreceiver.Factory)
	if !ok {
		panic("otlpreceiver: upstream factory no longer implements xreceiver.Factory")
	}
	return wrapFactory(base, traceguard.ID, func(cfg traceguard.HTTPConfig) (component.Component, error) {
		return traceguard.New(cfg)
	})
}

func wrapFactory(
	base xreceiver.Factory,
	middlewareID component.ID,
	newMiddleware func(traceguard.HTTPConfig) (component.Component, error),
) receiver.Factory {
	// The upstream receiver is shared by every signal created from the same
	// config and builds one HTTP mux for all of them at Start, so the guard
	// needs the full set of enabled signals to replicate its route selection.
	var mu sync.Mutex
	enabled := make(map[*impl.Config]signal)

	prepare := func(cfg component.Config) (*impl.Config, error) {
		otlpCfg, ok := cfg.(*impl.Config)
		if !ok {
			return nil, fmt.Errorf("unexpected OTLP receiver config type %T", cfg)
		}
		return otlpCfg, nil
	}
	// wrap runs only after the upstream receiver was created, so a failed
	// creation leaves the config untouched. The upstream receiver keeps the
	// config pointer and reads the middleware list at Start.
	wrap := func(c component.Component, otlpCfg *impl.Config, s signal) component.Component {
		mu.Lock()
		enabled[otlpCfg] |= s
		if s == signalTraces {
			injectMiddleware(otlpCfg, middlewareID)
		}
		mu.Unlock()
		return &guardedComponent{
			Component:    c,
			middlewareID: middlewareID,
			middleware: func() (component.Component, error) {
				mu.Lock()
				signals := enabled[otlpCfg]
				mu.Unlock()
				if signals&signalTraces == 0 {
					return nil, nil
				}
				return newMiddleware(httpConfig(otlpCfg, signals))
			},
			// The upstream shared receiver shuts down and forgets its
			// config on the first Shutdown of any signal, so the signal
			// set is dropped at the same point.
			release: func() {
				mu.Lock()
				delete(enabled, otlpCfg)
				mu.Unlock()
			},
		}
	}

	return xreceiver.NewFactory(
		base.Type(),
		base.CreateDefaultConfig,
		xreceiver.WithTraces(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next consumer.Traces) (receiver.Traces, error) {
				if !traceguard.FeatureGate.IsEnabled() {
					return base.CreateTraces(ctx, set, cfg, next)
				}
				otlpCfg, err := prepare(cfg)
				if err != nil {
					return nil, err
				}
				r, err := base.CreateTraces(ctx, set, cfg, next)
				if err != nil {
					return nil, err
				}
				return wrap(r, otlpCfg, signalTraces), nil
			},
			base.TracesStability(),
		),
		xreceiver.WithMetrics(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next consumer.Metrics) (receiver.Metrics, error) {
				if !traceguard.FeatureGate.IsEnabled() {
					return base.CreateMetrics(ctx, set, cfg, next)
				}
				otlpCfg, err := prepare(cfg)
				if err != nil {
					return nil, err
				}
				r, err := base.CreateMetrics(ctx, set, cfg, next)
				if err != nil {
					return nil, err
				}
				return wrap(r, otlpCfg, signalMetrics), nil
			},
			base.MetricsStability(),
		),
		xreceiver.WithLogs(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next consumer.Logs) (receiver.Logs, error) {
				if !traceguard.FeatureGate.IsEnabled() {
					return base.CreateLogs(ctx, set, cfg, next)
				}
				otlpCfg, err := prepare(cfg)
				if err != nil {
					return nil, err
				}
				r, err := base.CreateLogs(ctx, set, cfg, next)
				if err != nil {
					return nil, err
				}
				return wrap(r, otlpCfg, signalLogs), nil
			},
			base.LogsStability(),
		),
		xreceiver.WithProfiles(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next xconsumer.Profiles) (xreceiver.Profiles, error) {
				if !traceguard.FeatureGate.IsEnabled() {
					return base.CreateProfiles(ctx, set, cfg, next)
				}
				otlpCfg, err := prepare(cfg)
				if err != nil {
					return nil, err
				}
				r, err := base.CreateProfiles(ctx, set, cfg, next)
				if err != nil {
					return nil, err
				}
				return wrap(r, otlpCfg, signalProfiles), nil
			},
			base.ProfilesStability(),
		),
	)
}

func httpConfig(cfg *impl.Config, signals signal) traceguard.HTTPConfig {
	if !cfg.Protocols.HTTP.HasValue() {
		return traceguard.HTTPConfig{}
	}
	httpCfg := cfg.Protocols.HTTP.Get()
	var otherURLPaths []string
	if signals&signalMetrics != 0 {
		otherURLPaths = append(otherURLPaths, string(httpCfg.MetricsURLPath))
	}
	if signals&signalLogs != 0 {
		otherURLPaths = append(otherURLPaths, string(httpCfg.LogsURLPath))
	}
	if signals&signalProfiles != 0 {
		otherURLPaths = append(otherURLPaths, profilesURLPath)
	}
	return traceguard.HTTPConfig{
		TracesURLPath:      string(httpCfg.TracesURLPath),
		OtherURLPaths:      otherURLPaths,
		MaxRequestBodySize: httpCfg.ServerConfig.MaxRequestBodySize,
	}
}

func injectMiddleware(otlpCfg *impl.Config, middlewareID component.ID) {
	if otlpCfg.Protocols.GRPC.HasValue() {
		grpcCfg := otlpCfg.Protocols.GRPC.Get()
		grpcCfg.Middlewares = ensureMiddlewareLast(grpcCfg.Middlewares, middlewareID)
	}
	if otlpCfg.Protocols.HTTP.HasValue() {
		httpCfg := otlpCfg.Protocols.HTTP.Get()
		httpCfg.ServerConfig.Middlewares = ensureMiddlewareFirst(httpCfg.ServerConfig.Middlewares, middlewareID)
	}
}

func ensureMiddlewareFirst(middlewares []configmiddleware.Config, middlewareID component.ID) []configmiddleware.Config {
	ordered := make([]configmiddleware.Config, 1, len(middlewares)+1)
	ordered[0] = configmiddleware.Config{ID: middlewareID}
	for _, middleware := range middlewares {
		if middleware.ID != middlewareID {
			ordered = append(ordered, middleware)
		}
	}
	return ordered
}

func ensureMiddlewareLast(middlewares []configmiddleware.Config, middlewareID component.ID) []configmiddleware.Config {
	ordered := make([]configmiddleware.Config, 0, len(middlewares)+1)
	for _, middleware := range middlewares {
		if middleware.ID != middlewareID {
			ordered = append(ordered, middleware)
		}
	}
	return append(ordered, configmiddleware.Config{ID: middlewareID})
}

type guardedComponent struct {
	component.Component
	middlewareID component.ID
	// middleware returns nil when traces are not enabled on the receiver.
	middleware func() (component.Component, error)
	release    func()
}

func (c *guardedComponent) Start(ctx context.Context, host component.Host) error {
	middleware, err := c.middleware()
	if err != nil {
		return fmt.Errorf("failed to create OTLP trace request guard: %w", err)
	}
	if middleware != nil {
		host = decorateHost(host, c.middlewareID, middleware)
	}
	return c.Component.Start(ctx, host)
}

func (c *guardedComponent) Shutdown(ctx context.Context) error {
	c.release()
	return c.Component.Shutdown(ctx)
}

type guardedHost struct {
	component.Host
	middlewareID component.ID
	middleware   component.Component
}

func (h guardedHost) GetExtensions() map[component.ID]component.Component {
	extensions := h.Host.GetExtensions()
	guarded := make(map[component.ID]component.Component, len(extensions)+1)
	for id, extension := range extensions {
		guarded[id] = extension
	}
	guarded[h.middlewareID] = h.middleware
	return guarded
}

type reportingGuardedHost struct {
	guardedHost
	reporter componentstatus.Reporter
}

func (h reportingGuardedHost) Report(event *componentstatus.Event) {
	h.reporter.Report(event)
}

func decorateHost(host component.Host, middlewareID component.ID, middleware component.Component) component.Host {
	guarded := guardedHost{
		Host:         host,
		middlewareID: middlewareID,
		middleware:   middleware,
	}
	if reporter, ok := host.(componentstatus.Reporter); ok {
		return reportingGuardedHost{guardedHost: guarded, reporter: reporter}
	}
	return guarded
}
