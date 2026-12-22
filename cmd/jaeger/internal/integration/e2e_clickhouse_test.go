// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/confmap"
	"go.yaml.in/yaml/v3"

	"github.com/jaegertracing/jaeger/internal/jconfmap"
	"github.com/jaegertracing/jaeger/internal/storage/integration"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
	ch "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
)

// clickHouseConfigFile is the configuration that every ClickHouse suite runs the Jaeger
// binary with.
const clickHouseConfigFile = "../../config-clickhouse.yaml"

// runClickHouseStorageSuite runs the span store suite against a Jaeger binary that reads
// clickHouseConfigFile with configOverlays merged over it, after the cluster overlay when
// the server is a cluster. The storage name also names the metrics snapshot of the run.
func runClickHouseStorageSuite(t *testing.T, configOverlays []string, storage string) {
	s := &E2EStorageIntegration{
		ConfigFile:   clickHouseConfigFile,
		FeatureGates: paginationGates,
		StorageIntegration: integration.StorageIntegration{
			CleanUp:      purge,
			Capabilities: capabilities.ClickHouseE2E(),
		},
	}
	if integration.ClickHouseClusterName() != "" {
		// clickHouseConfigFile has the table engine of a single node. The cluster overlay
		// replaces it with the engine of the cluster, whose name the overlay reads from the
		// environment.
		s.ConfigOverlays = append(s.ConfigOverlays, "testdata/overlay-clickhouse-cluster.yaml")
		s.PropagateEnvVars = []string{integration.ClickHouseClusterNameEnvVar}
	}
	s.ConfigOverlays = append(s.ConfigOverlays, configOverlays...)
	s.e2eInitialize(t, storage)
	s.RunSpanStoreTests(t)
}

func TestClickHouseStorage(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	if integration.ClickHouseClusterName() != "" {
		integration.RecreateClickHouseDatabase(t, "jaeger")
	}
	runClickHouseStorageSuite(t, nil, "clickhouse")
}

// runClickHouseStorageSuiteWithLayout runs the span store suite against a database that it
// creates anew, whose tables are in attributeLayout and have the hoisted columns. Each such
// run needs a database of its own, because the backend neither adds a column to an existing
// table nor converts its layout. The storage
// name keeps the metrics snapshot of the run apart from the snapshot of the plain run, which
// is the one that CI compares.
func runClickHouseStorageSuiteWithLayout(t *testing.T, database string, attributeLayout string, storage string) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	integration.RecreateClickHouseDatabase(t, database)
	overlay := writeClickHouseHoistedAttributesOverlay(t, database, attributeLayout)
	runClickHouseStorageSuite(t, []string{overlay}, storage)
}

// TestClickHouseStorage_HoistedAttributes runs the same suite against tables with hoisted
// columns, so every search must return what it returns without them.
func TestClickHouseStorage_HoistedAttributes(t *testing.T) {
	runClickHouseStorageSuiteWithLayout(t, "jaeger_hoisted", "nested", "clickhouse_hoisted")
}

// TestClickHouseStorage_MapLayout runs the same suite against tables in the map attribute
// layout, which also have the hoisted columns.
func TestClickHouseStorage_MapLayout(t *testing.T) {
	runClickHouseStorageSuiteWithLayout(t, "jaeger_map", "map", "clickhouse_map")
}

// writeClickHouseHoistedAttributesOverlay writes a configuration overlay for
// clickHouseConfigFile and returns its path. In the merged configuration both backends use
// database and attributeLayout, and the trace backend hoists the attributes of the
// integration.ClickHouseHoistedAttributes list. The overlay is generated, not committed, so
// that this list stays the only copy of the hoisted attributes.
func writeClickHouseHoistedAttributesOverlay(t *testing.T, database string, attributeLayout string) string {
	// confmap encodes an entry from the mapstructure tags that the backend decodes it with, so
	// a field that ch.HoistedAttribute gains reaches the configuration with no change here.
	hoistedEntries := make([]map[string]any, 0, len(integration.ClickHouseHoistedAttributes))
	for _, attribute := range integration.ClickHouseHoistedAttributes {
		entry := confmap.New()
		require.NoError(t, entry.Marshal(attribute))
		hoistedEntries = append(hoistedEntries, entry.ToStringMap())
	}
	overlay := map[string]any{
		"extensions": map[string]any{
			"jaeger_storage": map[string]any{
				"backends": map[string]any{
					"some-storage": map[string]any{
						"clickhouse": map[string]any{
							"database":           database,
							"attribute_layout":   attributeLayout,
							"hoisted_attributes": hoistedEntries,
						},
					},
				},
				"metric_backends": map[string]any{
					"some-metrics": map[string]any{
						"clickhouse": map[string]any{
							"database": database,
							// The metric backend opens the same tables, so it has to name
							// their layout as well.
							"attribute_layout": attributeLayout,
						},
					},
				},
			},
		},
	}

	overlayYAML, err := yaml.Marshal(overlay)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "overlay-clickhouse-hoisted-attributes.yaml")
	require.NoError(t, os.WriteFile(path, overlayYAML, 0o600))
	t.Logf("Configuration overlay %s:\n%s", path, overlayYAML)
	return path
}

// TestWriteClickHouseHoistedAttributesOverlay checks the configuration that the Jaeger binary
// resolves from clickHouseConfigFile and the overlay: both backends take the database and the
// layout from the overlay, the trace backend also takes the hoisted attributes that the direct
// suite uses, and both keep the other settings of clickHouseConfigFile. It needs no ClickHouse
// server.
func TestWriteClickHouseHoistedAttributesOverlay(t *testing.T) {
	overlayPath := writeClickHouseHoistedAttributesOverlay(t, "jaeger_hoisted", "map")

	// The overlay holds only the settings that it changes, so that every other setting of
	// these suites comes from clickHouseConfigFile.
	overlayYAML, err := os.ReadFile(overlayPath)
	require.NoError(t, err)
	var overlay map[string]any
	require.NoError(t, yaml.Unmarshal(overlayYAML, &overlay))
	require.ElementsMatch(t, []string{
		"extensions::jaeger_storage::backends::some-storage::clickhouse::database",
		"extensions::jaeger_storage::backends::some-storage::clickhouse::attribute_layout",
		"extensions::jaeger_storage::backends::some-storage::clickhouse::hoisted_attributes",
		"extensions::jaeger_storage::metric_backends::some-metrics::clickhouse::database",
		"extensions::jaeger_storage::metric_backends::some-metrics::clickhouse::attribute_layout",
	}, confmap.NewFromStringMap(overlay).AllKeys())

	settings := jconfmap.ResolverSettings()
	settings.URIs = []string{
		"file:" + clickHouseConfigFile,
		"file:" + overlayPath,
	}
	resolver, err := confmap.NewResolver(settings)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Shutdown(context.Background())) })
	conf, err := resolver.Resolve(context.Background())
	require.NoError(t, err)

	traceBackend, err := conf.Sub("extensions::jaeger_storage::backends::some-storage::clickhouse")
	require.NoError(t, err)
	traceCfg := ch.DefaultConfiguration()
	require.NoError(t, traceBackend.Unmarshal(&traceCfg))
	require.Equal(t, "jaeger_hoisted", traceCfg.Database)
	require.Equal(t, "map", traceCfg.AttributeLayout)
	require.Equal(t, integration.ClickHouseHoistedAttributes, traceCfg.HoistedAttributes)
	require.Equal(t, []string{"localhost:9000"}, traceCfg.Addresses)
	require.True(t, traceCfg.CreateSchema)

	metricBackend, err := conf.Sub("extensions::jaeger_storage::metric_backends::some-metrics::clickhouse")
	require.NoError(t, err)
	metricCfg := ch.DefaultConfiguration()
	require.NoError(t, metricBackend.Unmarshal(&metricCfg))
	require.Equal(t, "jaeger_hoisted", metricCfg.Database)
	require.Equal(t, "map", metricCfg.AttributeLayout)
	require.Equal(t, []string{"localhost:9000"}, metricCfg.Addresses)
}

func TestClickHouseStorage_BackwardCompatibility(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	runBackwardCompatibilityTests(t, "clickhouse", E2EStorageIntegration{
		ConfigFile: clickHouseConfigFile,
	}, compatScenario{
		Name: "feature gates disabled on both old writer and new reader",
		Capabilities: capabilities.
			E2EWithoutNativeFilters().
			WithoutPagination().
			WithoutSpanSorting(),
	})
}
