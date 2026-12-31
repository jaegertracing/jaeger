// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"testing"

	"github.com/jaegertracing/jaeger/internal/storage/integration"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
)

func TestCassandraStorage(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageCassandra)
	s := &E2EStorageIntegration{
		ConfigFile:   "../../config-cassandra.yaml",
		FeatureGates: queryGates,
		StorageIntegration: integration.StorageIntegration{
			CleanUp:      purge,
			Capabilities: capabilities.Cassandra(),
		},
	}
	s.e2eInitialize(t, "cassandra")
	s.RunSpanStoreTests(t)
}

func TestCassandraStorage_BackwardCompatibility(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageCassandra)
	runBackwardCompatibilityTests(t, "cassandra", E2EStorageIntegration{
		ConfigFile: "../../config-cassandra.yaml",
	}, compatScenario{
		Name:         "same storage settings on both old writer and new reader",
		NewGates:     queryGates,
		Capabilities: capabilities.Cassandra(),
	})
}
