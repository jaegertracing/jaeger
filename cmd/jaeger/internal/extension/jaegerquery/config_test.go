// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/confmap"

	queryapp "github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func Test_Validate(t *testing.T) {
	tests := []struct {
		name             string
		config           *Config
		expectedErr      string
		expectedBasePath string
	}{
		{
			name:        "Empty config",
			config:      &Config{},
			expectedErr: "Storage.TracesPrimary: non zero value required",
		},
		{
			name: "Non empty-config",
			config: &Config{
				QueryOptions: queryapp.QueryOptions{
					RequestTimeout:   queryapp.DefaultRequestTimeout,
					MaxSpansPerPage:  uint(querysvc.DefaultMaxSpansPerPage),
					MaxTracesPerPage: uint(querysvc.DefaultMaxTracesPerPage),
				},
				Storage: Storage{
					TracesPrimary: "some-storage",
				},
			},
			expectedErr: "",
		},
		{
			name: "BasePath no leading slash",
			config: &Config{
				QueryOptions: queryapp.QueryOptions{BasePath: "no-leading-slash"},
				Storage:      Storage{TracesPrimary: "some-storage"},
			},
			expectedErr: "invalid base_path",
		},
		{
			name: "BasePath trailing slash normalized",
			config: &Config{
				QueryOptions: queryapp.QueryOptions{
					BasePath:         "/jaeger/",
					RequestTimeout:   queryapp.DefaultRequestTimeout,
					MaxSpansPerPage:  uint(querysvc.DefaultMaxSpansPerPage),
					MaxTracesPerPage: uint(querysvc.DefaultMaxTracesPerPage),
				},
				Storage: Storage{TracesPrimary: "some-storage"},
			},
			expectedErr:      "",
			expectedBasePath: "/jaeger",
		},
		{
			name: "BasePath duplicate slashes rejected",
			config: &Config{
				QueryOptions: queryapp.QueryOptions{BasePath: "/jaeger//foo"},
				Storage:      Storage{TracesPrimary: "some-storage"},
			},
			expectedErr: "invalid base_path",
		},
		{
			name: "BasePath double leading slash rejected",
			config: &Config{
				QueryOptions: queryapp.QueryOptions{BasePath: "//jaeger"},
				Storage:      Storage{TracesPrimary: "some-storage"},
			},
			expectedErr: "invalid base_path",
		},
		{
			name: "BasePath path traversal rejected",
			config: &Config{
				QueryOptions: queryapp.QueryOptions{BasePath: "/jaeger/../other"},
				Storage:      Storage{TracesPrimary: "some-storage"},
			},
			expectedErr: "invalid base_path",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			if tt.expectedErr == "" {
				require.NoError(t, err)
				if tt.expectedBasePath != "" {
					assert.Equal(t, tt.expectedBasePath, tt.config.BasePath)
				}
			} else {
				assert.ErrorContains(t, err, tt.expectedErr)
			}
		})
	}
}

func TestValidateLegacyTenancy(t *testing.T) {
	cfg := &Config{
		Storage: Storage{TracesPrimary: "some-storage"},
		QueryOptions: queryapp.QueryOptions{
			RequestTimeout:   queryapp.DefaultRequestTimeout,
			MaxSpansPerPage:  uint(querysvc.DefaultMaxSpansPerPage),
			MaxTracesPerPage: uint(querysvc.DefaultMaxTracesPerPage),
			TenancyLegacy:    tenancy.Options{Enabled: true},
		},
	}

	testutils.SetFeatureGate(t, tenancy.RejectLegacyLocationsGate, false)
	require.NoError(t, cfg.Validate())

	testutils.SetFeatureGate(t, tenancy.RejectLegacyLocationsGate, true)
	require.ErrorContains(t, cfg.Validate(), "move the block to jaeger_storage.multi_tenancy")
}

func TestValidateMaxSpansPerTraceAtStartupValidation(t *testing.T) {
	cfg := &Config{
		Storage: Storage{TracesPrimary: "some-storage"},
		QueryOptions: queryapp.QueryOptions{
			RequestTimeout:     queryapp.DefaultRequestTimeout,
			MaxSpansPerPage:    uint(querysvc.DefaultMaxSpansPerPage),
			MaxTracesPerPage:   uint(querysvc.DefaultMaxTracesPerPage),
			MaxSpansPerTrace:   configoptional.Some[uint](500),
			LegacyMaxTraceSize: configoptional.Some(300),
		},
	}
	testutils.SetFeatureGate(t, queryapp.RejectLegacyMaxTraceSizeGate, false)
	require.ErrorContains(t, cfg.Validate(), "max_spans_per_trace and max_trace_size cannot both be set")

	cfg.MaxSpansPerTrace = configoptional.None[uint]()
	require.NoError(t, cfg.Validate())
	require.Equal(t, 300, cfg.ResolvedMaxSpansPerTrace())
}

func TestRequestTimeoutConfig(t *testing.T) {
	tests := []struct {
		name        string
		config      map[string]any
		expected    time.Duration
		expectedErr string
	}{
		{
			name:     "default",
			config:   map[string]any{},
			expected: 60 * time.Second,
		},
		{
			name:     "positive",
			config:   map[string]any{"request_timeout": "5m"},
			expected: 5 * time.Minute,
		},
		{
			name:        "zero",
			config:      map[string]any{"request_timeout": "0s"},
			expectedErr: "request_timeout must be above 0, got 0s",
		},
		{
			name:        "negative",
			config:      map[string]any{"request_timeout": "-1s"},
			expectedErr: "request_timeout must be above 0, got -1s",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := createDefaultConfig().(*Config)
			cfg.Storage.TracesPrimary = "some-storage"
			require.NoError(t, confmap.NewFromStringMap(tt.config).Unmarshal(cfg))
			err := confmap.Validate(cfg)
			if tt.expectedErr != "" {
				require.ErrorContains(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, cfg.RequestTimeout)
		})
	}
}

func TestPageLimitsConfig(t *testing.T) {
	for _, setting := range []struct {
		key      string
		maxValue uint
		value    func(cfg *Config) uint
	}{
		{key: "max_spans_per_page", maxValue: 4294967295, value: func(cfg *Config) uint { return cfg.MaxSpansPerPage }},
		{key: "max_traces_per_page", maxValue: 2147483647, value: func(cfg *Config) uint { return cfg.MaxTracesPerPage }},
	} {
		rangeError := fmt.Sprintf("%s must be between 1 and %d", setting.key, setting.maxValue)
		for _, tt := range []struct {
			name        string
			config      map[string]any
			expected    uint
			expectedErr string
		}{
			{name: "default", config: map[string]any{}, expected: 10000},
			{name: "smallest", config: map[string]any{setting.key: 1}, expected: 1},
			{name: "largest", config: map[string]any{setting.key: setting.maxValue}, expected: setting.maxValue},
			{name: "zero", config: map[string]any{setting.key: 0}, expectedErr: rangeError},
			{name: "above the maximum", config: map[string]any{setting.key: setting.maxValue + 1}, expectedErr: rangeError},
		} {
			t.Run(setting.key+"/"+tt.name, func(t *testing.T) {
				cfg := createDefaultConfig().(*Config)
				cfg.Storage.TracesPrimary = "some-storage"
				require.NoError(t, confmap.NewFromStringMap(tt.config).Unmarshal(cfg))
				err := confmap.Validate(cfg)
				if tt.expectedErr != "" {
					require.ErrorContains(t, err, tt.expectedErr)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tt.expected, setting.value(cfg))
			})
		}
		t.Run(setting.key+"/negative", func(t *testing.T) {
			cfg := createDefaultConfig().(*Config)
			err := confmap.NewFromStringMap(map[string]any{setting.key: -1}).Unmarshal(cfg)
			require.ErrorContains(t, err, setting.key, "a negative value fails while the configuration is decoded")
		})
	}
}

// The collector validates a component's config with confmap.Validate, which
// recurses into nested Validate methods — that recursion, not Config.Validate,
// is what carries ai.mcp's own rules in production. Asserting it here keeps
// MCPConfig.Validate from becoming a method nothing ever calls.
func TestValidateRecursesIntoMCPConfig(t *testing.T) {
	cfg := &Config{
		Storage:      Storage{TracesPrimary: "some-storage"},
		QueryOptions: queryapp.DefaultQueryOptions(),
	}
	cfg.MaxSpansPerTrace = configoptional.None[uint]()
	cfg.AI = configoptional.Some(jaegerai.Config{
		AgentURL:           jaegerai.DefaultAgentURL,
		MaxRequestBodySize: jaegerai.DefaultMaxRequestBodySize,
		MCP:                configoptional.Some(jaegerai.MCPConfig{BaseURL: "not-a-url"}),
	})

	err := confmap.Validate(cfg)
	// "mcp:" names the block at fault; Config.Validate alone reports nothing here.
	require.ErrorContains(t, err, "mcp: ai.mcp.base_url must be an absolute URL")
	require.NoError(t, cfg.Validate())
}

func TestConfigUnmarshalsJaegerStorage(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	require.Zero(t, cfg.StorageExtensionID)
	conf := confmap.NewFromStringMap(map[string]any{"storage_extension": "jaeger_storage/a"})
	require.NoError(t, conf.Unmarshal(cfg))
	require.Equal(t, component.MustNewIDWithName("jaeger_storage", "a"), cfg.StorageExtensionID)
}

// An ai.auth block without an authenticator is caught where the collector
// validates the loaded config, before Dependencies() would hand the collector
// an empty extension id to look up.
func TestValidateRejectsAIAuthWithoutAuthenticator(t *testing.T) {
	cfg := &Config{
		Storage:      Storage{TracesPrimary: "some-storage"},
		QueryOptions: queryapp.DefaultQueryOptions(),
	}
	ai := jaegerai.Config{
		AgentURL:           jaegerai.DefaultAgentURL,
		MaxRequestBodySize: jaegerai.DefaultMaxRequestBodySize,
	}
	ai.Auth = configoptional.Some(confighttp.AuthConfig{})
	cfg.AI = configoptional.Some(ai)

	require.ErrorContains(t, confmap.Validate(cfg), "ai.auth.authenticator must name an extension")
}
