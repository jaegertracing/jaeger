// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package otlpreceiver

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/configmiddleware"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/receiver"
	impl "go.opentelemetry.io/collector/receiver/otlpreceiver"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.opentelemetry.io/collector/receiver/xreceiver"

	"github.com/jaegertracing/jaeger/internal/otlp/traceguard"
)

func TestNewFactoryPreservesUpstreamFactory(t *testing.T) {
	base := impl.NewFactory()
	wrapped := NewFactory()

	assert.Equal(t, base.Type(), wrapped.Type())
	assert.Equal(t, base.TracesStability(), wrapped.TracesStability())
	assert.Equal(t, base.MetricsStability(), wrapped.MetricsStability())
	assert.Equal(t, base.LogsStability(), wrapped.LogsStability())
	require.IsType(t, &impl.Config{}, wrapped.CreateDefaultConfig())

	baseProfiles, ok := base.(xreceiver.Factory)
	require.True(t, ok)
	wrappedProfiles, ok := wrapped.(xreceiver.Factory)
	require.True(t, ok)
	assert.Equal(t, baseProfiles.ProfilesStability(), wrappedProfiles.ProfilesStability())
}

func TestNewFactoryCreatesGuardedReceiver(t *testing.T) {
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	cfg.Protocols.GRPC.GetOrInsertDefault()

	r, err := factory.CreateTraces(
		context.Background(),
		receivertest.NewNopSettings(factory.Type()),
		cfg,
		consumertest.NewNop(),
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, r.Shutdown(context.Background()))
	}()

	wrapped, ok := r.(*guardedComponent)
	require.True(t, ok)
	assert.Equal(t, traceguard.ID, wrapped.middlewareID)
	assert.IsType(t, &traceguard.Guard{}, wrapped.middleware)
}

func TestInjectMiddlewarePreservesProtocolPresenceAndOrder(t *testing.T) {
	guardID := component.MustNewID("private_trace_guard")
	firstID := component.MustNewID("first")
	lastID := component.MustNewID("last")

	t.Run("default protocols remain disabled", func(t *testing.T) {
		cfg := impl.NewFactory().CreateDefaultConfig().(*impl.Config)
		require.False(t, cfg.Protocols.GRPC.HasValue())
		require.False(t, cfg.Protocols.HTTP.HasValue())

		path, err := injectMiddleware(cfg, guardID)
		require.NoError(t, err)
		assert.Empty(t, path)
		assert.False(t, cfg.Protocols.GRPC.HasValue())
		assert.False(t, cfg.Protocols.HTTP.HasValue())
	})

	t.Run("enabled protocols are guarded idempotently", func(t *testing.T) {
		grpcCfg := configgrpc.NewDefaultServerConfig()
		grpcCfg.Middlewares = middlewareConfigs(guardID, firstID, guardID)
		httpCfg := impl.HTTPConfig{
			ServerConfig:  confighttp.NewDefaultServerConfig(),
			TracesURLPath: "/custom/traces",
		}
		httpCfg.ServerConfig.Middlewares = middlewareConfigs(guardID, lastID, guardID)
		cfg := &impl.Config{
			Protocols: impl.Protocols{
				GRPC: configoptional.Some(grpcCfg),
				HTTP: configoptional.Some(httpCfg),
			},
		}

		for range 2 {
			path, err := injectMiddleware(cfg, guardID)
			require.NoError(t, err)
			assert.Equal(t, "/custom/traces", path)
		}

		assert.Equal(t, []component.ID{firstID, guardID}, middlewareIDs(cfg.Protocols.GRPC.Get().Middlewares))
		assert.Equal(t, []component.ID{guardID, lastID}, middlewareIDs(cfg.Protocols.HTTP.Get().ServerConfig.Middlewares))
		assert.True(t, cfg.Protocols.GRPC.HasValue())
		assert.True(t, cfg.Protocols.HTTP.HasValue())
	})

	t.Run("single enabled protocol does not enable the other", func(t *testing.T) {
		cfg := &impl.Config{
			Protocols: impl.Protocols{
				HTTP: configoptional.Some(impl.HTTPConfig{ServerConfig: confighttp.NewDefaultServerConfig()}),
			},
		}

		_, err := injectMiddleware(cfg, guardID)
		require.NoError(t, err)
		assert.False(t, cfg.Protocols.GRPC.HasValue())
		assert.Equal(t, []component.ID{guardID}, middlewareIDs(cfg.Protocols.HTTP.Get().ServerConfig.Middlewares))
	})

	_, err := injectMiddleware(struct{}{}, guardID)
	require.EqualError(t, err, "unexpected OTLP receiver config type struct {}")
}

func TestWrappedFactoryCreatesAndGuardsAllSignals(t *testing.T) {
	guardID := component.MustNewID("private_trace_guard")
	guard := &testComponent{}
	var paths []string
	factory := wrapFactory(
		impl.NewFactory().(xreceiver.Factory),
		guardID,
		func(path string) component.Component {
			paths = append(paths, path)
			return guard
		},
	)
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	cfg.Protocols.GRPC.GetOrInsertDefault()
	httpCfg := cfg.Protocols.HTTP.GetOrInsertDefault()
	httpCfg.TracesURLPath = "/custom/traces"
	settings := receivertest.NewNopSettings(factory.Type())
	next := consumertest.NewNop()

	traces, err := factory.CreateTraces(context.Background(), settings, cfg, next)
	require.NoError(t, err)
	metrics, err := factory.CreateMetrics(context.Background(), settings, cfg, next)
	require.NoError(t, err)
	logs, err := factory.CreateLogs(context.Background(), settings, cfg, next)
	require.NoError(t, err)
	profiles, err := factory.(xreceiver.Factory).CreateProfiles(context.Background(), settings, cfg, next)
	require.NoError(t, err)

	components := []component.Component{traces, metrics, logs, profiles}
	for _, c := range components {
		wrapped, ok := c.(*guardedComponent)
		require.True(t, ok)
		assert.Same(t, guard, wrapped.middleware)
		assert.Equal(t, guardID, wrapped.middlewareID)
	}
	assert.Equal(t, []string{"/custom/traces", "/custom/traces", "/custom/traces", "/custom/traces"}, paths)
	assert.Equal(t, []component.ID{guardID}, middlewareIDs(cfg.Protocols.GRPC.Get().Middlewares))
	assert.Equal(t, []component.ID{guardID}, middlewareIDs(cfg.Protocols.HTTP.Get().ServerConfig.Middlewares))

	for i := len(components) - 1; i >= 0; i-- {
		require.NoError(t, components[i].Shutdown(context.Background()))
	}
}

func TestWrappedFactoryPropagatesCreationErrors(t *testing.T) {
	errCreate := errors.New("cannot create")
	typ := component.MustNewType("error_otlp")
	createDefaultConfig := func() component.Config {
		return enabledConfig()
	}
	base := xreceiver.NewFactory(
		typ,
		createDefaultConfig,
		xreceiver.WithTraces(
			func(context.Context, receiver.Settings, component.Config, consumer.Traces) (receiver.Traces, error) {
				return nil, errCreate
			},
			component.StabilityLevelAlpha,
		),
		xreceiver.WithMetrics(
			func(context.Context, receiver.Settings, component.Config, consumer.Metrics) (receiver.Metrics, error) {
				return nil, errCreate
			},
			component.StabilityLevelBeta,
		),
		xreceiver.WithLogs(
			func(context.Context, receiver.Settings, component.Config, consumer.Logs) (receiver.Logs, error) {
				return nil, errCreate
			},
			component.StabilityLevelStable,
		),
		xreceiver.WithProfiles(
			func(context.Context, receiver.Settings, component.Config, xconsumer.Profiles) (xreceiver.Profiles, error) {
				return nil, errCreate
			},
			component.StabilityLevelDevelopment,
		),
	)
	factory := wrapFactory(base, component.MustNewID("private_trace_guard"), func(string) component.Component {
		return &testComponent{}
	})
	settings := receivertest.NewNopSettings(typ)
	next := consumertest.NewNop()

	_, err := factory.CreateTraces(context.Background(), settings, enabledConfig(), next)
	require.ErrorIs(t, err, errCreate)
	_, err = factory.CreateMetrics(context.Background(), settings, enabledConfig(), next)
	require.ErrorIs(t, err, errCreate)
	_, err = factory.CreateLogs(context.Background(), settings, enabledConfig(), next)
	require.ErrorIs(t, err, errCreate)
	_, err = factory.(xreceiver.Factory).CreateProfiles(context.Background(), settings, enabledConfig(), next)
	require.ErrorIs(t, err, errCreate)
}

func TestWrappedFactoryPropagatesConfigErrors(t *testing.T) {
	factory := wrapFactory(
		impl.NewFactory().(xreceiver.Factory),
		component.MustNewID("private_trace_guard"),
		func(string) component.Component { return &testComponent{} },
	)
	settings := receivertest.NewNopSettings(factory.Type())
	next := consumertest.NewNop()
	invalidConfig := struct{}{}

	_, err := factory.CreateTraces(context.Background(), settings, invalidConfig, next)
	require.EqualError(t, err, "unexpected OTLP receiver config type struct {}")
	_, err = factory.CreateMetrics(context.Background(), settings, invalidConfig, next)
	require.EqualError(t, err, "unexpected OTLP receiver config type struct {}")
	_, err = factory.CreateLogs(context.Background(), settings, invalidConfig, next)
	require.EqualError(t, err, "unexpected OTLP receiver config type struct {}")
	_, err = factory.(xreceiver.Factory).CreateProfiles(context.Background(), settings, invalidConfig, next)
	require.EqualError(t, err, "unexpected OTLP receiver config type struct {}")
}

func TestDecorateHostPreservesExtensionsAndOptionalReporter(t *testing.T) {
	guardID := component.MustNewID("private_trace_guard")
	existingID := component.MustNewID("existing")
	existing := &testComponent{}
	guard := &testComponent{}
	base := &testHost{extensions: map[component.ID]component.Component{
		existingID: existing,
		guardID:    existing,
	}}

	decorated := decorateHost(base, guardID, guard)
	_, isReporter := decorated.(componentstatus.Reporter)
	assert.False(t, isReporter)
	assert.Same(t, existing, decorated.GetExtensions()[existingID])
	assert.Same(t, guard, decorated.GetExtensions()[guardID])
	decorated.GetExtensions()[component.MustNewID("new")] = guard
	assert.Len(t, base.extensions, 2, "the host extension map must not be mutated")

	reportingBase := &reportingTestHost{testHost: testHost{extensions: base.extensions}}
	decorated = decorateHost(reportingBase, guardID, guard)
	reporter, isReporter := decorated.(componentstatus.Reporter)
	require.True(t, isReporter)
	event := componentstatus.NewEvent(componentstatus.StatusOK)
	reporter.Report(event)
	require.Equal(t, []*componentstatus.Event{event}, reportingBase.events)
}

func TestGuardedComponentStartsWithDecoratedHost(t *testing.T) {
	guardID := component.MustNewID("private_trace_guard")
	guard := &testComponent{}
	baseHost := &testHost{}
	var startedWith component.Host
	baseComponent := &testComponent{start: func(_ context.Context, host component.Host) error {
		startedWith = host
		return nil
	}}
	wrapped := &guardedComponent{
		Component:    baseComponent,
		middlewareID: guardID,
		middleware:   guard,
	}

	require.NoError(t, wrapped.Start(context.Background(), baseHost))
	require.NotNil(t, startedWith)
	assert.Same(t, guard, startedWith.GetExtensions()[guardID])
}

func enabledConfig() *impl.Config {
	return &impl.Config{
		Protocols: impl.Protocols{
			GRPC: configoptional.Some(configgrpc.NewDefaultServerConfig()),
			HTTP: configoptional.Some(impl.HTTPConfig{ServerConfig: confighttp.NewDefaultServerConfig()}),
		},
	}
}

func middlewareConfigs(ids ...component.ID) []configmiddleware.Config {
	configs := make([]configmiddleware.Config, 0, len(ids))
	for _, id := range ids {
		configs = append(configs, configmiddleware.Config{ID: id})
	}
	return configs
}

func middlewareIDs(configs []configmiddleware.Config) []component.ID {
	ids := make([]component.ID, 0, len(configs))
	for _, cfg := range configs {
		ids = append(ids, cfg.ID)
	}
	return ids
}

type testComponent struct {
	start func(context.Context, component.Host) error
}

func (c *testComponent) Start(ctx context.Context, host component.Host) error {
	if c.start == nil {
		return nil
	}
	return c.start(ctx, host)
}

func (*testComponent) Shutdown(context.Context) error {
	return nil
}

type testHost struct {
	extensions map[component.ID]component.Component
}

func (h *testHost) GetExtensions() map[component.ID]component.Component {
	return h.extensions
}

type reportingTestHost struct {
	testHost
	events []*componentstatus.Event
}

func (h *reportingTestHost) Report(event *componentstatus.Event) {
	h.events = append(h.events, event)
}
