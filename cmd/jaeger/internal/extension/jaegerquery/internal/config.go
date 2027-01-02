// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"errors"
	"fmt"
	"math"
	"time"

	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/featuregate"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/ports"
)

type UIConfig struct {
	// ConfigFile is the path to a configuration file for the UI.
	ConfigFile string `mapstructure:"config_file" valid:"optional"`
	// AssetsPath is the path for the static assets for the UI (https://github.com/uber/jaeger-ui).
	// It is either a directory or the assets.tar.gz published with a jaeger-ui release.
	AssetsPath string `mapstructure:"assets_path" valid:"optional" `
	// LogAccess tells static handler to log access to static assets, useful in debugging.
	LogAccess bool `mapstructure:"log_access" valid:"optional"`
}

// DefaultOTLPProxyTarget is the loopback endpoint of the bundled OTel-collector
// OTLP HTTP receiver.
const DefaultOTLPProxyTarget = "http://127.0.0.1:4318"

// OTLPProxyConfig mounts an HTTP reverse proxy at `<basePath>/api/otlp/v1/*`
// that strips the `/api/otlp` prefix and forwards to Target. Intended for
// same-origin browser telemetry from the SPA — POSTs to the query port
// avoid the CORS preflight a cross-port OTLP receiver would need.
type OTLPProxyConfig struct {
	// Target is the base URL of the OTLP HTTP receiver to forward to.
	Target string `mapstructure:"target" valid:"required"`
}

func (c *OTLPProxyConfig) Validate() error {
	if c.Target == "" {
		return errors.New("otlp_proxy.target is required")
	}
	return nil
}

// QueryOptions holds configuration for query service shared with jaeger-v2
type QueryOptions struct {
	// BasePath is the base path for all HTTP routes.
	BasePath string `mapstructure:"base_path"`
	// UIConfig contains configuration related to the Jaeger UIConfig.
	UIConfig UIConfig `mapstructure:"ui"`
	// BearerTokenPropagation activate/deactivate bearer token propagation to storage.
	BearerTokenPropagation bool `mapstructure:"bearer_token_propagation"`
	// HeaderForwarding lists additional request headers to extract and forward to the storage backend.
	HeaderForwarding []headerforwarding.ForwardedHeader `mapstructure:"header_forwarding"`
	// TenancyLegacy is the legacy multi_tenancy block of this component. The
	// block of the jaeger_storage extension replaces it (RFC 0024).
	TenancyLegacy tenancy.Options `mapstructure:"multi_tenancy"`
	// MaxClockSkewAdjust is the maximum duration by which jaeger-query will adjust a span.
	MaxClockSkewAdjust time.Duration `mapstructure:"max_clock_skew_adjust"  valid:"optional"`
	// LegacyMaxTraceSize is the old name of MaxSpansPerTrace. It has no value unless the
	// configuration sets max_trace_size, so ResolvedMaxSpansPerTrace can tell it apart from the default.
	LegacyMaxTraceSize configoptional.Optional[int] `mapstructure:"max_trace_size"`
	// MaxSpansPerTrace is the maximum number of spans allowed per trace. It has no value unless the
	// configuration sets it, and ResolvedMaxSpansPerTrace applies DefaultMaxSpansPerTrace otherwise.
	// A larger trace is truncated. querysvc.QueryServiceOptions.MaxSpansPerTrace says for which loads.
	MaxSpansPerTrace configoptional.Optional[uint] `mapstructure:"max_spans_per_trace"`
	// MaxTraceIDsPerQuery is the maximum number of trace IDs in one call of GetTraces of the query
	// service. A call with more trace IDs is refused.
	MaxTraceIDsPerQuery int `mapstructure:"max_trace_ids_per_query"`
	// RequestTimeout is the maximum duration of one request to the query API over HTTP or gRPC.
	// A client can set a shorter deadline for its request but not a longer one.
	RequestTimeout time.Duration `mapstructure:"request_timeout"`
	// EnableTracing determines whether traces will be emitted by jaeger-query.
	EnableTracing bool `mapstructure:"enable_tracing"`
	// HTTP holds the HTTP configuration that the query service uses to serve requests.
	HTTP confighttp.ServerConfig `mapstructure:"http"`
	// GRPC holds the GRPC configuration that the query service uses to serve requests.
	GRPC configgrpc.ServerConfig `mapstructure:"grpc"`
	// AI holds configuration related to Jaeger AI gateway integration.
	AI configoptional.Optional[jaegerai.Config] `mapstructure:"ai"`
	// OTLPProxy, when present, mounts an OTLP HTTP reverse proxy — see OTLPProxyConfig.
	OTLPProxy configoptional.Optional[OTLPProxyConfig] `mapstructure:"otlp_proxy"`
}

// DefaultMaxSpansPerTrace is the limit on the spans of a trace when neither key is set.
const DefaultMaxSpansPerTrace = 100000

// DefaultRequestTimeout is the maximum duration of a request when request_timeout is not set.
const DefaultRequestTimeout = 60 * time.Second

func DefaultQueryOptions() QueryOptions {
	return QueryOptions{
		MaxClockSkewAdjust:  0, // disabled by default
		MaxTraceIDsPerQuery: querysvc.DefaultMaxTraceIDsPerQuery,
		RequestTimeout:      DefaultRequestTimeout,
		AI: configoptional.Default(jaegerai.Config{
			AgentURL:            jaegerai.DefaultAgentURL,
			MaxRequestBodySize:  jaegerai.DefaultMaxRequestBodySize,
			HealthCheckInterval: jaegerai.DefaultHealthCheckInterval,
			HealthCheckTimeout:  jaegerai.DefaultHealthCheckTimeout,
		}),
		OTLPProxy: configoptional.Default(OTLPProxyConfig{
			Target: DefaultOTLPProxyTarget,
		}),
		HTTP: confighttp.ServerConfig{
			NetAddr: confignet.AddrConfig{
				Endpoint:  ports.PortToHostPort(ports.QueryHTTP),
				Transport: confignet.TransportTypeTCP,
			},
		},
		GRPC: configgrpc.ServerConfig{
			NetAddr: confignet.AddrConfig{
				Endpoint:  ports.PortToHostPort(ports.QueryGRPC),
				Transport: confignet.TransportTypeTCP,
			},
		},
	}
}

// RejectLegacyMaxTraceSizeGate rejects max_trace_size when it is enabled, as
// RejectLegacyLocationsGate does for the legacy multi_tenancy blocks.
var RejectLegacyMaxTraceSizeGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.query.rejectLegacyMaxTraceSize",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription("max_trace_size is deprecated; switch to max_spans_per_trace."),
)

// RequireMaxSpansPerTraceGate rejects an explicit max_spans_per_trace of 0 when it is
// enabled. Without the gate, an explicit 0 means no limit on the spans of a trace. An omitted
// max_spans_per_trace keeps the default limit either way. max_trace_size is not checked, so a
// legacy 0 keeps meaning no limit while the legacy key is accepted.
var RequireMaxSpansPerTraceGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.query.requireMaxSpansPerTrace",
	featuregate.StageBeta,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription("Rejects a max_spans_per_trace of 0."),
)

// ResolvedMaxSpansPerTrace returns max_spans_per_trace when it is set, then
// max_trace_size when it is set, and DefaultMaxSpansPerTrace otherwise.
func (c *QueryOptions) ResolvedMaxSpansPerTrace() int {
	if v := c.MaxSpansPerTrace.Get(); v != nil {
		return int(*v)
	}
	if v := c.LegacyMaxTraceSize.Get(); v != nil {
		return *v
	}
	return DefaultMaxSpansPerTrace
}

// ValidateMaxTraceIDsPerQuery fails when max_trace_ids_per_query is not above 0, for the reason
// that ValidateRequestTimeout gives.
func ValidateMaxTraceIDsPerQuery(c *QueryOptions) error {
	if c.MaxTraceIDsPerQuery <= 0 {
		return fmt.Errorf("max_trace_ids_per_query must be above 0, got %d", c.MaxTraceIDsPerQuery)
	}
	return nil
}

// ValidateRequestTimeout fails when request_timeout is not above 0, because every limit of a
// service must always be in effect (RFC 0026, section 3).
func ValidateRequestTimeout(c *QueryOptions) error {
	if c.RequestTimeout <= 0 {
		return fmt.Errorf("request_timeout must be above 0, got %s", c.RequestTimeout)
	}
	return nil
}

// ValidateMaxSpansPerTrace fails when both keys are set, when max_trace_size
// is set while RejectLegacyMaxTraceSizeGate is enabled, and when the resolved
// max_spans_per_trace is 0 while RequireMaxSpansPerTraceGate is enabled, and when
// max_spans_per_trace is larger than the int that ResolvedMaxSpansPerTrace returns.
func ValidateMaxSpansPerTrace(c *QueryOptions) error {
	if v := c.MaxSpansPerTrace.Get(); v != nil && *v > math.MaxInt {
		return fmt.Errorf("max_spans_per_trace must not exceed %d", math.MaxInt)
	}
	if c.MaxSpansPerTrace.HasValue() && c.LegacyMaxTraceSize.HasValue() {
		return fmt.Errorf(
			"max_spans_per_trace and max_trace_size cannot both be set: remove max_trace_size, "+
				"which max_spans_per_trace replaces (feature gate %s)",
			RejectLegacyMaxTraceSizeGate.ID(),
		)
	}
	if c.LegacyMaxTraceSize.HasValue() && RejectLegacyMaxTraceSizeGate.IsEnabled() {
		return fmt.Errorf(
			"max_trace_size is not accepted: use max_spans_per_trace instead, "+
				"or disable the feature gate %s",
			RejectLegacyMaxTraceSizeGate.ID(),
		)
	}
	if v := c.MaxSpansPerTrace.Get(); v != nil && *v == 0 && RequireMaxSpansPerTraceGate.IsEnabled() {
		return fmt.Errorf(
			"max_spans_per_trace must be set to a value above 0, "+
				"or temporarily disable the feature gate %s",
			RequireMaxSpansPerTraceGate.ID(),
		)
	}
	return nil
}
