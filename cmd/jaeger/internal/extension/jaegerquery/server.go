// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery

import (
	"context"
	"fmt"
	"net/http"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/extension/extensioncapabilities"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	queryapp "github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai/aihealth"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/queryinterceptor"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/metricstore/disabled"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

var (
	_ extension.Extension             = (*server)(nil)
	_ extensioncapabilities.Dependent = (*server)(nil)
	_ Extension                       = (*server)(nil)
)

type server struct {
	config         *Config
	server         *queryapp.Server
	aiHealth       *aihealth.Checker
	telset         component.TelemetrySettings
	qs             *querysvc.QueryService
	tenancyManager *tenancy.Manager
}

func newServer(config *Config, otel component.TelemetrySettings) *server {
	return &server{
		config: config,
		telset: otel,
	}
}

// Dependencies implements extensioncapabilities.Dependent so the collector
// starts this extension after the ones it consumes: the jaegerstorage extension
// (for the trace reader), every configured query-interceptor extension, and the
// authenticator named by ai.auth. Listing them guarantees each one's own
// Start has run before jaeger-query begins serving, so an interceptor is ready
// when OnTraceQuery/OnTraceResult are invoked and the authenticator is ready
// when the first AI request arrives.
func (s *server) Dependencies() []component.ID {
	deps := make([]component.ID, 0, 2+len(s.config.QueryInterceptors))
	deps = append(deps, jaegerstorage.ID)
	deps = append(deps, s.config.QueryInterceptors...)
	if ai := s.config.AI.Get(); ai != nil {
		if auth := ai.Auth.Get(); auth != nil {
			deps = append(deps, auth.Config.AuthenticatorID)
		}
	}
	return deps
}

func (s *server) Start(ctx context.Context, host component.Host) error {
	telset := telemetry.FromOtelComponent(s.telset, host)
	if !s.config.EnableTracing {
		telset.TracerProvider = nooptrace.NewTracerProvider()
	}
	telset.Metrics = telset.Metrics.
		Namespace(metrics.NSOptions{Name: "jaeger"}).
		Namespace(metrics.NSOptions{Name: "query"})
	storageNames := []string{s.config.Storage.TracesPrimary}
	if archive := s.config.Storage.TracesArchive; archive != "" {
		storageNames = append(storageNames, archive)
	}
	tenancyOpts, err := jaegerstorage.GetTenancyOptionsWithFallback(host, s.config.TenancyLegacy, "jaeger_query", telset.Logger)
	if err != nil {
		return fmt.Errorf("cannot find tenancy options: %w", err)
	}
	tm := tenancy.NewManager(&tenancyOpts)
	// The storage extension ignores this call when its own block is enabled.
	if err := jaegerstorage.ConfigureTenancy(host, s.config.TenancyLegacy, storageNames...); err != nil {
		return fmt.Errorf("cannot configure storage tenancy: %w", err)
	}
	tf, err := jaegerstorage.GetTraceStoreFactory(s.config.Storage.TracesPrimary, host)
	if err != nil {
		return fmt.Errorf("cannot find factory for trace storage %s: %w", s.config.Storage.TracesPrimary, err)
	}
	traceReader, err := tf.CreateTraceReader()
	if err != nil {
		return fmt.Errorf("cannot create trace reader: %w", err)
	}

	interceptors, err := queryinterceptor.Resolve(host, s.config.QueryInterceptors)
	if err != nil {
		return fmt.Errorf("cannot resolve query interceptors: %w", err)
	}

	df, ok := tf.(depstore.Factory)
	if !ok {
		return fmt.Errorf("cannot find factory for dependency storage %s", s.config.Storage.TracesPrimary)
	}
	depReader, err := df.CreateDependencyReader()
	if err != nil {
		return fmt.Errorf("cannot create dependencies reader: %w", err)
	}

	opts := querysvc.QueryServiceOptions{
		MaxClockSkewAdjust: s.config.MaxClockSkewAdjust,
		MaxTraceSize:       s.config.MaxTraceSize,
		Interceptors:       interceptors,
	}
	if err := s.addArchiveStorage(&opts, host); err != nil {
		return err
	}
	qs := querysvc.NewQueryService(traceReader, depReader, opts)
	s.qs = qs

	mqs, err := s.createMetricReader(host)
	if err != nil {
		return err
	}

	s.tenancyManager = tm

	s.aiHealth = buildAIHealthChecker(&s.config.QueryOptions, telset.Logger)

	archiveStorage := opts.ArchiveTraceReader != nil && opts.ArchiveTraceWriter != nil
	metricsStorage := s.config.Storage.Metrics != ""
	backendCaps := func(r *http.Request) queryapp.BackendCapabilities {
		searchWithoutServiceName, err := qs.SearchWithoutServiceName(r.Context())
		if err != nil {
			searchWithoutServiceName = false
			telset.Logger.Info("Storage did not report its search capabilities; assuming baseline",
				zap.Error(err))
		}
		return queryapp.BackendCapabilities{
			ArchiveStorage:           archiveStorage,
			MetricsStorage:           metricsStorage,
			SearchWithoutServiceName: searchWithoutServiceName,
			AIAssistant:              s.aiHealth != nil && s.aiHealth.Current(),
		}
	}

	s.server, err = queryapp.NewServer(
		ctx,
		// TODO propagate healthcheck updates up to the collector's runtime
		qs,
		mqs,
		&s.config.QueryOptions,
		backendCaps,
		tm,
		telset,
	)
	if err != nil {
		return fmt.Errorf("could not create jaeger-query: %w", err)
	}

	if err := s.server.Start(ctx); err != nil {
		return fmt.Errorf("could not start jaeger-query: %w", err)
	}

	// Start the health checker only after the query server is up — a failed
	// server start (e.g. port bind error) returns an error from Start, and
	// the OTel collector does not call Shutdown in that case. Starting the
	// checker first would leak its goroutine forever. The checker is given a
	// fresh background context because the Start context is cancelled when
	// Start returns; Shutdown stops the checker explicitly.
	if s.aiHealth != nil {
		s.aiHealth.Start(context.Background()) //nolint:contextcheck // intentional: checker outlives Start ctx; Shutdown stops it.
	}

	return nil
}

// buildAIHealthChecker constructs an AI health checker when the operator opted in
// (jaeger_query.ai block present with a non-empty agent URL and a positive
// check interval). Returns nil when AI is disabled — there's nothing to
// check and the static handler advertises aiAssistant=false.
func buildAIHealthChecker(opts *queryapp.QueryOptions, logger *zap.Logger) *aihealth.Checker {
	if !opts.AI.HasValue() {
		logger.Info("AI Assistant disabled")
		return nil
	}
	aiCfg := opts.AI.Get() // cannot be nil when HasValue is true
	if aiCfg.AgentURL == "" {
		// MCP-only mode (ai.mcp without agent_url): there is no chat
		// sidecar to probe, so the health checker has nothing to do.
		logger.Info("AI Assistant health check disabled (no agent_url)")
		return nil
	}
	if aiCfg.HealthCheckInterval == 0 {
		logger.Info("AI Assistant health check disabled (health_check_interval=0)")
		return nil
	}
	return &aihealth.Checker{
		Check:    aihealth.NewACPCheck(aiCfg.AgentURL, aiCfg.AgentHeaders, logger),
		Interval: aiCfg.HealthCheckInterval,
		Timeout:  aiCfg.HealthCheckTimeout,
		Logger:   logger,
	}
}

func (s *server) addArchiveStorage(
	opts *querysvc.QueryServiceOptions,
	host component.Host,
) error {
	if s.config.Storage.TracesArchive == "" {
		s.telset.Logger.Info("Archive storage not configured")
		return nil
	}

	f, err := jaegerstorage.GetTraceStoreFactory(s.config.Storage.TracesArchive, host)
	if err != nil {
		return fmt.Errorf("cannot find traces archive storage factory: %w", err)
	}

	traceReader, traceWriter := s.initArchiveStorage(f)
	if traceReader == nil || traceWriter == nil {
		return nil
	}

	opts.ArchiveTraceReader = traceReader
	opts.ArchiveTraceWriter = traceWriter

	return nil
}

func (s *server) initArchiveStorage(f tracestore.Factory) (tracestore.Reader, tracestore.Writer) {
	reader, err := f.CreateTraceReader()
	if err != nil {
		s.telset.Logger.Error("Cannot init traces archive storage reader", zap.Error(err))
		return nil, nil
	}
	writer, err := f.CreateTraceWriter()
	if err != nil {
		s.telset.Logger.Error("Cannot init traces archive storage writer", zap.Error(err))
		return nil, nil
	}
	return reader, writer
}

func (s *server) createMetricReader(host component.Host) (metricstore.Reader, error) {
	if s.config.Storage.Metrics == "" {
		s.telset.Logger.Info("Metric storage not configured")
		return disabled.NewMetricsReader()
	}

	msf, err := jaegerstorage.GetMetricStorageFactory(s.config.Storage.Metrics, host)
	if err != nil {
		return nil, fmt.Errorf("cannot find metrics storage factory: %w", err)
	}

	metricsReader, err := msf.CreateMetricsReader()
	if err != nil {
		return nil, fmt.Errorf("cannot create metrics reader %w", err)
	}

	return metricsReader, nil
}

func (s *server) Shutdown(_ context.Context) error {
	if s.aiHealth != nil {
		s.aiHealth.Stop()
	}
	if s.server != nil {
		return s.server.Close()
	}
	return nil
}

// QueryService returns the v2 query service instance.
func (s *server) QueryService() *querysvc.QueryService {
	return s.qs
}

// TenancyManager returns the tenancy manager used by query endpoints.
func (s *server) TenancyManager() *tenancy.Manager {
	return s.tenancyManager
}
