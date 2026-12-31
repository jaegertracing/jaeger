// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"testing"

	"github.com/jaegertracing/jaeger/internal/storage/integration"
	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
)

func TestBadgerStorage(t *testing.T) {
	integration.SkipUnlessEnv(t, integration.StorageBadger)

	s := &E2EStorageIntegration{
		FeatureGates:     []string{"jaeger.badger.operationIndex"},
		ConfigFile:       "../../config-badger.yaml",
		FeatureGates:     queryGates,
		PropagateEnvVars: []string{"BADGER_METRICS_UPDATE_INTERVAL"},
		StorageIntegration: integration.StorageIntegration{
			CleanUp:      purge,
			Capabilities: capabilities.Badger(),
		},
	}
	s.e2eInitialize(t, "badger")
	s.RunAll(t)
}
