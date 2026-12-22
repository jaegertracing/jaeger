// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"testing"

	"github.com/jaegertracing/jaeger/internal/storage/integration"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
)

const (
	// clickHouseConfigFile is the configuration that every ClickHouse suite runs the Jaeger
	// binary with.
	clickHouseConfigFile = "../../config-clickhouse.yaml"

	// clickHouseHoistedAttributesOverlay is the overlay that the direct suite reads its
	// hoisted attributes from, so that the two suites cannot hoist different attributes.
	clickHouseHoistedAttributesOverlay = "../../../../internal/storage/integration/fixtures/overlay-clickhouse-hoisted-attributes.yaml"
)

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
// creates anew, whose tables are in the attribute layout of layoutOverlay and have the hoisted
// columns. The database is the one that layoutOverlay names. Each such
// run needs a database of its own, because the backend neither adds a column to an existing
// table nor converts its layout. The storage
// name keeps the metrics snapshot of the run apart from the snapshot of the plain run, which
// is the one that CI compares.
func runClickHouseStorageSuiteWithLayout(t *testing.T, database string, layoutOverlay string, storage string) {
	integration.SkipUnlessEnv(t, integration.StorageClickHouse)
	integration.RecreateClickHouseDatabase(t, database)
	runClickHouseStorageSuite(t, []string{clickHouseHoistedAttributesOverlay, layoutOverlay}, storage)
}

// TestClickHouseStorage_HoistedAttributes runs the same suite against tables with hoisted
// columns, so every search must return what it returns without them.
func TestClickHouseStorage_HoistedAttributes(t *testing.T) {
	runClickHouseStorageSuiteWithLayout(t, "jaeger_hoisted", "testdata/overlay-clickhouse-nested-layout.yaml", "clickhouse_hoisted")
}

// TestClickHouseStorage_MapLayout runs the same suite against tables in the map attribute
// layout, which also have the hoisted columns.
func TestClickHouseStorage_MapLayout(t *testing.T) {
	runClickHouseStorageSuiteWithLayout(t, "jaeger_map", "testdata/overlay-clickhouse-map-layout.yaml", "clickhouse_map")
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
