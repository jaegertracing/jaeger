// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package remotesampling

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/confmap"

	"github.com/jaegertracing/jaeger/internal/sampling/samplingstrategy/adaptive"
)

func Test_Validate(t *testing.T) {
	adaptiveOptions := func(modify func(*adaptive.Options)) adaptive.Options {
		opts := adaptive.DefaultOptions()
		if modify != nil {
			modify(&opts)
		}
		return opts
	}
	tests := []struct {
		name        string
		config      *Config
		expectedErr string
	}{
		{
			name:        "No provider specified",
			config:      &Config{},
			expectedErr: "no sampling strategy provider specified, expecting 'adaptive' or 'file'",
		},
		{
			name: "Both providers specified",
			config: &Config{
				File:     configoptional.Some(FileConfig{Path: "test-path"}),
				Adaptive: configoptional.Some(AdaptiveConfig{SamplingStore: "test-store"}),
			},
			expectedErr: "only one sampling strategy provider can be specified, 'adaptive' or 'file'",
		},
		{
			name: "Only File provider specified",
			config: &Config{
				File: configoptional.Some(FileConfig{Path: "test-path"}),
			},
			expectedErr: "",
		},
		{
			name: "Only Adaptive provider specified",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options:       adaptiveOptions(nil),
				}),
			},
			expectedErr: "",
		},
		{
			name: "File provider can have empty file path",
			config: &Config{
				File: configoptional.Some(FileConfig{Path: ""}),
			},
			expectedErr: "",
		},
		{
			name: "File provider has negative reload interval",
			config: &Config{
				File: configoptional.Some(FileConfig{Path: "", ReloadInterval: -1}),
			},
			expectedErr: "must be a positive value",
		},
		{
			name: "File provider has negative default sampling probability",
			config: &Config{
				File: configoptional.Some(FileConfig{Path: "", DefaultSamplingProbability: -0.5}),
			},
			expectedErr: "DefaultSamplingProbability: -0.5 does not validate as range(0|1)",
		},
		{
			name: "File provider has default sampling probability greater than 1",
			config: &Config{
				File: configoptional.Some(FileConfig{Path: "", DefaultSamplingProbability: 1.5}),
			},
			expectedErr: "DefaultSamplingProbability: 1.5 does not validate as range(0|1)",
		},
		{
			name: "Invalid Adaptive provider",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "",
					Options:       adaptiveOptions(nil),
				}),
			},
			expectedErr: "SamplingStore: non zero value required",
		},
		{
			name: "Adaptive provider has zero leader lease refresh interval",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options:       adaptiveOptions(func(o *adaptive.Options) { o.LeaderLeaseRefreshInterval = 0 }),
				}),
			},
			expectedErr: "leader_lease_refresh_interval must be a positive value",
		},
		{
			name: "Adaptive provider has negative leader lease refresh interval",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options:       adaptiveOptions(func(o *adaptive.Options) { o.LeaderLeaseRefreshInterval = -time.Second }),
				}),
			},
			expectedErr: "leader_lease_refresh_interval must be a positive value",
		},
		{
			name: "Adaptive provider has zero follower lease refresh interval",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options:       adaptiveOptions(func(o *adaptive.Options) { o.FollowerLeaseRefreshInterval = 0 }),
				}),
			},
			expectedErr: "follower_lease_refresh_interval must be a positive value",
		},
		{
			name: "Adaptive provider has negative follower lease refresh interval",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options:       adaptiveOptions(func(o *adaptive.Options) { o.FollowerLeaseRefreshInterval = -time.Second }),
				}),
			},
			expectedErr: "follower_lease_refresh_interval must be a positive value",
		},
		{
			name: "Adaptive provider has follower lease refresh interval below 2s (1.5s)",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options: adaptiveOptions(func(o *adaptive.Options) {
						o.FollowerLeaseRefreshInterval = 1500 * time.Millisecond
						o.LeaderLeaseRefreshInterval = 500 * time.Millisecond
					}),
				}),
			},
			expectedErr: "follower_lease_refresh_interval (1.5s) must be at least 2s",
		},
		{
			name: "Adaptive provider has follower lease refresh interval below 2s (500ms)",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options: adaptiveOptions(func(o *adaptive.Options) {
						o.FollowerLeaseRefreshInterval = 500 * time.Millisecond
						o.LeaderLeaseRefreshInterval = 100 * time.Millisecond
					}),
				}),
			},
			expectedErr: "follower_lease_refresh_interval (500ms) must be at least 2s",
		},
		{
			name: "Adaptive provider accepts follower lease refresh interval equal to 2s",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options: adaptiveOptions(func(o *adaptive.Options) {
						o.FollowerLeaseRefreshInterval = 2 * time.Second
						o.LeaderLeaseRefreshInterval = 500 * time.Millisecond
					}),
				}),
			},
			expectedErr: "",
		},
		{
			name: "Adaptive provider accepts leader interval strictly below effective TTL",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options: adaptiveOptions(func(o *adaptive.Options) {
						o.FollowerLeaseRefreshInterval = 2 * time.Second
						o.LeaderLeaseRefreshInterval = 999 * time.Millisecond
					}),
				}),
			},
			expectedErr: "",
		},
		{
			name: "Adaptive provider rejects leader interval equal to effective TTL (2s follower)",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options: adaptiveOptions(func(o *adaptive.Options) {
						o.FollowerLeaseRefreshInterval = 2 * time.Second
						o.LeaderLeaseRefreshInterval = time.Second
					}),
				}),
			},
			expectedErr: "leader_lease_refresh_interval (1s) must be less than the effective lease TTL (1s) derived from follower_lease_refresh_interval (2s)",
		},
		{
			name: "Adaptive provider rejects leader interval equal to effective TTL (10s follower)",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options: adaptiveOptions(func(o *adaptive.Options) {
						o.FollowerLeaseRefreshInterval = 10 * time.Second
						o.LeaderLeaseRefreshInterval = 9 * time.Second
					}),
				}),
			},
			expectedErr: "leader_lease_refresh_interval (9s) must be less than the effective lease TTL (9s) derived from follower_lease_refresh_interval (10s)",
		},
		{
			name: "Adaptive provider rejects leader interval greater than effective TTL",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options: adaptiveOptions(func(o *adaptive.Options) {
						o.FollowerLeaseRefreshInterval = 2 * time.Second
						o.LeaderLeaseRefreshInterval = 1500 * time.Millisecond
					}),
				}),
			},
			expectedErr: "leader_lease_refresh_interval (1.5s) must be less than the effective lease TTL (1s) derived from follower_lease_refresh_interval (2s)",
		},
		{
			name: "Adaptive provider accepts longer valid intervals (5s leader / 10s follower)",
			config: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore: "test-store",
					Options: adaptiveOptions(func(o *adaptive.Options) {
						o.FollowerLeaseRefreshInterval = 10 * time.Second
						o.LeaderLeaseRefreshInterval = 5 * time.Second
					}),
				}),
			},
			expectedErr: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			if tt.expectedErr == "" {
				require.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.expectedErr)
			}
		})
	}
}

func Test_Unmarshal(t *testing.T) {
	tests := []struct {
		name        string
		input       map[string]any
		expectedCfg *Config
		expectedErr string
	}{
		{
			name: "Valid config with File",
			input: map[string]any{
				"file": map[string]any{
					"path": "test-path",
				},
			},
			expectedCfg: &Config{
				File: configoptional.Some(FileConfig{Path: "test-path"}),
			},
			expectedErr: "",
		},
		{
			name: "Valid config with Adaptive",
			input: map[string]any{
				"adaptive": map[string]any{
					"sampling_store": "test-store",
				},
			},
			expectedCfg: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{SamplingStore: "test-store"}),
			},
			expectedErr: "",
		},
		{
			name: "Valid config with Adaptive and a named storage extension",
			input: map[string]any{
				"adaptive": map[string]any{
					"sampling_store":    "test-store",
					"storage_extension": "jaeger_storage/a",
				},
			},
			expectedCfg: &Config{
				Adaptive: configoptional.Some(AdaptiveConfig{
					SamplingStore:      "test-store",
					StorageExtensionID: component.MustNewIDWithName("jaeger_storage", "a"),
				}),
			},
		},
		{
			name:        "Empty config",
			input:       map[string]any{},
			expectedCfg: &Config{},
			expectedErr: "",
		},
		{
			name: "Invalid config",
			input: map[string]any{
				"foo": "bar",
			},
			expectedErr: "invalid keys: foo", // sensitive to lib implementation
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := confmap.NewFromStringMap(tt.input)
			var cfg Config
			err := conf.Unmarshal(&cfg)
			if tt.expectedErr == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.expectedCfg, &cfg)
			} else {
				assert.ErrorContains(t, err, tt.expectedErr)
			}
		})
	}
}
