// Copyright (c) 2019,2020 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/confighttp/xconfighttp"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/auth/bearertoken"
	"github.com/jaegertracing/jaeger/internal/closers"
	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/recoveryhandler"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

const apiV2QueryServiceName = "jaeger.api_v2.QueryService"

// disableAPIV2QueryServiceGate retires the gRPC service jaeger.api_v2.QueryService, which
// duplicates jaeger.api_v3.QueryService in the original Jaeger data model. It is on by default,
// so that a client that still calls the service fails before the code of the service is deleted,
// while the operator can still serve the service again by disabling the gate.
var disableAPIV2QueryServiceGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.query.disableApiV2QueryService",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled (the default), the jaeger_query extension does not serve the deprecated "+
			"gRPC service "+apiV2QueryServiceName+", and a call to it fails with the gRPC "+
			"status Unimplemented; use jaeger.api_v3.QueryService instead, and the HTTP "+
			"endpoint POST /api/archive/{trace-id} in place of ArchiveTrace, which has no "+
			"api_v3 gRPC call. Disable the gate to "+
			"serve the service again, with a deprecation warning in the log at startup. The "+
			"service and the option to disable this gate are planned for removal no earlier "+
			"than March 2027.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/pull/10575"),
)

// Server runs HTTP, Mux and a grpc server
type Server struct {
	queryOptions *QueryOptions
	grpcConn     net.Listener
	httpConn     net.Listener
	grpcServer   *grpc.Server
	httpServer   *httpServer
	bgFinished   sync.WaitGroup
	telset       telemetry.Settings
}

// NewServer creates and initializes Server.
func NewServer(
	ctx context.Context,
	querySvc *querysvc.QueryService,
	metricsQuerySvc metricstore.Reader,
	options *QueryOptions,
	backendCaps BackendCapabilityProvider,
	tm *tenancy.Manager,
	telset telemetry.Settings,
) (*Server, error) {
	_, httpPort, err := net.SplitHostPort(options.HTTP.NetAddr.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid HTTP server host:port: %w", err)
	}
	_, grpcPort, err := net.SplitHostPort(options.GRPC.NetAddr.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid gRPC server host:port: %w", err)
	}
	separatePorts := grpcPort != httpPort || grpcPort == "0" || httpPort == "0"

	if (options.HTTP.TLS.HasValue() || options.GRPC.TLS.HasValue()) && !separatePorts {
		return nil, errors.New("server with TLS enabled can not use same host ports for gRPC and HTTP.  Use dedicated HTTP and gRPC host ports instead")
	}

	grpcServer, err := createGRPCServer(ctx, options, tm, telset)
	if err != nil {
		return nil, err
	}
	registerGRPCHandlers(grpcServer, querySvc, telset)
	httpServer, err := createHTTPServer(ctx, querySvc, metricsQuerySvc, options, backendCaps, tm, telset)
	if err != nil {
		return nil, err
	}

	return &Server{
		queryOptions: options,
		grpcServer:   grpcServer,
		httpServer:   httpServer,
		telset:       telset,
	}, nil
}

func registerGRPCHandlers(
	server *grpc.Server,
	querySvc *querysvc.QueryService,
	telset telemetry.Settings,
) {
	reflection.Register(server)
	healthServer := health.NewServer()

	if !disableAPIV2QueryServiceGate.IsEnabled() {
		telset.Logger.Warn("The gRPC service jaeger.api_v2.QueryService is deprecated and will be removed. Please move its clients to jaeger.api_v3.QueryService and then stop disabling the feature gate jaeger.query.disableApiV2QueryService.")
		handler := NewGRPCHandler(querySvc, GRPCHandlerOptions{Logger: telset.Logger})
		api_v2.RegisterQueryServiceServer(server, handler)
		healthServer.SetServingStatus(apiV2QueryServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
	}
	api_v3.RegisterQueryServiceServer(server, &apiv3.Handler{QueryService: querySvc})
	api_v3.RegisterCapabilitiesServer(server, &apiv3.CapabilitiesHandler{QueryService: querySvc})

	healthServer.SetServingStatus("jaeger.api_v2.metrics.MetricsQueryService", grpc_health_v1.HealthCheckResponse_SERVING)
	healthServer.SetServingStatus("jaeger.api_v3.QueryService", grpc_health_v1.HealthCheckResponse_SERVING)
	healthServer.SetServingStatus("jaeger.api_v3.Capabilities", grpc_health_v1.HealthCheckResponse_SERVING)

	grpc_health_v1.RegisterHealthServer(server, healthServer)
}

func createGRPCServer(
	ctx context.Context,
	options *QueryOptions,
	tm *tenancy.Manager,
	telset telemetry.Settings,
) (*grpc.Server, error) {
	var grpcOpts []configgrpc.ToServerOption
	// Recovery comes first so that it also covers the interceptors after it.
	unaryInterceptors := []grpc.UnaryServerInterceptor{
		recoveryhandler.NewUnaryServerInterceptor(telset.Logger),
		bearertoken.NewUnaryServerInterceptor(),
	}
	streamInterceptors := []grpc.StreamServerInterceptor{
		recoveryhandler.NewStreamServerInterceptor(telset.Logger),
		bearertoken.NewStreamServerInterceptor(),
	}

	if tm.Enabled {
		unaryInterceptors = append(unaryInterceptors, tenancy.NewGuardingUnaryInterceptor(tm))
		streamInterceptors = append(streamInterceptors, tenancy.NewGuardingStreamInterceptor(tm)) //nolint:contextcheck // The context is handled by the interceptors.
	}

	//nolint:contextcheck // The context is handled by the interceptors
	if len(options.HeaderForwarding) > 0 {
		unaryInterceptors = append(unaryInterceptors, headerforwarding.NewUnaryServerInterceptor(options.HeaderForwarding))
		streamInterceptors = append(streamInterceptors, headerforwarding.NewStreamServerInterceptor(options.HeaderForwarding))
	}

	unaryInterceptors = append(unaryInterceptors, newTimeoutUnaryInterceptor(options.RequestTimeout))
	streamInterceptors = append(streamInterceptors, newTimeoutStreamInterceptor(options.RequestTimeout)) //nolint:contextcheck // The context is handled by the interceptors.

	grpcOpts = append(
		grpcOpts,
		configgrpc.WithGrpcServerOption(grpc.ChainUnaryInterceptor(unaryInterceptors...)),
		configgrpc.WithGrpcServerOption(grpc.ChainStreamInterceptor(streamInterceptors...)),
	)
	var extensions map[component.ID]component.Component
	if telset.Host != nil {
		extensions = telset.Host.GetExtensions()
	}
	return options.GRPC.ToServer(
		ctx,
		extensions,
		component.TelemetrySettings{
			Logger:         telset.Logger,
			TracerProvider: telset.TracerProvider,
			MeterProvider:  telset.MeterProvider,
		},
		grpcOpts...,
	)
}

type httpServer struct {
	*http.Server
	// closers are the components initRouter mounts that own resources past a
	// single request: the static assets handler, the AI gateway's MCP sessions,
	// and whatever is mounted next. They shut down with the query server instead
	// of being left to process exit.
	closers closers.Closers
}

var _ io.Closer = (*httpServer)(nil)

// initRouter returns, alongside the handler, the closers for everything it mounted
// that outlives a request; the caller owns closing them (see httpServer.closers).
func initRouter(
	ctx context.Context,
	querySvc *querysvc.QueryService,
	metricsQuerySvc metricstore.Reader,
	queryOpts *QueryOptions,
	backendCaps BackendCapabilityProvider,
	tenancyMgr *tenancy.Manager,
	telset telemetry.Settings,
) (http.Handler, closers.Closers, error) {
	apiHandlerOptions := []HandlerOption{
		HandlerOptions.Logger(telset.Logger),
		HandlerOptions.Tracer(telset.TracerProvider),
		HandlerOptions.MetricsQueryService(metricsQuerySvc),
		HandlerOptions.BasePath(queryOpts.BasePath),
	}

	apiHandler := NewAPIHandler(
		querySvc,
		apiHandlerOptions...,
	)
	r := http.NewServeMux()
	var cs closers.Closers

	queryRoutes := &timeoutRouteRegistrar{
		mux:     r,
		timeout: queryOpts.RequestTimeout,
	}
	(&apiv3.HTTPGateway{
		QueryService: querySvc,
		Logger:       telset.Logger,
		Tracer:       telset.TracerProvider,
		BasePath:     queryOpts.BasePath,
	}).RegisterRoutes(queryRoutes)

	apiHandler.RegisterRoutes(queryRoutes)

	// Register a 404 handler for unmatched /api routes before the static catch-all handler.
	// This prevents the static handler from serving index.html for non-existent API endpoints.
	apiNotFoundPattern := "/api/"
	if queryOpts.BasePath != "" && queryOpts.BasePath != "/" {
		apiNotFoundPattern = queryOpts.BasePath + apiNotFoundPattern
	}

	if queryOpts.AI.HasValue() {
		aiRoutes, err := jaegerai.Register(ctx, r, jaegerai.RegisterParams{
			Config:       queryOpts.AI.Get(),
			BasePath:     queryOpts.BasePath,
			HTTPEndpoint: queryOpts.HTTP.NetAddr.Endpoint,
			TLSEnabled:   queryOpts.HTTP.TLS.HasValue(),
			QueryService: querySvc,
			Tenancy:      tenancyMgr,
			Telemetry:    telset,
			// Origins the operator already lets the UI call from, so the chat
			// endpoint's cross-origin check does not lock them out.
			TrustedOrigins: corsAllowedOrigins(queryOpts.HTTP),
		})
		if err != nil {
			return nil, nil, errors.Join(err, cs.Close())
		}
		cs = append(cs, aiRoutes)
		// The chat panel is offered only to a caller the ai.auth authenticator
		// admits, so the UI hides it from everyone else instead of showing a panel
		// whose first request would be refused.
		next := backendCaps
		backendCaps = func(r *http.Request) BackendCapabilities {
			caps := next(r)
			caps.AIAssistant = caps.AIAssistant && aiRoutes.Admits(r)
			return caps
		}
	}

	if queryOpts.OTLPProxy.HasValue() {
		if err := registerOTLPProxy(r, queryOpts, telset); err != nil {
			return nil, nil, errors.Join(err, cs.Close())
		}
	}

	r.HandleFunc(apiNotFoundPattern, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "404 page not found", http.StatusNotFound)
	})

	cs = append(cs, RegisterStaticHandler(r, telset.Logger, queryOpts, backendCaps))

	// MUST wrap the mux directly: nothing may be inserted between the two, or the pattern
	// the mux records becomes invisible again. The wrappers below go on top of this one.
	handler := routeTagHandler(queryOpts.BasePath, r)
	if queryOpts.BearerTokenPropagation {
		handler = bearertoken.PropagationHandler(telset.Logger, handler)
	}
	if len(queryOpts.HeaderForwarding) > 0 {
		handler = headerforwarding.HTTPServerMiddleware(queryOpts.HeaderForwarding, handler)
	}
	if tenancyMgr.Enabled {
		handler = tenancy.ExtractTenantHTTPHandler(tenancyMgr, handler)
	}
	handler = traceResponseHandler(handler)
	return handler, cs, nil
}

func otlpProxyPathPrefix(basePath string) string {
	prefix := "/api/otlp"
	if basePath != "" && basePath != "/" {
		prefix = basePath + prefix
	}
	return prefix
}

func otelFilterFunc(basePath string) func(*http.Request) bool {
	prefixes := []string{
		path.Join("/", basePath, "static"),
		otlpProxyPathPrefix(basePath),
	}
	return func(r *http.Request) bool {
		for _, p := range prefixes {
			if strings.HasPrefix(r.URL.Path, p) {
				return false
			}
		}
		return true
	}
}

func registerOTLPProxy(r *http.ServeMux, queryOpts *QueryOptions, telset telemetry.Settings) error {
	cfg := queryOpts.OTLPProxy.Get()
	target, err := url.Parse(cfg.Target)
	if err != nil {
		return fmt.Errorf("invalid OTLP proxy target %q: %w", cfg.Target, err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	prefix := otlpProxyPathPrefix(queryOpts.BasePath)
	instrumented := otelhttp.NewHandler(
		http.StripPrefix(prefix, proxy),
		"otlp.proxy",
		otelhttp.WithTracerProvider(nooptrace.NewTracerProvider()),
		otelhttp.WithMeterProvider(telset.MeterProvider),
	)
	r.Handle(prefix+"/v1/", instrumented)
	telset.Logger.Info("OTLP proxy registered",
		zap.String("path_prefix", prefix+"/v1/"),
		zap.String("target", cfg.Target))
	return nil
}

func createHTTPServer(
	ctx context.Context,
	querySvc *querysvc.QueryService,
	metricsQuerySvc metricstore.Reader,
	queryOpts *QueryOptions,
	backendCaps BackendCapabilityProvider,
	tm *tenancy.Manager,
	telset telemetry.Settings,
) (*httpServer, error) {
	handler, cs, err := initRouter(ctx, querySvc, metricsQuerySvc, queryOpts, backendCaps, tm, telset)
	if err != nil {
		return nil, err
	}
	handler = recoveryhandler.NewRecoveryHandler(telset.Logger, true)(handler)
	var extensions map[component.ID]component.Component
	if telset.Host != nil {
		extensions = telset.Host.GetExtensions()
	}
	hs, err := queryOpts.HTTP.ToServer(
		ctx,
		extensions,
		component.TelemetrySettings{
			Logger:         telset.Logger,
			TracerProvider: telset.TracerProvider,
			MeterProvider:  telset.MeterProvider,
		},
		handler,
		xconfighttp.WithOtelHTTPOptions(
			otelhttp.WithFilter(otelFilterFunc(queryOpts.BasePath)),
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
				return spanNameForRoute(routeFromPattern(r.Pattern), queryOpts.BasePath)
			}),
		),
	)
	if err != nil {
		return nil, errors.Join(err, cs.Close())
	}
	server := &httpServer{
		Server:  hs,
		closers: cs,
	}

	return server, nil
}

func (hS httpServer) Close() error {
	return errors.Join(hS.Server.Close(), hS.closers.Close())
}

// Shutdown gracefully stops the HTTP server, letting in-flight requests finish
// until ctx is done. If ctx expires first, it force-closes the remaining
// connections instead of waiting for handlers that may ignore cancellation.
func (hS httpServer) Shutdown(ctx context.Context) error {
	err := hS.Server.Shutdown(ctx)
	if err != nil {
		err = errors.Join(err, hS.Server.Close())
	}
	return errors.Join(err, hS.closers.Close())
}

// initListener initialises listeners of the server
func (s *Server) initListener(ctx context.Context) error {
	var err error
	s.grpcConn, err = s.queryOptions.GRPC.NetAddr.Listen(ctx)
	if err != nil {
		return err
	}

	s.httpConn, err = s.queryOptions.HTTP.ToListener(ctx)
	if err != nil {
		return err
	}
	s.telset.Logger.Info(
		"Query server started",
		zap.String("http_addr", s.HTTPAddr()),
		zap.String("grpc_addr", s.GRPCAddr()),
	)
	return nil
}

// Start http and gRPC servers concurrently
func (s *Server) Start(ctx context.Context) error {
	err := s.initListener(ctx)
	if err != nil {
		return fmt.Errorf("query server failed to initialize listener: %w", err)
	}

	var httpPort int
	if port, err := getPortForAddr(s.httpConn.Addr()); err == nil {
		httpPort = port
	}

	var grpcPort int
	if port, err := getPortForAddr(s.grpcConn.Addr()); err == nil {
		grpcPort = port
	}

	s.bgFinished.Go(func() {
		s.telset.Logger.Info("Starting HTTP server", zap.Int("port", httpPort), zap.String("addr", s.queryOptions.HTTP.NetAddr.Endpoint))
		err := s.httpServer.Serve(s.httpConn)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.telset.Logger.Error("Could not start HTTP server", zap.Error(err))
			s.telset.ReportStatus(componentstatus.NewFatalErrorEvent(err))
			return
		}
		s.telset.Logger.Info("HTTP server stopped", zap.Int("port", httpPort), zap.String("addr", s.queryOptions.HTTP.NetAddr.Endpoint))
	})

	// Start GRPC server concurrently
	s.bgFinished.Go(func() {
		s.telset.Logger.Info("Starting GRPC server", zap.Int("port", grpcPort), zap.String("addr", s.queryOptions.GRPC.NetAddr.Endpoint))

		err := s.grpcServer.Serve(s.grpcConn)
		if err != nil {
			s.telset.Logger.Error("Could not start GRPC server", zap.Error(err))
			s.telset.ReportStatus(componentstatus.NewFatalErrorEvent(err))
			return
		}
		s.telset.Logger.Info("GRPC server stopped", zap.Int("port", grpcPort), zap.String("addr", s.queryOptions.GRPC.NetAddr.Endpoint))
	})
	return nil
}

func (s *Server) HTTPAddr() string {
	return s.httpConn.Addr().String()
}

func (s *Server) GRPCAddr() string {
	return s.grpcConn.Addr().String()
}

// Shutdown gracefully stops the HTTP and gRPC servers, letting in-flight
// requests finish until ctx is done. If ctx expires first, it force-closes the
// remaining connections.
func (s *Server) Shutdown(ctx context.Context) error {
	var errs []error

	// Start draining gRPC before waiting on HTTP so both servers stop accepting
	// new work immediately and share the same shutdown deadline.
	s.telset.Logger.Info("Stopping gRPC server")
	grpcStopped := make(chan struct{})
	go func() {
		defer close(grpcStopped)
		s.grpcServer.GracefulStop()
	}()

	s.telset.Logger.Info("Shutting down HTTP server")
	if err := s.httpServer.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("failed to gracefully shut down HTTP server: %w", err))
	}

	if err := s.waitForGRPCStop(ctx, grpcStopped); err != nil {
		errs = append(errs, fmt.Errorf("failed to gracefully stop gRPC server: %w", err))
	}

	s.bgFinished.Wait()

	s.telset.Logger.Info("Server stopped")
	return errors.Join(errs...)
}

// waitForGRPCStop waits for an in-progress GracefulStop to finish. GracefulStop
// has no context support, so if ctx expires first it stops the server forcefully
// rather than waiting for a handler that may ignore cancellation.
func (s *Server) waitForGRPCStop(ctx context.Context, stopped <-chan struct{}) error {
	select {
	case <-stopped:
		return nil
	case <-ctx.Done():
		s.telset.Logger.Warn("Timed out waiting for in-flight gRPC requests, stopping the gRPC server",
			zap.Error(ctx.Err()))
		s.grpcServer.Stop()
		return ctx.Err()
	}
}

// Close stops HTTP, GRPC servers and closes the port listener.
func (s *Server) Close() error {
	var errs []error

	s.telset.Logger.Info("Closing HTTP server")
	if err := s.httpServer.Close(); err != nil {
		errs = append(errs, fmt.Errorf("failed to close HTTP server: %w", err))
	}

	s.telset.Logger.Info("Stopping gRPC server")
	s.grpcServer.Stop()

	s.bgFinished.Wait()

	s.telset.Logger.Info("Server stopped")
	return errors.Join(errs...)
}

// corsAllowedOrigins returns the CORS allowed_origins of the query HTTP server,
// or nil when CORS is not configured.
func corsAllowedOrigins(cfg confighttp.ServerConfig) []string {
	if cors := cfg.CORS.Get(); cors != nil {
		return cors.AllowedOrigins
	}
	return nil
}
