// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/featuregate"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestTagKeysAsFields(t *testing.T) {
	const (
		pwd1 = "tag1\ntag2"
	)

	pwdFile := filepath.Join(t.TempDir(), "pwd")
	require.NoError(t, os.WriteFile(pwdFile, []byte(pwd1), 0o600))
	tests := []struct {
		name         string
		config       *Configuration
		expectedTags []string
		expectError  bool
	}{
		{
			name: "File with tags",
			config: &Configuration{
				Indices: Indices{Spans: SpanIndexOptions{Tags: TagsAsFields{
					File:    pwdFile,
					Include: "",
				}}},
			},
			expectedTags: []string{"tag1", "tag2"},
			expectError:  false,
		},
		{
			name: "deprecated top-level tags_as_fields",
			config: &Configuration{
				Tags: configoptional.Some(TagsAsFields{
					File:    pwdFile,
					Include: "",
				}),
			},
			expectedTags: []string{"tag1", "tag2"},
			expectError:  false,
		},
		{
			name: "include with tags",
			config: &Configuration{
				Indices: Indices{Spans: SpanIndexOptions{Tags: TagsAsFields{
					File:    "",
					Include: "cmdtag1,cmdtag2",
				}}},
			},
			expectedTags: []string{"cmdtag1", "cmdtag2"},
			expectError:  false,
		},
		{
			name: "File and include with tags",
			config: &Configuration{
				Indices: Indices{Spans: SpanIndexOptions{Tags: TagsAsFields{
					File:    pwdFile,
					Include: "cmdtag1,cmdtag2",
				}}},
			},
			expectedTags: []string{"tag1", "tag2", "cmdtag1", "cmdtag2"},
			expectError:  false,
		},
		{
			name: "File read error",
			config: &Configuration{
				Indices: Indices{Spans: SpanIndexOptions{Tags: TagsAsFields{
					File:    "/invalid/path/to/file.txt",
					Include: "",
				}}},
			},
			expectedTags: nil,
			expectError:  true,
		},
		{
			name: "Empty file and params",
			config: &Configuration{
				Indices: Indices{Spans: SpanIndexOptions{Tags: TagsAsFields{
					File:    "",
					Include: "",
				}}},
			},
			expectedTags: nil,
			expectError:  false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tags, err := test.config.TagKeysAsFields()
			if test.expectError {
				require.Error(t, err)
				require.Nil(t, tags)
			} else {
				require.NoError(t, err)
				require.ElementsMatch(t, test.expectedTags, tags)
			}
		})
	}
}

// TestResolvedTagsAsFields checks which spelling wins: the deprecated top-level one whenever it
// is present, since a configuration that still sets it has not been migrated, and the
// indices.spans one otherwise.
func TestResolvedTagsAsFields(t *testing.T) {
	spans := TagsAsFields{Include: "new", DotReplacement: "@"}
	tests := []struct {
		name   string
		legacy configoptional.Optional[TagsAsFields]
		want   TagsAsFields
	}{
		{name: "indices.spans alone", want: spans},
		{name: "deprecated spelling wins", legacy: configoptional.Some(TagsAsFields{Include: "old", DotReplacement: "!"}), want: TagsAsFields{Include: "old", DotReplacement: "!"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &Configuration{Tags: test.legacy, Indices: Indices{Spans: SpanIndexOptions{Tags: spans}}}
			assert.Equal(t, test.want, cfg.ResolvedTagsAsFields())
		})
	}
}

func TestRolloverFrequencyAsNegativeDuration(t *testing.T) {
	tests := []struct {
		name           string
		indexFrequency string
		expected       time.Duration
	}{
		{
			name:           "hourly jaeger-span",
			indexFrequency: "hour",
			expected:       -1 * time.Hour,
		},
		{
			name:           "daily jaeger-span",
			indexFrequency: "daily",
			expected:       -24 * time.Hour,
		},
		{
			name:           "empty jaeger-span",
			indexFrequency: "",
			expected:       -24 * time.Hour,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := RolloverFrequencyAsNegativeDuration(test.indexFrequency)
			require.Equal(t, test.expected, got)
		})
	}
}

func TestValidate(t *testing.T) {
	// Several cases below set the deprecated top-level tags_as_fields, which Validate
	// accepts only while RejectLegacyTagsAsFields is disabled.
	setGate(t, RejectLegacyTagsAsFields, false)

	tests := []struct {
		name          string
		config        *Configuration
		expectedError string
	}{
		{
			name: "All valid input are set",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
			},
		},
		{
			name:   "explicit supported version accepted",
			config: &Configuration{Servers: []string{"localhost:8000/dummyserver"}, Version: 102, MaxDocCount: 10000, MaxSpanAge: 72 * time.Hour},
		},
		{
			name:          "explicit unsupported version rejected",
			config:        &Configuration{Servers: []string{"localhost:8000/dummyserver"}, Version: 10},
			expectedError: "unsupported version 10",
		},
		{
			name: "tags_as_fields under indices.spans accepted",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				Indices:     Indices{Spans: SpanIndexOptions{Tags: TagsAsFields{AllAsFields: true}}},
			},
		},
		{
			name: "deprecated top-level tags_as_fields accepted on its own",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				Tags:        configoptional.Some(TagsAsFields{Include: "a"}),
			},
		},
		{
			name: "top-level tags_as_fields beside a dot replacement under indices.spans accepted",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				Tags:        configoptional.Some(TagsAsFields{Include: "a"}),
				Indices:     Indices{Spans: SpanIndexOptions{Tags: TagsAsFields{DotReplacement: "@"}}},
			},
		},
		{
			name: "tags_as_fields in both places accepted",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				Tags:        configoptional.Some(TagsAsFields{Include: "a"}),
				Indices:     Indices{Spans: SpanIndexOptions{Tags: TagsAsFields{Include: "b"}}},
			},
		},
		{
			name:          "no valid input are set",
			config:        &Configuration{},
			expectedError: "Servers: non zero value required",
		},
		{
			name: "unrecognized log_level rejected",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				LogLevel:    "trace",
			},
			expectedError: `unrecognized log_level "trace"`,
		},
		{
			name:   "recognized log_level accepted",
			config: &Configuration{Servers: []string{"localhost:8000/dummyserver"}, LogLevel: "debug", MaxDocCount: 10000, MaxSpanAge: 72 * time.Hour},
		},
		{
			name:   "write_mode sync accepted",
			config: &Configuration{Servers: []string{"localhost:8000/dummyserver"}, WriteMode: WriteModeSync, MaxDocCount: 10000, MaxSpanAge: 72 * time.Hour},
		},
		{
			name:          "unrecognized write_mode rejected",
			config:        &Configuration{Servers: []string{"localhost:8000/dummyserver"}, WriteMode: "eventually"},
			expectedError: `unrecognized write_mode "eventually"`,
		},
		{
			name:   "poison_pill_handling drop accepted",
			config: &Configuration{Servers: []string{"localhost:8000/dummyserver"}, PoisonPillHandling: PoisonDrop, MaxDocCount: 10000, MaxSpanAge: 72 * time.Hour},
		},
		{
			name:          "unrecognized poison_pill_handling rejected",
			config:        &Configuration{Servers: []string{"localhost:8000/dummyserver"}, PoisonPillHandling: "quarantine"},
			expectedError: `unrecognized poison_pill_handling "quarantine"`,
		},
		{
			name: "sniffing.use_https set is rejected",
			config: &Configuration{
				Servers:  []string{"localhost:8000/dummyserver"},
				Sniffing: Sniffing{UseHTTPS: configoptional.Some(true)},
			},
			expectedError: "'sniffing.use_https' is no longer supported",
		},
		{
			name: "sniffing.use_https set to false is still rejected",
			config: &Configuration{
				Servers:  []string{"localhost:8000/dummyserver"},
				Sniffing: Sniffing{UseHTTPS: configoptional.Some(false)},
			},
			expectedError: "'sniffing.use_https' is no longer supported",
		},
		{
			name: "disable_health_check set is rejected",
			config: &Configuration{
				Servers:            []string{"localhost:8000/dummyserver"},
				DisableHealthCheck: configoptional.Some(true),
			},
			expectedError: "'disable_health_check' is no longer supported",
		},
		{
			name: "health_check_timeout_startup set is rejected",
			config: &Configuration{
				Servers:                   []string{"localhost:8000/dummyserver"},
				HealthCheckTimeoutStartup: configoptional.Some(5 * time.Second),
			},
			expectedError: "'health_check_timeout_startup' is no longer supported",
		},
		{
			name: "send_get_body_as set is rejected",
			config: &Configuration{
				Servers:       []string{"localhost:8000/dummyserver"},
				SendGetBodyAs: configoptional.Some("POST"),
			},
			expectedError: "'send_get_body_as' is no longer supported",
		},
		{
			name: "max_actions set is rejected",
			config: &Configuration{
				Servers:        []string{"localhost:8000/dummyserver"},
				BulkProcessing: BulkProcessing{MaxActions: configoptional.Some(1000)},
			},
			expectedError: "'bulk_processing.max_actions' is no longer supported",
		},
		{
			name: "max_actions set to zero is still rejected",
			config: &Configuration{
				Servers:        []string{"localhost:8000/dummyserver"},
				BulkProcessing: BulkProcessing{MaxActions: configoptional.Some(0)},
			},
			expectedError: "'bulk_processing.max_actions' is no longer supported",
		},
		{
			name: "rejection error points to the explaining PR",
			config: &Configuration{
				Servers:       []string{"localhost:8000/dummyserver"},
				SendGetBodyAs: configoptional.Some("POST"),
			},
			expectedError: "github.com/jaegertracing/jaeger/pull/9076",
		},
		{
			name: "max_doc_count zero rejected",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 0,
				MaxSpanAge:  72 * time.Hour,
			},
			expectedError: "max_doc_count must be positive",
		},
		{
			name: "max_doc_count negative rejected",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: -1,
				MaxSpanAge:  72 * time.Hour,
			},
			expectedError: "max_doc_count must be positive",
		},
		{
			name: "max_span_age zero rejected",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  0,
			},
			expectedError: "max_span_age must be positive",
		},
		{
			name: "max_span_age negative rejected",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  -time.Hour,
			},
			expectedError: "max_span_age must be positive",
		},
		{
			name: "max_span_age zero accepted when spans and services use manual rollover",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  0,
				Indices: Indices{
					Spans: SpanIndexOptions{IndexOptions: IndexOptions{
						Rotation: RotationConfig{ManualRollover: configoptional.Some(ManualRolloverRotation{})},
					}},
					Services: IndexOptions{
						Rotation: RotationConfig{ManualRollover: configoptional.Some(ManualRolloverRotation{})},
					},
				},
			},
		},
		{
			name: "max_span_age zero rejected when spans stay periodic and only services use manual rollover",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  0,
				Indices: Indices{
					Services: IndexOptions{
						Rotation: RotationConfig{ManualRollover: configoptional.Some(ManualRolloverRotation{})},
					},
				},
			},
			expectedError: "max_span_age must be positive",
		},
		{
			name: "max_span_age zero rejected when services stay periodic and only spans use auto rollover",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  0,
				Indices: Indices{
					Spans: SpanIndexOptions{IndexOptions: IndexOptions{
						Rotation: RotationConfig{AutoRollover: configoptional.Some(AutoRolloverRotation{})},
					}},
				},
			},
			expectedError: "max_span_age must be positive",
		},
		{
			name: "max_trace_duration negative rejected",
			config: &Configuration{
				Servers:          []string{"localhost:8000/dummyserver"},
				MaxDocCount:      10000,
				MaxSpanAge:       72 * time.Hour,
				MaxTraceDuration: -time.Hour,
			},
			expectedError: "max_trace_duration must not be negative",
		},
		{
			name: "max_trace_duration zero accepted",
			config: &Configuration{
				Servers:          []string{"localhost:8000/dummyserver"},
				MaxDocCount:      10000,
				MaxSpanAge:       72 * time.Hour,
				MaxTraceDuration: 0,
			},
		},
		// --- auth mutual-exclusion tests ---
		{
			name: "single basic auth is valid",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				Authentication: Authentication{
					BasicAuthentication: configoptional.Some(BasicAuthentication{
						Username: "user",
						Password: "pass",
					}),
				},
			},
		},
		{
			name: "single bearer_token auth is valid",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				Authentication: Authentication{
					BearerTokenAuth: configoptional.Some(TokenAuthentication{
						FilePath: "/tmp/token",
					}),
				},
			},
		},
		{
			name: "single api_key auth is valid",
			config: &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				Authentication: Authentication{
					APIKeyAuth: configoptional.Some(TokenAuthentication{
						FilePath: "/tmp/apikey",
					}),
				},
			},
		},
		{
			name: "basic + bearer_token auth rejected",
			config: &Configuration{
				Servers: []string{"localhost:8000/dummyserver"},
				Authentication: Authentication{
					BasicAuthentication: configoptional.Some(BasicAuthentication{
						Username: "user",
						Password: "pass",
					}),
					BearerTokenAuth: configoptional.Some(TokenAuthentication{
						FilePath: "/tmp/token",
					}),
				},
			},
			expectedError: "at most one authentication method (basic, bearer_token, api_key) may be configured",
		},
		{
			name: "basic + api_key auth rejected",
			config: &Configuration{
				Servers: []string{"localhost:8000/dummyserver"},
				Authentication: Authentication{
					BasicAuthentication: configoptional.Some(BasicAuthentication{
						Username: "user",
						Password: "pass",
					}),
					APIKeyAuth: configoptional.Some(TokenAuthentication{
						FilePath: "/tmp/apikey",
					}),
				},
			},
			expectedError: "at most one authentication method (basic, bearer_token, api_key) may be configured",
		},
		{
			name: "bearer_token + api_key auth rejected",
			config: &Configuration{
				Servers: []string{"localhost:8000/dummyserver"},
				Authentication: Authentication{
					BearerTokenAuth: configoptional.Some(TokenAuthentication{
						FilePath: "/tmp/token",
					}),
					APIKeyAuth: configoptional.Some(TokenAuthentication{
						FilePath: "/tmp/apikey",
					}),
				},
			},
			expectedError: "at most one authentication method (basic, bearer_token, api_key) may be configured",
		},
		{
			name: "all three auth methods rejected",
			config: &Configuration{
				Servers: []string{"localhost:8000/dummyserver"},
				Authentication: Authentication{
					BasicAuthentication: configoptional.Some(BasicAuthentication{
						Username: "user",
						Password: "pass",
					}),
					BearerTokenAuth: configoptional.Some(TokenAuthentication{
						FilePath: "/tmp/token",
					}),
					APIKeyAuth: configoptional.Some(TokenAuthentication{
						FilePath: "/tmp/apikey",
					}),
				},
			},
			expectedError: "at most one authentication method (basic, bearer_token, api_key) may be configured",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := test.config.Validate()
			if test.expectedError != "" {
				require.ErrorContains(t, got, test.expectedError)
			} else {
				require.NoError(t, got)
			}
		})
	}
}

func TestEffectiveWriteMode(t *testing.T) {
	assert.Equal(t, WriteModeAsync, (&Configuration{}).EffectiveWriteMode(), "unset defaults to async")
	assert.Equal(t, WriteModeAsync, (&Configuration{WriteMode: WriteModeAsync}).EffectiveWriteMode())
	assert.Equal(t, WriteModeSync, (&Configuration{WriteMode: WriteModeSync}).EffectiveWriteMode())
}

func TestEffectivePoisonHandling(t *testing.T) {
	assert.Equal(t, PoisonFail, (&Configuration{}).EffectivePoisonHandling(), "unset defaults to fail")
	assert.Equal(t, PoisonFail, (&Configuration{PoisonPillHandling: PoisonFail}).EffectivePoisonHandling())
	assert.Equal(t, PoisonDrop, (&Configuration{PoisonPillHandling: PoisonDrop}).EffectivePoisonHandling())
}

func TestApplyForIndexPrefix(t *testing.T) {
	tests := []struct {
		testName     string
		prefix       IndexPrefix
		name         string
		expectedName string
	}{
		{
			testName:     "no prefix",
			prefix:       "",
			name:         "hello",
			expectedName: "hello",
		},
		{
			testName:     "empty name",
			prefix:       "bye",
			name:         "",
			expectedName: "bye-",
		},
		{
			testName:     "separator suffix",
			prefix:       "bye-",
			name:         "hello",
			expectedName: "bye-hello",
		},
		{
			testName:     "no separator suffix",
			prefix:       "bye",
			name:         "hello",
			expectedName: "bye-hello",
		},
	}

	for _, test := range tests {
		t.Run(test.testName, func(t *testing.T) {
			got := test.prefix.Apply(test.name)
			require.Equal(t, test.expectedName, got)
		})
	}
}

func TestIndexPrefixDataStreamName(t *testing.T) {
	tests := []struct {
		prefix   IndexPrefix
		expected string
	}{
		{"", "jaeger.spans"},
		{"prod", "prod.jaeger.spans"},
		{"prod-", "prod.jaeger.spans"},
		{"prod.", "prod.jaeger.spans"},
		{"my-team", "my-team.jaeger.spans"},
	}
	for _, test := range tests {
		t.Run(string(test.prefix), func(t *testing.T) {
			require.Equal(t, test.expected, test.prefix.DataStreamName("jaeger.spans"))
		})
	}
}

func TestCustomHeaders(t *testing.T) {
	tests := []struct {
		name     string
		config   Configuration
		expected map[string]string
	}{
		{
			name: "custom headers are set correctly",
			config: Configuration{
				Servers: []string{"http://localhost:9200"},
				CustomHeaders: map[string]string{
					"Host":            "my-opensearch.amazonaws.com",
					"X-Custom-Header": "test-value",
				},
			},
			expected: map[string]string{
				"Host":            "my-opensearch.amazonaws.com",
				"X-Custom-Header": "test-value",
			},
		},
		{
			name: "empty custom headers",
			config: Configuration{
				Servers:       []string{"http://localhost:9200"},
				CustomHeaders: map[string]string{},
			},
			expected: map[string]string{},
		},
		{
			name: "nil custom headers",
			config: Configuration{
				Servers:       []string{"http://localhost:9200"},
				CustomHeaders: nil,
			},
			expected: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.expected == nil {
				assert.Nil(t, test.config.CustomHeaders)
			} else {
				assert.Equal(t, test.expected, test.config.CustomHeaders)
			}
		})
	}
}

func TestRotationConfig_HasRotation(t *testing.T) {
	tests := []struct {
		name     string
		rotation RotationConfig
		expected bool
	}{
		{
			name:     "empty",
			rotation: RotationConfig{},
			expected: false,
		},
		{
			name: "periodic set",
			rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02"}),
			},
			expected: true,
		},
		{
			name: "manual_rollover set",
			rotation: RotationConfig{
				ManualRollover: configoptional.Some(ManualRolloverRotation{
					ReadAlias:  "read",
					WriteAlias: "write",
				}),
			},
			expected: true,
		},
		{
			name: "data_stream set",
			rotation: RotationConfig{
				DataStream: configoptional.Some(DataStreamRotation{PolicyName: "test"}),
			},
			expected: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.rotation.HasRotation())
		})
	}
}

func TestRotationConfig_Validate(t *testing.T) {
	tests := []struct {
		name        string
		rotation    RotationConfig
		indexType   string
		expectedErr string
	}{
		{
			name:      "empty is valid",
			rotation:  RotationConfig{},
			indexType: "spans",
		},
		{
			name: "single periodic is valid",
			rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02"}),
			},
			indexType: "spans",
		},
		{
			name: "data_stream is not yet implemented",
			rotation: RotationConfig{
				DataStream: configoptional.Some(DataStreamRotation{PolicyName: "test"}),
			},
			indexType:   "spans",
			expectedErr: "data_stream is not yet implemented",
		},
		{
			name: "multiple rotations set",
			rotation: RotationConfig{
				Periodic:   configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02"}),
				DataStream: configoptional.Some(DataStreamRotation{PolicyName: "test"}),
			},
			indexType:   "spans",
			expectedErr: "exactly one rotation strategy must be set, found 2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.rotation.validate(tc.indexType)
			if tc.expectedErr != "" {
				require.ErrorContains(t, err, tc.expectedErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestLogDeprecationWarnings(t *testing.T) {
	tests := []struct {
		name         string
		cfg          *Configuration
		expectedLogs []string
	}{
		{
			name:         "no legacy flags",
			cfg:          &Configuration{},
			expectedLogs: nil,
		},
		{
			name: "top-level tags_as_fields",
			cfg: &Configuration{
				Tags: configoptional.Some(TagsAsFields{AllAsFields: true}),
			},
			expectedLogs: []string{
				"Deprecated Elasticsearch configuration flag",
				"tags_as_fields",
				"indices.spans.tags_as_fields",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger, buf := testutils.NewLogger()
			tc.cfg.LogDeprecationWarnings(logger)
			logOutput := buf.String()
			for _, expected := range tc.expectedLogs {
				assert.Contains(t, logOutput, expected)
			}
			if len(tc.expectedLogs) == 0 {
				assert.Empty(t, logOutput)
			}
		})
	}
}

// setGate sets a plain feature gate for the duration of the test and restores its
// original value on cleanup.
func setGate(t *testing.T, gate *featuregate.Gate, enabled bool) {
	original := gate.IsEnabled()
	require.NoError(t, featuregate.GlobalRegistry().Set(gate.ID(), enabled))
	t.Cleanup(func() {
		require.NoError(t, featuregate.GlobalRegistry().Set(gate.ID(), original))
	})
}

func TestValidate_RejectLegacyTagsAsFieldsGate(t *testing.T) {
	cfg := &Configuration{
		Servers:     []string{"localhost:8000/dummyserver"},
		MaxDocCount: 10000,
		MaxSpanAge:  72 * time.Hour,
		Tags: configoptional.Some(TagsAsFields{
			AllAsFields: true,
		}),
	}

	setGate(t, RejectLegacyTagsAsFields, true)
	err := cfg.Validate()
	require.ErrorContains(t, err, "top-level tags_as_fields is no longer supported")
	require.ErrorContains(t, err, RejectLegacyTagsAsFields.ID())

	setGate(t, RejectLegacyTagsAsFields, false)
	require.NoError(t, cfg.Validate())
}

func TestResolvedRotation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Configuration
		checkFn func(t *testing.T, rc RotationConfig)
	}{
		{
			name: "default periodic when no flags set",
			cfg:  &Configuration{},
			checkFn: func(t *testing.T, rc RotationConfig) {
				assert.True(t, rc.Periodic.HasValue())
				assert.Equal(t, "2006-01-02", rc.Periodic.Get().DateLayout)
			},
		},
		{
			name: "explicit rotation takes precedence",
			cfg: &Configuration{
				Indices: Indices{
					Spans: SpanIndexOptions{IndexOptions: IndexOptions{
						Rotation: RotationConfig{
							ManualRollover: configoptional.Some(ManualRolloverRotation{
								ReadAlias:  "custom-read",
								WriteAlias: "custom-write",
							}),
						},
					}},
				},
			},
			checkFn: func(t *testing.T, rc RotationConfig) {
				assert.True(t, rc.ManualRollover.HasValue())
				assert.Equal(t, "custom-read", rc.ManualRollover.Get().ReadAlias)
				assert.Equal(t, "custom-write", rc.ManualRollover.Get().WriteAlias)
			},
		},
		{
			name: "custom date_layout in legacy field",
			cfg: &Configuration{
				Indices: Indices{
					Spans: SpanIndexOptions{IndexOptions: IndexOptions{
						DateLayout: configoptional.Some("2006010215"),
					}},
				},
			},
			checkFn: func(t *testing.T, rc RotationConfig) {
				assert.True(t, rc.Periodic.HasValue())
				assert.Equal(t, "2006010215", rc.Periodic.Get().DateLayout)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rc := tc.cfg.ResolvedSpanRotation()
			tc.checkFn(t, rc)
		})
	}
}

func TestResolvedServiceRotation(t *testing.T) {
	cfg := &Configuration{
		Indices: Indices{
			Services: IndexOptions{
				Rotation: RotationConfig{
					ManualRollover: configoptional.Some(ManualRolloverRotation{
						ReadAlias:  "svc-read",
						WriteAlias: "svc-write",
					}),
				},
			},
		},
	}
	rc := cfg.ResolvedServiceRotation()
	assert.True(t, rc.ManualRollover.HasValue())
	assert.Equal(t, "svc-read", rc.ManualRollover.Get().ReadAlias)
	assert.Equal(t, "svc-write", rc.ManualRollover.Get().WriteAlias)
}

func TestResolvedDependencyRotation(t *testing.T) {
	cfg := &Configuration{
		Indices: Indices{
			Dependencies: IndexOptions{
				Rotation: RotationConfig{
					ManualRollover: configoptional.Some(ManualRolloverRotation{
						ReadAlias:  "deps-read",
						WriteAlias: "deps-write",
					}),
				},
			},
		},
	}
	rc := cfg.ResolvedDependencyRotation()
	assert.True(t, rc.ManualRollover.HasValue())
	assert.Equal(t, "deps-read", rc.ManualRollover.Get().ReadAlias)
}

func TestResolvedSamplingRotation(t *testing.T) {
	cfg := &Configuration{}
	rc := cfg.ResolvedSamplingRotation()
	assert.True(t, rc.Periodic.HasValue())
	assert.Equal(t, "2006-01-02", rc.Periodic.Get().DateLayout)
}

func TestValidateRotationConfig_DateLayoutConflict(t *testing.T) {
	cfg := &Configuration{
		Servers: []string{"localhost:8000/dummyserver"},
		Indices: Indices{
			Spans: SpanIndexOptions{IndexOptions: IndexOptions{
				DateLayout: configoptional.Some("2006010215"),
				Rotation: RotationConfig{
					Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02"}),
				},
			}},
		},
	}
	err := cfg.Validate()
	require.ErrorContains(t, err, "cannot use both 'rotation' config and legacy")
	require.ErrorContains(t, err, "date_layout")
}

func TestValidateRotationConfig_RolloverFrequencyConflict(t *testing.T) {
	cfg := &Configuration{
		Servers: []string{"localhost:8000/dummyserver"},
		Indices: Indices{
			Spans: SpanIndexOptions{IndexOptions: IndexOptions{
				RolloverFrequency: configoptional.Some("hour"),
				Rotation: RotationConfig{
					Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02"}),
				},
			}},
		},
	}
	err := cfg.Validate()
	require.ErrorContains(t, err, "cannot use both 'rotation' config and legacy")
	require.ErrorContains(t, err, "rollover_frequency")
}

func TestValidateRotationConfig_PeriodicFrequency(t *testing.T) {
	tests := []struct {
		name      string
		opts      IndexOptions
		expectErr string
	}{
		{
			name: "daily layout with default frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02"}),
			}},
		},
		{
			name: "hourly layout with hour frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02-15", RolloverFrequency: "hour"}),
			}},
		},
		{
			name: "default layout with hour frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{RolloverFrequency: "hour"}),
			}},
		},
		{
			name: "hourly layout with default frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02-15"}),
			}},
			expectErr: `indices.spans: date_layout "2006-01-02-15" changes more often than rollover_frequency "day"`,
		},
		{
			name: "minute layout with hour frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02-15-04", RolloverFrequency: "hour"}),
			}},
			expectErr: `indices.spans: date_layout "2006-01-02-15-04" changes more often than rollover_frequency "hour"`,
		},
		{
			name: "monthly layout with month frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01", RolloverFrequency: "month"}),
			}},
		},
		{
			name: "yearly layout with year frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006", RolloverFrequency: "year"}),
			}},
		},
		{
			name: "daily layout with month frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02", RolloverFrequency: "month"}),
			}},
			expectErr: `indices.spans: date_layout "2006-01-02" changes more often than rollover_frequency "month"`,
		},
		{
			name: "monthly layout with year frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01", RolloverFrequency: "year"}),
			}},
			expectErr: `indices.spans: date_layout "2006-01" changes more often than rollover_frequency "year"`,
		},
		{
			name: "legacy monthly layout with month frequency",
			opts: IndexOptions{
				DateLayout:        configoptional.Some("2006-01"),
				RolloverFrequency: configoptional.Some("month"),
			},
		},
		{
			name: "unknown frequency",
			opts: IndexOptions{Rotation: RotationConfig{
				Periodic: configoptional.Some(PeriodicRotation{DateLayout: "2006-01-02-15", RolloverFrequency: "hourly"}),
			}},
			expectErr: `indices.spans: rollover_frequency must be "hour", "day", "month" or "year", got "hourly"`,
		},
		{
			name: "legacy hourly layout with default frequency",
			opts: IndexOptions{
				DateLayout: configoptional.Some("2006-01-02-15"),
			},
			expectErr: `indices.spans: date_layout "2006-01-02-15" changes more often than rollover_frequency "day"`,
		},
		{
			name: "legacy unknown frequency",
			opts: IndexOptions{
				RolloverFrequency: configoptional.Some("hourly"),
			},
			expectErr: `indices.spans: rollover_frequency must be "hour", "day", "month" or "year", got "hourly"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &Configuration{
				Servers:     []string{"localhost:8000/dummyserver"},
				MaxDocCount: 10000,
				MaxSpanAge:  72 * time.Hour,
				Indices: Indices{
					Spans: SpanIndexOptions{IndexOptions: test.opts},
				},
			}
			err := cfg.Validate()
			if test.expectErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.expectErr)
			}
		})
	}
}

func TestRotationConfig_ValidateAutoRollover(t *testing.T) {
	rc := RotationConfig{
		AutoRollover: configoptional.Some(AutoRolloverRotation{
			ReadAlias:  "read",
			WriteAlias: "write",
		}),
	}
	require.NoError(t, rc.validate("spans"))
}

func TestRotationConfig_ValidateMultipleWithAutoRollover(t *testing.T) {
	rc := RotationConfig{
		AutoRollover: configoptional.Some(AutoRolloverRotation{}),
		Periodic:     configoptional.Some(PeriodicRotation{}),
	}
	err := rc.validate("spans")
	require.ErrorContains(t, err, "exactly one rotation strategy must be set, found 2")
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
