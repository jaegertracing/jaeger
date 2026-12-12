// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package otlpreceiver

import (
	"context"
	"fmt"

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

// NewFactory wraps the upstream OTLP receiver with a transport middleware that
// rejects structurally excessive trace requests before pdata unmarshalling.
func NewFactory() receiver.Factory {
	base, ok := impl.NewFactory().(xreceiver.Factory)
	if !ok {
		panic("otlpreceiver: upstream factory no longer implements xreceiver.Factory")
	}
	return wrapFactory(base, traceguard.ID, func(tracesURLPath string) component.Component {
		return traceguard.New(tracesURLPath)
	})
}

func wrapFactory(
	base xreceiver.Factory,
	middlewareID component.ID,
	newMiddleware func(tracesURLPath string) component.Component,
) receiver.Factory {
	wrap := func(c component.Component, middleware component.Component) component.Component {
		return &guardedComponent{
			Component:    c,
			middlewareID: middlewareID,
			middleware:   middleware,
		}
	}
	prepare := func(cfg component.Config) (component.Component, error) {
		tracesURLPath, err := injectMiddleware(cfg, middlewareID)
		if err != nil {
			return nil, err
		}
		return newMiddleware(tracesURLPath), nil
	}

	return xreceiver.NewFactory(
		base.Type(),
		base.CreateDefaultConfig,
		xreceiver.WithTraces(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next consumer.Traces) (receiver.Traces, error) {
				middleware, err := prepare(cfg)
				if err != nil {
					return nil, err
				}
				r, err := base.CreateTraces(ctx, set, cfg, next)
				if err != nil {
					return nil, err
				}
				return wrap(r, middleware), nil
			},
			base.TracesStability(),
		),
		xreceiver.WithMetrics(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next consumer.Metrics) (receiver.Metrics, error) {
				middleware, err := prepare(cfg)
				if err != nil {
					return nil, err
				}
				r, err := base.CreateMetrics(ctx, set, cfg, next)
				if err != nil {
					return nil, err
				}
				return wrap(r, middleware), nil
			},
			base.MetricsStability(),
		),
		xreceiver.WithLogs(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next consumer.Logs) (receiver.Logs, error) {
				middleware, err := prepare(cfg)
				if err != nil {
					return nil, err
				}
				r, err := base.CreateLogs(ctx, set, cfg, next)
				if err != nil {
					return nil, err
				}
				return wrap(r, middleware), nil
			},
			base.LogsStability(),
		),
		xreceiver.WithProfiles(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next xconsumer.Profiles) (xreceiver.Profiles, error) {
				middleware, err := prepare(cfg)
				if err != nil {
					return nil, err
				}
				r, err := base.CreateProfiles(ctx, set, cfg, next)
				if err != nil {
					return nil, err
				}
				return wrap(r, middleware), nil
			},
			base.ProfilesStability(),
		),
	)
}

func injectMiddleware(cfg component.Config, middlewareID component.ID) (string, error) {
	otlpCfg, ok := cfg.(*impl.Config)
	if !ok {
		return "", fmt.Errorf("unexpected OTLP receiver config type %T", cfg)
	}

	if otlpCfg.Protocols.GRPC.HasValue() {
		grpcCfg := otlpCfg.Protocols.GRPC.Get()
		grpcCfg.Middlewares = ensureMiddlewareLast(grpcCfg.Middlewares, middlewareID)
	}
	var tracesURLPath string
	if otlpCfg.Protocols.HTTP.HasValue() {
		httpCfg := otlpCfg.Protocols.HTTP.Get()
		httpCfg.ServerConfig.Middlewares = ensureMiddlewareFirst(httpCfg.ServerConfig.Middlewares, middlewareID)
		tracesURLPath = string(httpCfg.TracesURLPath)
	}
	return tracesURLPath, nil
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
	middleware   component.Component
}

func (c *guardedComponent) Start(ctx context.Context, host component.Host) error {
	return c.Component.Start(ctx, decorateHost(host, c.middlewareID, c.middleware))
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
