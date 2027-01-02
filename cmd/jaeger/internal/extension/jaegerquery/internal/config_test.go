// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/confmap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestDefaultQueryOptions(t *testing.T) {
	qo := DefaultQueryOptions()
	require.Equal(t, ":16686", qo.HTTP.NetAddr.Endpoint)
	require.Equal(t, ":16685", qo.GRPC.NetAddr.Endpoint)
	require.EqualValues(t, "tcp", qo.GRPC.NetAddr.Transport)
	require.Equal(t, 60*time.Second, qo.RequestTimeout)
	require.False(t, qo.AI.HasValue())
	aiCfg := qo.AI.GetOrInsertDefault()
	require.NotNil(t, aiCfg)
	require.Equal(t, jaegerai.DefaultAgentURL, aiCfg.AgentURL)
	require.Equal(t, jaegerai.DefaultMaxRequestBodySize, aiCfg.MaxRequestBodySize)
	require.Equal(t, jaegerai.DefaultHealthCheckInterval, aiCfg.HealthCheckInterval)
	require.Equal(t, jaegerai.DefaultHealthCheckTimeout, aiCfg.HealthCheckTimeout)
	require.NoError(t, aiCfg.Validate())

	require.False(t, qo.OTLPProxy.HasValue())
	otlpCfg := qo.OTLPProxy.GetOrInsertDefault()
	require.NotNil(t, otlpCfg)
	require.Equal(t, DefaultOTLPProxyTarget, otlpCfg.Target)
	require.NoError(t, otlpCfg.Validate())
}

func TestOTLPProxyConfigValidate(t *testing.T) {
	require.NoError(t, (&OTLPProxyConfig{Target: DefaultOTLPProxyTarget}).Validate())
	require.EqualError(t, (&OTLPProxyConfig{Target: ""}).Validate(), "otlp_proxy.target is required")
}

func TestResolvedMaxSpansPerTrace(t *testing.T) {
	tests := []struct {
		name     string
		options  QueryOptions
		expected int
	}{
		{name: "neither key set", options: QueryOptions{}, expected: DefaultMaxSpansPerTrace},
		{name: "new key only", options: QueryOptions{MaxSpansPerTrace: configoptional.Some[uint](500)}, expected: 500},
		{name: "legacy key only", options: QueryOptions{LegacyMaxTraceSize: configoptional.Some(300)}, expected: 300},
		{name: "both keys set, new key wins", options: QueryOptions{MaxSpansPerTrace: configoptional.Some[uint](500), LegacyMaxTraceSize: configoptional.Some(300)}, expected: 500},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, tt.options.ResolvedMaxSpansPerTrace())
		})
	}
}

func TestValidateRequestTimeout(t *testing.T) {
	require.NoError(t, ValidateRequestTimeout(&QueryOptions{RequestTimeout: time.Nanosecond}))
	require.EqualError(t, ValidateRequestTimeout(&QueryOptions{}), "request_timeout must be above 0, got 0s")
	require.EqualError(t, ValidateRequestTimeout(&QueryOptions{RequestTimeout: -time.Second}), "request_timeout must be above 0, got -1s")
}

func TestValidateMaxSpansPerPage(t *testing.T) {
	require.NoError(t, ValidateMaxSpansPerPage(&QueryOptions{MaxSpansPerPage: 1}))
	require.EqualError(t, ValidateMaxSpansPerPage(&QueryOptions{}), "max_spans_per_page must be between 1 and 4294967295, got 0")
}

func TestValidateMaxTracesPerPage(t *testing.T) {
	require.NoError(t, ValidateMaxTracesPerPage(&QueryOptions{MaxTracesPerPage: 1}))
	require.EqualError(t, ValidateMaxTracesPerPage(&QueryOptions{}), "max_traces_per_page must be between 1 and 2147483647, got 0")
}

func TestValidateMaxSpansPerTrace(t *testing.T) {
	tests := []struct {
		name        string
		gateEnabled bool
		options     QueryOptions
		expectedErr string
	}{
		{name: "gate off, legacy key set", gateEnabled: false, options: QueryOptions{LegacyMaxTraceSize: configoptional.Some(300)}},
		{name: "gate on, new key only", gateEnabled: true, options: QueryOptions{MaxSpansPerTrace: configoptional.Some[uint](500)}},
		{name: "gate off, new key only", gateEnabled: false, options: QueryOptions{MaxSpansPerTrace: configoptional.Some[uint](500)}},
		{
			name:        "gate on, legacy key set",
			gateEnabled: true,
			options:     QueryOptions{LegacyMaxTraceSize: configoptional.Some(300)},
			expectedErr: "max_trace_size is not accepted: use max_spans_per_trace instead, or disable the feature gate jaeger.query.rejectLegacyMaxTraceSize",
		},
		{
			name:        "gate off, both keys set",
			gateEnabled: false,
			options:     QueryOptions{MaxSpansPerTrace: configoptional.Some[uint](500), LegacyMaxTraceSize: configoptional.Some(300)},
			expectedErr: "max_spans_per_trace and max_trace_size cannot both be set: remove max_trace_size, which max_spans_per_trace replaces (feature gate jaeger.query.rejectLegacyMaxTraceSize)",
		},
		{
			name:        "value above int range",
			gateEnabled: true,
			options:     QueryOptions{MaxSpansPerTrace: configoptional.Some(^uint(0))},
			expectedErr: fmt.Sprintf("max_spans_per_trace must not exceed %d", math.MaxInt),
		},
		{
			name:        "gate on, both keys set",
			gateEnabled: true,
			options:     QueryOptions{MaxSpansPerTrace: configoptional.Some[uint](500), LegacyMaxTraceSize: configoptional.Some(300)},
			expectedErr: "max_spans_per_trace and max_trace_size cannot both be set: remove max_trace_size, which max_spans_per_trace replaces (feature gate jaeger.query.rejectLegacyMaxTraceSize)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testutils.SetFeatureGate(t, RejectLegacyMaxTraceSizeGate, tt.gateEnabled)
			err := ValidateMaxSpansPerTrace(&tt.options)
			if tt.expectedErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.expectedErr)
		})
	}
}

func TestMaxSpansPerTraceRejectsNegative(t *testing.T) {
	var opts QueryOptions
	err := confmap.NewFromStringMap(map[string]any{"max_spans_per_trace": -1}).Unmarshal(&opts)
	require.Error(t, err)
}

func TestValidateRequireMaxSpansPerTrace(t *testing.T) {
	tests := []struct {
		name        string
		options     QueryOptions
		expectedErr string
	}{
		{
			name:        "explicit zero",
			options:     QueryOptions{MaxSpansPerTrace: configoptional.Some[uint](0)},
			expectedErr: "max_spans_per_trace must be set to a value above 0, or temporarily disable the feature gate jaeger.query.requireMaxSpansPerTrace",
		},
		{name: "no keys, default applies", options: QueryOptions{}},
		{name: "legacy zero keeps meaning no limit", options: QueryOptions{LegacyMaxTraceSize: configoptional.Some(0)}},
		{name: "new key only", options: QueryOptions{MaxSpansPerTrace: configoptional.Some[uint](500)}},
		{name: "legacy key only, reject gate off", options: QueryOptions{LegacyMaxTraceSize: configoptional.Some(300)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testutils.SetFeatureGate(t, RejectLegacyMaxTraceSizeGate, false)
			testutils.SetFeatureGate(t, RequireMaxSpansPerTraceGate, true)
			err := ValidateMaxSpansPerTrace(&tt.options)
			if tt.expectedErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.expectedErr)
		})
	}
}
