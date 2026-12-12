// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/jaegertracing/jaeger/internal/storage/integration"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
)

// runClickHouseStorageSuite runs the span store suite against a Jaeger binary that reads
// configFile. The storage name also names the metrics snapshot of the run.
func runClickHouseStorageSuite(t *testing.T, configFile string, storage string) {
	s := &E2EStorageIntegration{
		ConfigFile:   configFile,
		FeatureGates: paginationGates,
		StorageIntegration: integration.StorageIntegration{
			CleanUp:      purge,
			Capabilities: capabilities.ClickHouseE2E(),
		},
	}
	s.e2eInitialize(t, storage)
	s.RunSpanStoreTests(t)
}

func TestClickHouseStorage(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	runClickHouseStorageSuite(t, "../../config-clickhouse.yaml", "clickhouse")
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
	config := writeClickHouseHoistedConfig(t, database, attributeLayout)
	runClickHouseStorageSuite(t, config, storage)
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

// writeClickHouseHoistedConfig writes a copy of config-clickhouse.yaml whose backends use
// database and whose trace backend stores attributes in attributeLayout and hoists the shared
// attribute list, and returns its path. The copy is derived, not committed, so it cannot
// drift from the config the plain run uses.
func writeClickHouseHoistedConfig(t *testing.T, database string, attributeLayout string) string {
	data, err := os.ReadFile("../../config-clickhouse.yaml")
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, yaml.Unmarshal(data, &config))
	jaegerStorage := config["extensions"].(map[string]any)["jaeger_storage"].(map[string]any)

	hoistedEntries := make([]map[string]string, 0, len(integration.ClickHouseHoistedAttributes))
	for _, attribute := range integration.ClickHouseHoistedAttributes {
		entry := map[string]string{
			"key":    attribute.Key,
			"level":  attribute.Level,
			"type":   attribute.Type,
			"column": attribute.Column,
		}
		if attribute.Codec != "" {
			entry["codec"] = attribute.Codec
		}
		hoistedEntries = append(hoistedEntries, entry)
	}
	traceBackend := jaegerStorage["backends"].(map[string]any)["some-storage"].(map[string]any)["clickhouse"].(map[string]any)
	traceBackend["database"] = database
	traceBackend["attribute_layout"] = attributeLayout
	traceBackend["hoisted_attributes"] = hoistedEntries
	metricBackend := jaegerStorage["metric_backends"].(map[string]any)["some-metrics"].(map[string]any)["clickhouse"].(map[string]any)
	metricBackend["database"] = database
	// The metric backend opens the same tables, so it has to name their layout as well.
	metricBackend["attribute_layout"] = attributeLayout

	hoistedYAML, err := yaml.Marshal(config)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config-clickhouse-hoisted.yaml")
	require.NoError(t, os.WriteFile(path, hoistedYAML, 0o600))
	return path
}

func TestClickHouseStorage_BackwardCompatibility(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	runBackwardCompatibilityTests(t, "clickhouse", E2EStorageIntegration{
		ConfigFile: "../../config-clickhouse.yaml",
	}, compatScenario{
		Name: "feature gates disabled on both old writer and new reader",
		Capabilities: capabilities.
			E2EWithoutNativeFilters().
			WithoutPagination().
			WithoutSpanSorting(),
	})
}

// TestClickHouseStorage_BackwardCompatibility_MapLayout writes the corpus into a map-layout
// table with an earlier binary and reads it back with this revision. The map layout first
// ships in v2.24.0, so the latest-release baseline skips until that release exists; the main
// baseline runs as soon as main can write the format. The config is generated in the test, so
// the write phase receives it through WriteConfigFile rather than looking for it in the earlier
// checkout.
func TestClickHouseStorage_BackwardCompatibility_MapLayout(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	integration.RecreateClickHouseDatabase(t, "jaeger_compat_map")
	config := writeClickHouseHoistedConfig(t, "jaeger_compat_map", "map")
	runBackwardCompatibilityTests(t, "clickhouse", E2EStorageIntegration{
		ConfigFile: config,
	}, compatScenario{
		Name:             "map attribute layout",
		MinWriterVersion: "v2.24.0",
		WriteConfigFile:  config,
		Capabilities: capabilities.
			E2EWithoutNativeFilters().
			WithoutPagination().
			WithoutSpanSorting(),
	})
}
