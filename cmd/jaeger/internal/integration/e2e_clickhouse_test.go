// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"testing"

	"github.com/jaegertracing/jaeger/internal/storage/integration"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
)

// clickHouseConfigFile is the configuration that every ClickHouse suite runs the Jaeger
// binary with.
const clickHouseConfigFile = "../../config-clickhouse.yaml"

// runClickHouseStorageSuite runs the span store suite against a Jaeger binary that reads
// clickHouseConfigFile with configOverlays merged over it, after the cluster overlay when
// the server is a cluster. The binary runs with envVars, which the overlays read. The
// storage name also names the metrics snapshot of the run.
func runClickHouseStorageSuite(t *testing.T, configOverlays []string, envVars map[string]string, storage string) {
	s := &E2EStorageIntegration{
		ConfigFile:      clickHouseConfigFile,
		EnvVarOverrides: envVars,
		FeatureGates:    queryGates,
		StorageIntegration: integration.StorageIntegration{
			CleanUp:      purge,
			Capabilities: capabilities.ClickHouse(),
		},
	}
	if integration.ClickHouseClusterName() != "" {
		// clickHouseConfigFile has the table engine of a single node. The cluster overlay
		// replaces it with the engine of the cluster, whose name the overlay reads from the
		// environment.
		s.ConfigOverlays = append(s.ConfigOverlays, "config-overlays/clickhouse-cluster.yaml")
		s.PropagateEnvVars = []string{integration.ClickHouseClusterNameEnvVar}
		s.Capabilities = s.Capabilities.WithoutRepeatableReads()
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
	runClickHouseStorageSuite(t, nil, nil, "clickhouse")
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
	runClickHouseStorageSuite(t,
		[]string{
			"config-overlays/clickhouse-hoisted-attributes.yaml",
			"config-overlays/clickhouse-layout.yaml",
		},
		map[string]string{
			"CLICKHOUSE_DATABASE":         database,
			"CLICKHOUSE_ATTRIBUTE_LAYOUT": attributeLayout,
		},
		storage)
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

func TestClickHouseStorage_BackwardCompatibility(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	runBackwardCompatibilityTests(t, "clickhouse", E2EStorageIntegration{
		ConfigFile: clickHouseConfigFile,
	}, compatScenario{
		Name:     "same storage settings on both old writer and new reader",
		NewGates: queryGates,
		Capabilities: capabilities.
			ClickHouse().
			WithoutNativeFilters().
			WithoutPagination().
			WithoutSpanSorting(),
	})
}

// TestClickHouseStorage_BackwardCompatibility_MapLayout writes the corpus into tables in the
// map attribute layout, with the hoisted columns, with an earlier binary and reads it back with
// this revision. It runs with the overlays of TestClickHouseStorage_MapLayout over a database of
// its own, which it creates anew once the scenario is admitted. The map layout first ships in
// v2.24.0, so the latest-release baseline skips until that release exists, while the main
// baseline runs.
func TestClickHouseStorage_BackwardCompatibility_MapLayout(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	const database = "jaeger_compat_map"
	env := map[string]string{
		"CLICKHOUSE_DATABASE":         database,
		"CLICKHOUSE_ATTRIBUTE_LAYOUT": "map",
	}
	runBackwardCompatibilityTests(t, "clickhouse", E2EStorageIntegration{
		ConfigFile: clickHouseConfigFile,
		ConfigOverlays: []string{
			"config-overlays/clickhouse-hoisted-attributes.yaml",
			"config-overlays/clickhouse-layout.yaml",
		},
	}, compatScenario{
		Name:             "map attribute layout",
		MinWriterVersion: "v2.24.0",
		Setup: func(t *testing.T) {
			integration.RecreateClickHouseDatabase(t, database)
		},
		OldEnv:   env,
		NewEnv:   env,
		NewGates: queryGates,
		Capabilities: capabilities.
			ClickHouse().
			WithoutNativeFilters().
			WithoutPagination().
			WithoutSpanSorting(),
	})
}
