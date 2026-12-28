// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package otlpreceiver

import (
	"context"
	"fmt"
	"slices"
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
	return wrapFactory(impl.NewFactory(), traceguard.ID, func(cfg traceguard.HTTPConfig) (component.Component, error) {
		return traceguard.New(cfg)
	})
}

func wrapFactory(
	upstream receiver.Factory,
	middlewareID component.ID,
	newMiddleware func(traceguard.HTTPConfig) (component.Component, error),
) receiver.Factory {
	base, ok := upstream.(xreceiver.Factory)
	if !ok {
		panic("otlpreceiver: upstream factory no longer implements xreceiver.Factory")
	}

	// The upstream receiver is shared by every signal created from the same
	// config and builds one HTTP mux for all of them at Start, so the guard
	// needs the full set of enabled signals to replicate its route selection.
	var mu sync.Mutex
	enabled := make(map[*impl.Config]*signal)

	prepare := func(cfg component.Config) (*impl.Config, error) {
		otlpCfg, ok := cfg.(*impl.Config)
		if !ok {
			return nil, fmt.Errorf("unexpected OTLP receiver config type %T", cfg)
		}
		return otlpCfg, nil
	}
	// wrap runs only after the upstream receiver was created, so a failed
	// creation enables no signal.
	wrap := func(c component.Component, otlpCfg *impl.Config, s signal) component.Component {
		mu.Lock()
		defer mu.Unlock()
		signals := enabled[otlpCfg]
		if signals == nil {
			signals = new(signal)
			enabled[otlpCfg] = signals
		}
		*signals |= s
		return &guardedComponent{
			Component:    c,
			config:       otlpCfg,
			middlewareID: middlewareID,
			middleware: func() (component.Component, error) {
				mu.Lock()
				enabledSignals := *signals
				mu.Unlock()
				if enabledSignals&signalTraces == 0 {
					return nil, nil
				}
				return newMiddleware(httpConfig(otlpCfg, enabledSignals))
			},
			// The upstream shared receiver shuts down and forgets its config on
			// the first Shutdown of any signal. The config can then belong to a new
			// receiver before the other signals of this one shut down.
			release: func() {
				mu.Lock()
				defer mu.Unlock()
				if enabled[otlpCfg] == signals {
					delete(enabled, otlpCfg)
				}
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
		TracesURLPath: string(httpCfg.TracesURLPath),
		OtherURLPaths: otherURLPaths,
	}
}

type guardedComponent struct {
	component.Component
	config       *impl.Config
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
	if middleware == nil {
		return c.Component.Start(ctx, host)
	}
	// The upstream receiver reads the middlewares in its config only in Start. The
	// guard must not stay in the config, because a later receiver with the same
	// config but without traces could not resolve it. The other signals of this
	// receiver share the config, and the Collector starts them one after another.
	//
	// The guard comes after the middlewares that the user has configured. On HTTP
	// it then runs directly before the receiver's mux, so that it sees a request as
	// the mux does if another middleware rewrites the path, and reads no request
	// that another middleware refuses.
	guard := configmiddleware.Config{ID: c.middlewareID}
	if grpcCfg := c.config.Protocols.GRPC.Get(); grpcCfg != nil {
		configured := grpcCfg.Middlewares
		defer func() { grpcCfg.Middlewares = configured }()
		grpcCfg.Middlewares = append(slices.Clip(configured), guard)
	}
	if httpCfg := c.config.Protocols.HTTP.Get(); httpCfg != nil {
		configured := httpCfg.ServerConfig.Middlewares
		defer func() { httpCfg.ServerConfig.Middlewares = configured }()
		httpCfg.ServerConfig.Middlewares = append(slices.Clip(configured), guard)
	}
	return c.Component.Start(ctx, decorateHost(host, c.middlewareID, middleware))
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
