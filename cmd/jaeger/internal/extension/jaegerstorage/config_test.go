// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerstorage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/confmap/confmaptest"

	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func loadConf(t *testing.T, config string) *confmap.Conf {
	d := t.TempDir()
	f := filepath.Join(d, "config.yaml")
	require.NoError(t, os.WriteFile(f, []byte(config), 0o644))
	cm, err := confmaptest.LoadConf(f)
	require.NoError(t, err)
	return cm
}

func TestConfigValidateNoBackends(t *testing.T) {
	conf := loadConf(t, `
backends:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	require.EqualError(t, cfg.Validate(), "at least one storage backend is required")
}

func TestConfigValidateEmptyBackend(t *testing.T) {
	conf := loadConf(t, `
backends:
  some_storage:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	require.EqualError(t, cfg.Validate(), "trace storage 'some_storage': empty configuration")
}

// The collector validates a configuration with confmap.Validate, and only
// that walk reaches the legacy multi_tenancy block inside a gRPC backend.
func TestConfigValidateLegacyTenancyOfGRPCBackend(t *testing.T) {
	conf := loadConf(t, `
backends:
  some_storage:
    grpc:
      endpoint: localhost:17271
      multi_tenancy:
        enabled: true
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))

	testutils.SetFeatureGate(t, tenancy.RejectLegacyLocationsGate, false)
	require.NoError(t, confmap.Validate(cfg))

	testutils.SetFeatureGate(t, tenancy.RejectLegacyLocationsGate, true)
	require.ErrorContains(t, confmap.Validate(cfg), "backends::some_storage::grpc: multi_tenancy is not accepted in this location")
}

func TestConfigMultiTenancy(t *testing.T) {
	conf := loadConf(t, `
multi_tenancy:
  enabled: true
  header: x-scope
  tenants: [acme, globex]
backends:
  some_storage:
    memory:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.Equal(t,
		tenancy.Options{
			Enabled: true,
			Header:  "x-scope",
			Tenants: []string{"acme", "globex"},
		},
		cfg.Tenancy,
	)
}

func TestConfigValidateMultiTenancy(t *testing.T) {
	tests := []struct {
		name          string
		tenants       string
		backend       string
		expectedError string
	}{
		{
			name:          "empty tenant list with a memory backend",
			tenants:       "[]",
			backend:       "memory:",
			expectedError: "multi-tenancy is enabled with an empty tenant list",
		},
		{
			name:    "empty tenant list with a non-memory backend",
			tenants: "[]",
			backend: "badger:",
		},
		{
			name:          "empty tenant name with a memory backend",
			tenants:       `[acme, ""]`,
			backend:       "memory:",
			expectedError: "multi_tenancy.tenants holds an empty tenant name",
		},
		{
			name:    "tenant list with a memory backend",
			tenants: "[acme]",
			backend: "memory:",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conf := loadConf(t, `
multi_tenancy:
  enabled: true
  tenants: `+test.tenants+`
backends:
  some_storage:
    `+test.backend+`
`)
			cfg := createDefaultConfig().(*Config)
			require.NoError(t, conf.Unmarshal(cfg))
			err := cfg.Validate()
			if test.expectedError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.expectedError)
		})
	}
}

func TestConfigDefaultMemory(t *testing.T) {
	conf := loadConf(t, `
backends:
  some_storage:
    memory:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.TraceBackends["some_storage"].Memory.MaxTraces)
}

func TestConfigDefaultBadger(t *testing.T) {
	conf := loadConf(t, `
backends:
  some_storage:
    badger:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.TraceBackends["some_storage"].Badger.TTL.Spans)
}

func TestConfigDefaultGRPC(t *testing.T) {
	conf := loadConf(t, `
backends:
  some_storage:
    grpc:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.TraceBackends["some_storage"].GRPC.Timeout)
}

func TestConfigDefaultCassandra(t *testing.T) {
	conf := loadConf(t, `
backends:
  some_storage:
    cassandra:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.TraceBackends["some_storage"].Cassandra.Configuration.Connection.Servers)
}

func TestConfigDefaultElasticsearch(t *testing.T) {
	conf := loadConf(t, `
backends:
  some_storage:
    elasticsearch:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.TraceBackends["some_storage"].Elasticsearch.Servers)
}

func TestConfigDefaultOpensearch(t *testing.T) {
	conf := loadConf(t, `
backends:
  some_storage:
    opensearch:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.TraceBackends["some_storage"].Opensearch.Servers)
}

func TestConfigDefaultPrometheus(t *testing.T) {
	conf := loadConf(t, `
metric_backends:
  some_metrics_storage:
    prometheus:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.MetricBackends["some_metrics_storage"].Prometheus.Configuration.ServerURL)
}

func TestConfigDefaultElasticsearchAsMetricsBackend(t *testing.T) {
	conf := loadConf(t, `
metric_backends:
  some_metrics_storage:
    elasticsearch:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.MetricBackends["some_metrics_storage"].Elasticsearch.Servers)
}

func TestConfigDefaultOpenSearchAsMetricsBackend(t *testing.T) {
	conf := loadConf(t, `
metric_backends:
  some_metrics_storage:
    opensearch:
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	assert.NotEmpty(t, cfg.MetricBackends["some_metrics_storage"].Opensearch.Servers)
}

func TestConfigDefaultClickHouseAsMetricsBackend(t *testing.T) {
	conf := loadConf(t, `
metric_backends:
  some_metrics_storage:
    clickhouse:
      addresses:
        - localhost:9000
`)
	cfg := createDefaultConfig().(*Config)
	require.NoError(t, conf.Unmarshal(cfg))
	require.NotNil(t, cfg.MetricBackends["some_metrics_storage"].ClickHouse)
	assert.NotEmpty(t, cfg.MetricBackends["some_metrics_storage"].ClickHouse.Addresses)
}
