// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package storagecleaner

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"
)

func TestStorageExtensionConfig(t *testing.T) {
	config := createDefaultConfig().(*Config)
	config.TraceStorage = "storage"
	err := config.Validate()
	require.NoError(t, err)
}

func TestStorageExtensionConfigError(t *testing.T) {
	config := createDefaultConfig().(*Config)
	err := config.Validate()
	require.ErrorContains(t, err, "non zero value required")
}

func TestConfigUnmarshalsJaegerStorage(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	require.Zero(t, cfg.StorageExtensionID)
	conf := confmap.NewFromStringMap(map[string]any{"storage_extension": "jaeger_storage/a"})
	require.NoError(t, conf.Unmarshal(cfg))
	require.Equal(t, component.MustNewIDWithName("jaeger_storage", "a"), cfg.StorageExtensionID)
}
