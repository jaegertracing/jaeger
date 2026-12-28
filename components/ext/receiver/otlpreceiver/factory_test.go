// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package otlpreceiver

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/configmiddleware"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/extension/extensionmiddleware"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"go.opentelemetry.io/collector/receiver"
	impl "go.opentelemetry.io/collector/receiver/otlpreceiver"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.opentelemetry.io/collector/receiver/xreceiver"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/otlp/traceguard"
	"github.com/jaegertracing/jaeger/internal/testutils"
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

func TestWrapFactoryPanicsWithoutProfilesSupport(t *testing.T) {
	upstream := receiver.NewFactory(component.MustNewType("otlp"), nil)
	require.PanicsWithValue(t, "otlpreceiver: upstream factory no longer implements xreceiver.Factory", func() {
		wrapFactory(upstream, traceguard.ID, nil)
	})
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
	middleware, err := wrapped.middleware()
	require.NoError(t, err)
	assert.IsType(t, &traceguard.Guard{}, middleware)
}

func TestNewFactoryWithFeatureGateDisabledLeavesReceiverUnchanged(t *testing.T) {
	testutils.SetFeatureGate(t, traceguard.FeatureGate, false)
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	cfg.Protocols.GRPC.GetOrInsertDefault()
	cfg.Protocols.HTTP.GetOrInsertDefault()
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

	for _, c := range []component.Component{traces, metrics, logs, profiles} {
		_, guarded := c.(*guardedComponent)
		assert.False(t, guarded)
	}
	require.NoError(t, traces.Shutdown(context.Background()))
}

// With traces_url_path "/", the upstream mux sends /v1/metrics to the more
// specific metrics handler, so the guard must not scan it as a trace request.
func TestNewFactoryGuardsOnlyTheTracesRouteOfAMultiSignalReceiver(t *testing.T) {
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	httpCfg := cfg.Protocols.HTTP.GetOrInsertDefault()
	httpCfg.ServerConfig.NetAddr.Endpoint = availableLocalAddress(t)
	httpCfg.TracesURLPath = "/"
	settings := receivertest.NewNopSettings(factory.Type())

	traces, err := factory.CreateTraces(context.Background(), settings, cfg, consumertest.NewNop())
	require.NoError(t, err)
	metrics, err := factory.CreateMetrics(context.Background(), settings, cfg, consumertest.NewNop())
	require.NoError(t, err)
	require.NoError(t, metrics.Start(context.Background(), componenttest.NewNopHost()))
	require.NoError(t, traces.Start(context.Background(), componenttest.NewNopHost()))
	t.Cleanup(func() {
		require.NoError(t, traces.Shutdown(context.Background()))
		require.NoError(t, metrics.Shutdown(context.Background()))
	})

	endpoint := "http://" + httpCfg.ServerConfig.NetAddr.Endpoint
	metricsPayload := metricsRequestWithResourceMetrics(t, traceguard.DefaultMaxResourceSpans+1)
	assert.Equal(t, http.StatusOK, postProtobuf(t, endpoint+"/v1/metrics", metricsPayload, false))
	tracesPayload := traceRequestWithResourceSpans(t, traceguard.DefaultMaxResourceSpans+1)
	assert.Equal(t, http.StatusRequestEntityTooLarge, postProtobuf(t, endpoint+"/v1/traces", tracesPayload, false))
}

// The guard runs after confighttp's decompression and body size limit.
func TestNewFactoryGuardsCompressedHTTPRequests(t *testing.T) {
	const maxRequestBodySize = 4 * 1024 * 1024
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	httpCfg := cfg.Protocols.HTTP.GetOrInsertDefault()
	httpCfg.ServerConfig.NetAddr.Endpoint = availableLocalAddress(t)
	httpCfg.ServerConfig.MaxRequestBodySize = maxRequestBodySize
	sink := new(consumertest.TracesSink)
	traces, err := factory.CreateTraces(context.Background(), receivertest.NewNopSettings(factory.Type()), cfg, sink)
	require.NoError(t, err)
	require.NoError(t, traces.Start(context.Background(), componenttest.NewNopHost()))
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })
	url := "http://" + httpCfg.ServerConfig.NetAddr.Endpoint + "/v1/traces"

	accepted := traceRequestWithResourceSpans(t, 10)
	assert.Equal(t, http.StatusOK, postProtobuf(t, url, accepted, true))
	assert.Equal(t, 10, sink.SpanCount())

	// Compresses far below the limit but decompresses above it.
	tooLarge := traceRequestWithSpanNames(t, maxRequestBodySize)
	require.Greater(t, len(tooLarge), maxRequestBodySize)
	assert.Equal(t, http.StatusRequestEntityTooLarge, postProtobuf(t, url, tooLarge, true))
	assert.Equal(t, http.StatusRequestEntityTooLarge, postProtobuf(t, url, tooLarge, false))

	// Within the byte limit after decompression, but over a structural limit.
	overStructuralLimit := traceRequestWithResourceSpans(t, traceguard.DefaultMaxResourceSpans+1)
	require.Less(t, len(overStructuralLimit), maxRequestBodySize)
	assert.Equal(t, http.StatusRequestEntityTooLarge, postProtobuf(t, url, overStructuralLimit, true))
	assert.Equal(t, 10, sink.SpanCount())
}

// The guard must check a request as the receiver routes it, and must not read one
// that a middleware of the user refuses.
func TestNewFactoryGuardsHTTPRequestsAfterOtherMiddlewares(t *testing.T) {
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	httpCfg := cfg.Protocols.HTTP.GetOrInsertDefault()
	httpCfg.ServerConfig.NetAddr.Endpoint = availableLocalAddress(t)
	stripPrefixID := component.MustNewID("strip_prefix")
	httpCfg.ServerConfig.Middlewares = middlewareConfigs(stripPrefixID)
	host := &testHost{extensions: map[component.ID]component.Component{stripPrefixID: stripPrefix{}}}
	traces, err := factory.CreateTraces(context.Background(), receivertest.NewNopSettings(factory.Type()), cfg, consumertest.NewNop())
	require.NoError(t, err)
	require.NoError(t, traces.Start(context.Background(), host))
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })

	url := "http://" + httpCfg.ServerConfig.NetAddr.Endpoint
	accepted := traceRequestWithResourceSpans(t, traceguard.DefaultMaxResourceSpans)
	overLimit := traceRequestWithResourceSpans(t, traceguard.DefaultMaxResourceSpans+1)
	assert.Equal(t, http.StatusOK, postProtobuf(t, url+"/tenant/v1/traces", accepted, false))
	assert.Equal(t, http.StatusRequestEntityTooLarge, postProtobuf(t, url+"/tenant/v1/traces", overLimit, false))
	malformed := []byte{0x80}
	assert.Equal(t, http.StatusBadRequest, postProtobuf(t, url+"/tenant/v1/traces", malformed, false))
	assert.Equal(t, http.StatusNotFound, postProtobuf(t, url+"/v1/traces", malformed, false))
}

// stripPrefix is an HTTP middleware that refuses a request without the prefix.
type stripPrefix struct {
	component.StartFunc
	component.ShutdownFunc
}

func (stripPrefix) GetHTTPHandler(context.Context) (extensionmiddleware.WrapHTTPHandlerFunc, error) {
	return func(_ context.Context, next http.Handler) (http.Handler, error) {
		return http.StripPrefix("/tenant", next), nil
	}, nil
}

func TestNewFactoryGuardsGRPCRequests(t *testing.T) {
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	grpcCfg := cfg.Protocols.GRPC.GetOrInsertDefault()
	grpcCfg.NetAddr.Endpoint = availableLocalAddress(t)
	settings := receivertest.NewNopSettings(factory.Type())
	sink := new(consumertest.TracesSink)
	traces, err := factory.CreateTraces(context.Background(), settings, cfg, sink)
	require.NoError(t, err)
	logsSink := new(consumertest.LogsSink)
	_, err = factory.CreateLogs(context.Background(), settings, cfg, logsSink)
	require.NoError(t, err)
	require.NoError(t, traces.Start(context.Background(), componenttest.NewNopHost()))
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })

	conn, err := grpc.NewClient(grpcCfg.NetAddr.Endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	client := ptraceotlp.NewGRPCClient(conn)
	export := func(resourceSpans int) error {
		request := ptraceotlp.NewExportRequestFromTraces(tracesWithResourceSpans(resourceSpans))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.Export(ctx, request)
		return err
	}

	require.NoError(t, export(traceguard.DefaultMaxResourceSpans))
	err = export(traceguard.DefaultMaxResourceSpans + 1)
	require.Equal(t, codes.Internal, status.Code(err))
	require.ErrorContains(t, err, "resource spans budget")
	assert.Equal(t, traceguard.DefaultMaxResourceSpans, sink.SpanCount())

	// The guard's codec serves every method. Read as a trace request, this
	// request would be malformed.
	logs := plog.NewLogs()
	record := logs.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty().LogRecords().AppendEmpty()
	record.SetTraceID([16]byte{1})
	record.SetSpanID([8]byte{1})
	record.Body().SetStr("text")
	_, err = plogotlp.NewGRPCClient(conn).Export(context.Background(), plogotlp.NewExportRequestFromLogs(logs))
	require.NoError(t, err)
	assert.Equal(t, 1, logsSink.LogRecordCount())
}

func tracesWithResourceSpans(count int) ptrace.Traces {
	traces := ptrace.NewTraces()
	for range count {
		traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	}
	return traces
}

func traceRequestWithResourceSpans(t *testing.T, count int) []byte {
	payload, err := ptraceotlp.NewExportRequestFromTraces(tracesWithResourceSpans(count)).MarshalProto()
	require.NoError(t, err)
	return payload
}

// traceRequestWithSpanNames returns a single-span request whose encoding is
// larger than size.
func traceRequestWithSpanNames(t *testing.T, size int) []byte {
	traces := tracesWithResourceSpans(1)
	traces.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).SetName(strings.Repeat("a", size))
	payload, err := ptraceotlp.NewExportRequestFromTraces(traces).MarshalProto()
	require.NoError(t, err)
	return payload
}

func metricsRequestWithResourceMetrics(t *testing.T, count int) []byte {
	metrics := pmetric.NewMetrics()
	for range count {
		metrics.ResourceMetrics().AppendEmpty()
	}
	payload, err := pmetricotlp.NewExportRequestFromMetrics(metrics).MarshalProto()
	require.NoError(t, err)
	return payload
}

func postProtobuf(t *testing.T, url string, payload []byte, compress bool) int {
	body := payload
	if compress {
		var buffer bytes.Buffer
		writer := gzip.NewWriter(&buffer)
		_, err := writer.Write(payload)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		body = buffer.Bytes()
	}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/x-protobuf")
	if compress {
		request.Header.Set("Content-Encoding", "gzip")
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	return response.StatusCode
}

func availableLocalAddress(t *testing.T) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}

func TestGuardedComponentAddsMiddlewareDuringStart(t *testing.T) {
	guardID := component.MustNewID("private_trace_guard")
	firstID := component.MustNewID("first")
	secondID := component.MustNewID("second")
	// The lists of two configs can share memory.
	shared := middlewareConfigs(firstID, secondID)
	grpcCfg := configgrpc.NewDefaultServerConfig()
	grpcCfg.Middlewares = shared[:1]
	httpCfg := impl.HTTPConfig{ServerConfig: confighttp.NewDefaultServerConfig()}
	httpCfg.ServerConfig.Middlewares = shared[:1]
	tests := []struct {
		name      string
		protocols impl.Protocols
		grpc      []component.ID
		http      []component.ID
	}{
		{name: "no protocol"},
		{
			name:      "gRPC",
			protocols: impl.Protocols{GRPC: configoptional.Some(grpcCfg)},
			grpc:      []component.ID{firstID, guardID},
		},
		{
			name:      "HTTP",
			protocols: impl.Protocols{HTTP: configoptional.Some(httpCfg)},
			http:      []component.ID{firstID, guardID},
		},
		{
			name:      "both protocols without other middlewares",
			protocols: enabledConfig().Protocols,
			grpc:      []component.ID{guardID},
			http:      []component.ID{guardID},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &impl.Config{Protocols: test.protocols}
			errStart := errors.New("cannot start")
			started := false
			wrapped := &guardedComponent{
				Component: &testComponent{start: func(context.Context, component.Host) error {
					started = true
					assert.Equal(t, len(test.grpc) > 0, cfg.Protocols.GRPC.HasValue())
					if cfg.Protocols.GRPC.HasValue() {
						assert.Equal(t, test.grpc, middlewareIDs(cfg.Protocols.GRPC.Get().Middlewares))
					}
					assert.Equal(t, len(test.http) > 0, cfg.Protocols.HTTP.HasValue())
					if cfg.Protocols.HTTP.HasValue() {
						assert.Equal(t, test.http, middlewareIDs(cfg.Protocols.HTTP.Get().ServerConfig.Middlewares))
					}
					assert.Equal(t, middlewareConfigs(firstID, secondID), shared)
					return errStart
				}},
				config:       cfg,
				middlewareID: guardID,
				middleware:   func() (component.Component, error) { return &testComponent{}, nil },
			}
			require.ErrorIs(t, wrapped.Start(context.Background(), &testHost{}), errStart)
			assert.True(t, started)
			assert.Equal(t, &impl.Config{Protocols: test.protocols}, cfg)
		})
	}
}

func TestWrappedFactoryCreatesAndGuardsAllSignals(t *testing.T) {
	guardID := component.MustNewID("private_trace_guard")
	guard := &testComponent{}
	var paths [][]string
	factory := wrapFactory(
		impl.NewFactory().(xreceiver.Factory),
		guardID,
		func(cfg traceguard.HTTPConfig) (component.Component, error) {
			paths = append(paths, append([]string{cfg.TracesURLPath}, cfg.OtherURLPaths...))
			return guard, nil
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
		middleware, err := wrapped.middleware()
		require.NoError(t, err)
		assert.Same(t, guard, middleware)
		assert.Equal(t, guardID, wrapped.middlewareID)
	}
	routes := []string{"/custom/traces", "/v1/metrics", "/v1/logs", "/v1development/profiles"}
	assert.Equal(t, [][]string{routes, routes, routes, routes}, paths)

	other, err := factory.CreateMetrics(context.Background(), settings, enabledConfig(), next)
	require.NoError(t, err)
	middleware, err := other.(*guardedComponent).middleware()
	require.NoError(t, err)
	assert.Nil(t, middleware, "a receiver with another config has no traces")

	for i := len(components) - 1; i >= 0; i-- {
		require.NoError(t, components[i].Shutdown(context.Background()))
	}
}

func TestWrappedFactoryWithoutTracesInstallsNoGuard(t *testing.T) {
	factory := wrapFactory(
		impl.NewFactory().(xreceiver.Factory),
		component.MustNewID("private_trace_guard"),
		func(traceguard.HTTPConfig) (component.Component, error) {
			t.Fatal("guard must not be created without traces")
			return nil, nil
		},
	)
	cfg := enabledConfig()
	cfg.Protocols.HTTP.Get().TracesURLPath = "/"
	metrics, err := factory.CreateMetrics(context.Background(), receivertest.NewNopSettings(factory.Type()), cfg, consumertest.NewNop())
	require.NoError(t, err)

	wrapped, ok := metrics.(*guardedComponent)
	require.True(t, ok)
	middleware, err := wrapped.middleware()
	require.NoError(t, err)
	assert.Nil(t, middleware)
}

// The upstream factory creates a new receiver for a config as soon as one signal
// of the receiver that had it has shut down.
func TestNewFactoryReusesConfigAfterShutdown(t *testing.T) {
	ctx := context.Background()
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	httpCfg := cfg.Protocols.HTTP.GetOrInsertDefault()
	httpCfg.ServerConfig.NetAddr.Endpoint = availableLocalAddress(t)
	settings := receivertest.NewNopSettings(factory.Type())
	createTraces := func() receiver.Traces {
		traces, err := factory.CreateTraces(ctx, settings, cfg, consumertest.NewNop())
		require.NoError(t, err)
		return traces
	}
	createMetrics := func() receiver.Metrics {
		metrics, err := factory.CreateMetrics(ctx, settings, cfg, consumertest.NewNop())
		require.NoError(t, err)
		return metrics
	}

	requireGuarded := func() {
		payload := traceRequestWithResourceSpans(t, traceguard.DefaultMaxResourceSpans+1)
		url := "http://" + httpCfg.ServerConfig.NetAddr.Endpoint + "/v1/traces"
		require.Equal(t, http.StatusRequestEntityTooLarge, postProtobuf(t, url, payload, false))
	}
	requireNoGuard := func(c component.Component) {
		middleware, err := c.(*guardedComponent).middleware()
		require.NoError(t, err)
		require.Nil(t, middleware)
	}

	oldTraces, oldMetrics := createTraces(), createMetrics()
	require.NoError(t, oldTraces.Start(ctx, componenttest.NewNopHost()))
	require.NoError(t, oldMetrics.Start(ctx, componenttest.NewNopHost()))
	requireGuarded()
	require.NoError(t, oldTraces.Shutdown(ctx))

	metrics := createMetrics()
	requireNoGuard(metrics)
	require.NoError(t, oldMetrics.Shutdown(ctx))
	traces := createTraces()
	require.NoError(t, metrics.Start(ctx, componenttest.NewNopHost()))
	require.NoError(t, traces.Start(ctx, componenttest.NewNopHost()))
	requireGuarded()
	require.NoError(t, traces.Shutdown(ctx))
	require.NoError(t, metrics.Shutdown(ctx))

	metrics = createMetrics()
	requireNoGuard(metrics)
	require.NoError(t, metrics.Start(ctx, componenttest.NewNopHost()))
	require.NoError(t, metrics.Shutdown(ctx))
}

// The upstream receiver starts, and serves every signal created from its config,
// although one of the signals has already shut down.
func TestNewFactoryGuardsReceiverStartedAfterShutdownOfOneSignal(t *testing.T) {
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	httpCfg := cfg.Protocols.HTTP.GetOrInsertDefault()
	settings := receivertest.NewNopSettings(factory.Type())
	traces, err := factory.CreateTraces(context.Background(), settings, cfg, consumertest.NewNop())
	require.NoError(t, err)
	metrics, err := factory.CreateMetrics(context.Background(), settings, cfg, consumertest.NewNop())
	require.NoError(t, err)
	require.NoError(t, traces.Shutdown(context.Background()))

	var middlewares []component.ID
	metrics.(*guardedComponent).Component = &testComponent{start: func(context.Context, component.Host) error {
		middlewares = middlewareIDs(httpCfg.ServerConfig.Middlewares)
		return nil
	}}
	require.NoError(t, metrics.Start(context.Background(), componenttest.NewNopHost()))
	assert.Equal(t, []component.ID{traceguard.ID}, middlewares)
}

func TestHTTPConfig(t *testing.T) {
	cfg := enabledConfig()
	httpCfg := cfg.Protocols.HTTP.Get()
	httpCfg.TracesURLPath = "/traces"
	httpCfg.MetricsURLPath = "/metrics"
	httpCfg.LogsURLPath = "/logs"
	assert.Equal(t, traceguard.HTTPConfig{
		TracesURLPath: "/traces",
		OtherURLPaths: []string{"/metrics", "/logs"},
	}, httpConfig(cfg, signalTraces|signalMetrics|signalLogs))

	cfg.Protocols.HTTP = configoptional.None[impl.HTTPConfig]()
	assert.Equal(t, traceguard.HTTPConfig{}, httpConfig(cfg, signalTraces|signalMetrics))
}

func TestNewFactoryRejectsInvalidRoutesAtStart(t *testing.T) {
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*impl.Config)
	httpCfg := cfg.Protocols.HTTP.GetOrInsertDefault()
	httpCfg.ServerConfig.NetAddr.Endpoint = availableLocalAddress(t)
	httpCfg.TracesURLPath = "/v1/{traces"
	traces, err := factory.CreateTraces(context.Background(), receivertest.NewNopSettings(factory.Type()), cfg, consumertest.NewNop())
	require.NoError(t, err)
	err = traces.Start(context.Background(), componenttest.NewNopHost())
	require.ErrorContains(t, err, "invalid OTLP HTTP route")
	require.NoError(t, traces.Shutdown(context.Background()))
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
	factory := wrapFactory(base, component.MustNewID("private_trace_guard"), func(traceguard.HTTPConfig) (component.Component, error) {
		return &testComponent{}, nil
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
		func(traceguard.HTTPConfig) (component.Component, error) { return &testComponent{}, nil },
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
	released := false
	wrapped := &guardedComponent{
		Component:    baseComponent,
		config:       enabledConfig(),
		middlewareID: guardID,
		middleware:   func() (component.Component, error) { return guard, nil },
		release:      func() { released = true },
	}

	require.NoError(t, wrapped.Start(context.Background(), baseHost))
	require.NotNil(t, startedWith)
	assert.Same(t, guard, startedWith.GetExtensions()[guardID])

	wrapped.middleware = func() (component.Component, error) { return nil, nil }
	require.NoError(t, wrapped.Start(context.Background(), baseHost))
	assert.Same(t, baseHost, startedWith)

	errMiddleware := errors.New("bad route")
	startedWith = nil
	wrapped.middleware = func() (component.Component, error) { return nil, errMiddleware }
	require.ErrorIs(t, wrapped.Start(context.Background(), baseHost), errMiddleware)
	assert.Nil(t, startedWith)

	require.NoError(t, wrapped.Shutdown(context.Background()))
	assert.True(t, released)
}

func TestGuardedComponentPropagatesErrors(t *testing.T) {
	errStart, errShutdown := errors.New("cannot start"), errors.New("cannot shut down")
	wrapped := &guardedComponent{
		Component: struct {
			component.StartFunc
			component.ShutdownFunc
		}{
			StartFunc:    func(context.Context, component.Host) error { return errStart },
			ShutdownFunc: func(context.Context) error { return errShutdown },
		},
		middleware: func() (component.Component, error) { return nil, nil },
		release:    func() {},
	}
	require.ErrorIs(t, wrapped.Start(context.Background(), componenttest.NewNopHost()), errStart)
	require.ErrorIs(t, wrapped.Shutdown(context.Background()), errShutdown)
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

func TestWrappedFactoryRetryAfterFailedCreation(t *testing.T) {
	upstream := impl.NewFactory().(xreceiver.Factory)
	errCreate := errors.New("cannot create")
	attempts := 0
	base := xreceiver.NewFactory(
		upstream.Type(),
		upstream.CreateDefaultConfig,
		xreceiver.WithTraces(
			func(ctx context.Context, set receiver.Settings, cfg component.Config, next consumer.Traces) (receiver.Traces, error) {
				attempts++
				if attempts == 1 {
					return nil, errCreate
				}
				return upstream.CreateTraces(ctx, set, cfg, next)
			},
			upstream.TracesStability(),
		),
		xreceiver.WithMetrics(upstream.CreateMetrics, upstream.MetricsStability()),
	)
	factory := wrapFactory(base, component.MustNewID("private_trace_guard"), func(traceguard.HTTPConfig) (component.Component, error) {
		return &testComponent{}, nil
	})
	cfg := enabledConfig()
	settings := receivertest.NewNopSettings(factory.Type())

	_, err := factory.CreateTraces(context.Background(), settings, cfg, consumertest.NewNop())
	require.ErrorIs(t, err, errCreate)
	metrics, err := factory.CreateMetrics(context.Background(), settings, cfg, consumertest.NewNop())
	require.NoError(t, err)
	middleware, err := metrics.(*guardedComponent).middleware()
	require.NoError(t, err)
	assert.Nil(t, middleware)

	traces, err := factory.CreateTraces(context.Background(), settings, cfg, consumertest.NewNop())
	require.NoError(t, err)
	middleware, err = traces.(*guardedComponent).middleware()
	require.NoError(t, err)
	assert.NotNil(t, middleware)
	require.NoError(t, traces.Shutdown(context.Background()))
}
