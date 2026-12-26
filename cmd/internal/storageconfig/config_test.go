// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package storageconfig

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/confmap"

	"github.com/jaegertracing/jaeger/internal/config/promcfg"
	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
	"github.com/jaegertracing/jaeger/internal/storage/v2/grpc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name        string
		config      Config
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid config with one backend",
			config: Config{
				TraceBackends: map[string]TraceBackend{
					"memory": {
						Memory: &memory.Configuration{MaxTraces: 10000},
					},
				},
			},
			expectError: false,
		},
		{
			name: "valid config with multiple backends",
			config: Config{
				TraceBackends: map[string]TraceBackend{
					"memory1": {
						Memory: &memory.Configuration{MaxTraces: 10000},
					},
					"memory2": {
						Memory: &memory.Configuration{MaxTraces: 20000},
					},
				},
			},
			expectError: false,
		},
		{
			name: "no backends",
			config: Config{
				TraceBackends: map[string]TraceBackend{},
			},
			expectError: true,
			errorMsg:    "at least one storage backend is required",
		},
		{
			name: "empty backend configuration",
			config: Config{
				TraceBackends: map[string]TraceBackend{
					"empty": {},
				},
			},
			expectError: true,
			errorMsg:    "trace storage 'empty': empty configuration",
		},
		{
			name: "valid metric backend",
			config: Config{
				TraceBackends: map[string]TraceBackend{
					"memory": {Memory: &memory.Configuration{MaxTraces: 10000}},
				},
				MetricBackends: map[string]MetricBackend{
					"prometheus": {
						Prometheus: &PrometheusConfiguration{
							Configuration: promcfg.Configuration{
								ServerURL: "http://localhost:9090",
							},
						},
					},
				},
			},
			expectError: false,
		},
		{
			name: "invalid trace backend",
			config: Config{
				TraceBackends: map[string]TraceBackend{
					"invalid": {
						Memory: &memory.Configuration{},
						Badger: &badger.Config{},
					},
				},
			},
			expectError: true,
			errorMsg:    "trace storage 'invalid': multiple backend types found",
		},
		{
			name: "invalid metric backend",
			config: Config{
				TraceBackends: map[string]TraceBackend{
					"memory": {Memory: &memory.Configuration{MaxTraces: 10000}},
				},
				MetricBackends: map[string]MetricBackend{
					"invalid": {
						Prometheus:    &PrometheusConfiguration{},
						Elasticsearch: &escfg.Configuration{},
					},
				},
			},
			expectError: true,
			errorMsg:    "metric storage 'invalid': multiple backend types found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMsg)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestTraceBackendUnmarshal(t *testing.T) {
	tests := []struct {
		name         string
		configMap    map[string]any
		expectError  bool
		validateFunc func(*testing.T, *TraceBackend)
	}{
		{
			name: "memory backend with defaults",
			configMap: map[string]any{
				"memory": map[string]any{},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.Memory)
				assert.EqualValues(t, 1_000_000, tb.Memory.MaxTraces)
			},
		},
		{
			name: "memory backend with custom value",
			configMap: map[string]any{
				"memory": map[string]any{
					"max_traces": 50000,
				},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.Memory)
				assert.EqualValues(t, 50000, tb.Memory.MaxTraces)
			},
		},
		{
			name: "memory backend rejects zero max traces",
			configMap: map[string]any{
				"memory": map[string]any{
					"max_traces": 0,
				},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.ErrorContains(t, confmap.Validate(tb), "max traces must be greater than zero")
			},
		},
		{
			name: "badger backend with defaults",
			configMap: map[string]any{
				"badger": map[string]any{
					"ephemeral": true,
				},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.Badger)
				assert.True(t, tb.Badger.Ephemeral)
			},
		},
		{
			name: "grpc backend with defaults and case-insensitive balancer names",
			configMap: map[string]any{
				"grpc": map[string]any{
					"endpoint":      "localhost:17271",
					"balancer_name": "ROUND_ROBIN",
					"writer": map[string]any{
						"endpoint":      "localhost:17272",
						"balancer_name": "PICK_FIRST",
					},
				},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.GRPC)
				assert.Equal(t, "localhost:17271", tb.GRPC.ClientConfig.Endpoint)
				assert.Equal(t, "localhost:17272", tb.GRPC.Writer.Endpoint)
				assert.Equal(t, "round_robin", tb.GRPC.BalancerName)
				assert.Equal(t, "pick_first", tb.GRPC.Writer.BalancerName)
				require.NotEmpty(t, tb.GRPC.Timeout)
				require.NoError(t, confmap.Validate(tb))
			},
		},
		{
			name: "cassandra backend with defaults",
			configMap: map[string]any{
				"cassandra": map[string]any{},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.Cassandra)
				assert.True(t, tb.Cassandra.Index.Tags)
				assert.True(t, tb.Cassandra.Index.ProcessTags)
				assert.True(t, tb.Cassandra.Index.Logs)
			},
		},
		{
			name: "elasticsearch backend with defaults",
			configMap: map[string]any{
				"elasticsearch": map[string]any{},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.Elasticsearch)
			},
		},
		{
			name: "opensearch backend with defaults",
			configMap: map[string]any{
				"opensearch": map[string]any{},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.Opensearch)
			},
		},
		{
			name: "clickhouse backend with defaults",
			configMap: map[string]any{
				"clickhouse": map[string]any{
					"addresses": []any{"localhost:9000"},
				},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.ClickHouse)
				assert.Equal(t, clickhouse.DefaultConfiguration().DefaultSearchDepth, tb.ClickHouse.DefaultSearchDepth)
				assert.Equal(t, clickhouse.DefaultConfiguration().AttributeMetadataCacheTTL, tb.ClickHouse.AttributeMetadataCacheTTL)
				assert.Equal(t, clickhouse.DefaultConfiguration().AttributeMetadataCacheMaxSize, tb.ClickHouse.AttributeMetadataCacheMaxSize)
				require.NoError(t, confmap.Validate(tb))
			},
		},
		{
			name: "clickhouse backend rejects a negative search depth",
			configMap: map[string]any{
				"clickhouse": map[string]any{
					"addresses":            []any{"localhost:9000"},
					"default_search_depth": -1,
				},
			},
			expectError: true,
		},
		{
			name: "clickhouse backend keeps an explicitly configured zero",
			configMap: map[string]any{
				"clickhouse": map[string]any{
					"addresses":                         []any{"localhost:9000"},
					"attribute_metadata_cache_ttl":      0,
					"attribute_metadata_cache_max_size": 0,
				},
			},
			expectError: false,
			validateFunc: func(t *testing.T, tb *TraceBackend) {
				require.NotNil(t, tb.ClickHouse)
				assert.Zero(t, tb.ClickHouse.AttributeMetadataCacheTTL)
				assert.Zero(t, tb.ClickHouse.AttributeMetadataCacheMaxSize)
				require.NoError(t, confmap.Validate(tb))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := confmap.NewFromStringMap(tt.configMap)
			var tb TraceBackend
			err := tb.Unmarshal(conf)

			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				if tt.validateFunc != nil {
					tt.validateFunc(t, &tb)
				}
			}
		})
	}
}

func TestMetricBackendUnmarshal(t *testing.T) {
	tests := []struct {
		name         string
		configMap    map[string]any
		expectError  bool
		validateFunc func(*testing.T, *MetricBackend)
	}{
		{
			name: "prometheus backend with defaults",
			configMap: map[string]any{
				"prometheus": map[string]any{},
			},
			expectError: false,
			validateFunc: func(t *testing.T, mb *MetricBackend) {
				require.NotNil(t, mb.Prometheus)
			},
		},
		{
			name: "elasticsearch backend",
			configMap: map[string]any{
				"elasticsearch": map[string]any{},
			},
			expectError: false,
			validateFunc: func(t *testing.T, mb *MetricBackend) {
				require.NotNil(t, mb.Elasticsearch)
			},
		},
		{
			name: "opensearch backend",
			configMap: map[string]any{
				"opensearch": map[string]any{},
			},
			expectError: false,
			validateFunc: func(t *testing.T, mb *MetricBackend) {
				require.NotNil(t, mb.Opensearch)
			},
		},
		{
			name: "clickhouse backend",
			configMap: map[string]any{
				"clickhouse": map[string]any{},
			},
			expectError: false,
			validateFunc: func(t *testing.T, mb *MetricBackend) {
				require.NotNil(t, mb.ClickHouse)
				assert.Equal(t, clickhouse.DefaultConfiguration().Database, mb.ClickHouse.Database)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := confmap.NewFromStringMap(tt.configMap)
			var mb MetricBackend
			err := mb.Unmarshal(conf)

			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				if tt.validateFunc != nil {
					tt.validateFunc(t, &mb)
				}
			}
		})
	}
}

func getStorageKeys(t reflect.Type) []string {
	var keys []string
	for field := range t.Fields() {
		tag := field.Tag.Get("mapstructure")
		if tag != "" && tag != ",squash" {
			keys = append(keys, tag)
		}
	}
	return keys
}

func TestTraceBackendExclusive(t *testing.T) {
	keys := getStorageKeys(reflect.TypeFor[TraceBackend]())
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			key1 := keys[i]
			key2 := keys[j]
			t.Run(fmt.Sprintf("%s+%s", key1, key2), func(t *testing.T) {
				conf := confmap.NewFromStringMap(map[string]any{
					key1: map[string]any{},
					key2: map[string]any{},
				})
				var tb TraceBackend
				err := tb.Unmarshal(conf)
				require.NoError(t, err)

				err = tb.Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "multiple backend types found")
			})
		}
	}
}

func TestTraceBackendElasticsearchDefaultsValidate(t *testing.T) {
	// The defaults the loader starts from must always pass the backend's own
	// validation, so a stock elasticsearch configuration can never fail to
	// start on the read-limit checks in Configuration.Validate.
	conf := confmap.NewFromStringMap(map[string]any{
		"elasticsearch": map[string]any{},
	})
	var tb TraceBackend
	require.NoError(t, tb.Unmarshal(conf))
	require.NotNil(t, tb.Elasticsearch)
	require.NoError(t, tb.Elasticsearch.Validate())
}

func TestTraceBackendValidateMemoryMaxTraces(t *testing.T) {
	// confmap.Validate recurses into the backend structs, so it cannot detect
	// whether TraceBackend.Validate itself enforces the memory constraints.
	// remote-storage reaches TraceBackend.Validate through Config.Validate, so
	// these cases assert on that path directly.
	tests := []struct {
		name        string
		maxTraces   any
		omit        bool
		expectedErr string
	}{
		{
			name: "default max traces is valid",
			omit: true,
		},
		{
			name:      "positive max traces is valid",
			maxTraces: 1,
		},
		{
			name:        "zero max traces is rejected",
			maxTraces:   0,
			expectedErr: "max traces must be greater than zero",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			memoryConf := map[string]any{}
			if !test.omit {
				memoryConf["max_traces"] = test.maxTraces
			}
			conf := confmap.NewFromStringMap(map[string]any{
				"memory": memoryConf,
			})
			var tb TraceBackend
			require.NoError(t, tb.Unmarshal(conf))

			err := tb.Validate()
			if test.expectedErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.expectedErr)
		})
	}
}

func TestConfigValidateMemoryMaxTraces(t *testing.T) {
	// End-to-end check of the Viper path used by remote-storage: an invalid
	// max_traces must be caught by Config.Validate rather than only by the
	// store constructor.
	conf := confmap.NewFromStringMap(map[string]any{
		"memory": map[string]any{
			"max_traces": 0,
		},
	})
	var tb TraceBackend
	require.NoError(t, tb.Unmarshal(conf))

	cfg := &Config{
		TraceBackends: map[string]TraceBackend{
			"some-backend": tb,
		},
	}
	err := cfg.Validate()
	require.ErrorContains(t, err, "max traces must be greater than zero")
}

func TestMetricBackendExclusive(t *testing.T) {
	keys := getStorageKeys(reflect.TypeFor[MetricBackend]())
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			key1 := keys[i]
			key2 := keys[j]
			t.Run(fmt.Sprintf("%s+%s", key1, key2), func(t *testing.T) {
				conf := confmap.NewFromStringMap(map[string]any{
					key1: map[string]any{},
					key2: map[string]any{},
				})
				var mb MetricBackend
				err := mb.Unmarshal(conf)
				require.NoError(t, err)

				err = mb.Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "multiple backend types found")
			})
		}
	}
}

func TestTraceBackendValidate(t *testing.T) {
	validClickHouse := clickhouse.DefaultConfiguration()
	validClickHouse.Addresses = []string{"127.0.0.1:9000"}

	validCassandra := cassandra.NewOptions()
	validCassandra.Connection.Servers = []string{"http://127.0.0.1:9042"}

	tests := []struct {
		name        string
		backend     TraceBackend
		expectedErr string
	}{
		{
			name: "valid memory",
			backend: TraceBackend{
				Memory: &memory.Configuration{MaxTraces: 1000},
			},
		},
		{
			name: "invalid memory",
			backend: TraceBackend{
				Memory: &memory.Configuration{MaxTraces: 0},
			},
			expectedErr: "memory: max traces must be greater than zero",
		},
		{
			name: "valid badger",
			backend: TraceBackend{
				Badger: badger.DefaultConfig(),
			},
		},
		{
			name: "valid grpc",
			backend: TraceBackend{
				GRPC: &grpc.Config{},
			},
		},
		{
			name: "valid cassandra",
			backend: TraceBackend{
				Cassandra: validCassandra,
			},
		},
		{
			name: "invalid cassandra",
			backend: TraceBackend{
				Cassandra: &cassandra.Options{},
			},
			expectedErr: "cassandra: Connection.Servers: non zero value required",
		},
		{
			name: "valid elasticsearch",
			backend: TraceBackend{
				Elasticsearch: &escfg.Configuration{
					Servers: []string{"http://127.0.0.1:9200"},
				},
			},
		},
		{
			name: "invalid elasticsearch",
			backend: TraceBackend{
				Elasticsearch: &escfg.Configuration{},
			},
			expectedErr: "elasticsearch: Servers: non zero value required",
		},
		{
			name: "valid opensearch",
			backend: TraceBackend{
				Opensearch: &escfg.Configuration{
					Servers: []string{"http://127.0.0.1:9200"},
				},
			},
		},
		{
			name: "invalid opensearch",
			backend: TraceBackend{
				Opensearch: &escfg.Configuration{},
			},
			expectedErr: "opensearch: Servers: non zero value required",
		},
		{
			name: "valid clickhouse",
			backend: TraceBackend{
				ClickHouse: &validClickHouse,
			},
		},
		{
			name: "invalid clickhouse",
			backend: TraceBackend{
				ClickHouse: &clickhouse.Configuration{},
			},
			expectedErr: "clickhouse: Addresses: non zero value required",
		},
		{
			name:        "empty configuration",
			backend:     TraceBackend{},
			expectedErr: "empty configuration",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.backend.Validate()
			if tt.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.expectedErr)
			}
		})
	}
}

func TestMetricBackendValidate(t *testing.T) {
	validClickHouse := clickhouse.DefaultConfiguration()
	validClickHouse.Addresses = []string{"127.0.0.1:9000"}

	tests := []struct {
		name        string
		backend     MetricBackend
		expectedErr string
	}{
		{
			name: "valid prometheus",
			backend: MetricBackend{
				Prometheus: &PrometheusConfiguration{
					Configuration: promcfg.Configuration{
						ServerURL: "http://localhost:9090",
					},
				},
			},
		},
		{
			name: "invalid prometheus missing ServerURL",
			backend: MetricBackend{
				Prometheus: &PrometheusConfiguration{
					Configuration: promcfg.Configuration{},
				},
			},
			expectedErr: "prometheus: ServerURL: non zero value required",
		},
		{
			name: "invalid prometheus latency unit",
			backend: MetricBackend{
				Prometheus: &PrometheusConfiguration{
					Configuration: promcfg.Configuration{
						ServerURL:   "http://localhost:9090",
						LatencyUnit: "hours",
					},
				},
			},
			expectedErr: `prometheus: latency_unit must be "ms" or "s"`,
		},
		{
			name: "valid elasticsearch",
			backend: MetricBackend{
				Elasticsearch: &escfg.Configuration{
					Servers: []string{"http://127.0.0.1:9200"},
				},
			},
		},
		{
			name: "invalid elasticsearch",
			backend: MetricBackend{
				Elasticsearch: &escfg.Configuration{},
			},
			expectedErr: "elasticsearch: Servers: non zero value required",
		},
		{
			name: "valid opensearch",
			backend: MetricBackend{
				Opensearch: &escfg.Configuration{
					Servers: []string{"http://127.0.0.1:9200"},
				},
			},
		},
		{
			name: "invalid opensearch",
			backend: MetricBackend{
				Opensearch: &escfg.Configuration{},
			},
			expectedErr: "opensearch: Servers: non zero value required",
		},
		{
			name: "valid clickhouse",
			backend: MetricBackend{
				ClickHouse: &validClickHouse,
			},
		},
		{
			name: "invalid clickhouse",
			backend: MetricBackend{
				ClickHouse: &clickhouse.Configuration{},
			},
			expectedErr: "clickhouse: Addresses: non zero value required",
		},
		{
			name:        "empty configuration",
			backend:     MetricBackend{},
			expectedErr: "empty configuration",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.backend.Validate()
			if tt.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.expectedErr)
			}
		})
	}
}

func TestConfigValidate_BackendErrors(t *testing.T) {
	tests := []struct {
		name        string
		config      Config
		expectedErr string
	}{
		{
			name: "invalid trace backend wraps with storage name",
			config: Config{
				TraceBackends: map[string]TraceBackend{
					"my-es": {
						Elasticsearch: &escfg.Configuration{},
					},
				},
			},
			expectedErr: "trace storage 'my-es': elasticsearch: Servers: non zero value required",
		},
		{
			name: "invalid metric backend wraps with storage name",
			config: Config{
				TraceBackends: map[string]TraceBackend{
					"mem": {
						Memory: &memory.Configuration{MaxTraces: 1000},
					},
				},
				MetricBackends: map[string]MetricBackend{
					"my-prom": {
						Prometheus: &PrometheusConfiguration{},
					},
				},
			},
			expectedErr: "metric storage 'my-prom': prometheus: ServerURL: non zero value required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			require.ErrorContains(t, err, tt.expectedErr)
		})
	}
}
