// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/integration/capabilities"
)

func TestRunBackwardCompatibilityTests_SkipsWithoutEnv(t *testing.T) {
	t.Setenv(oldBinaryEnvVar, "")
	t.Setenv(oldConfigDirEnvVar, "")

	// Verify that runBackwardCompatibilityTests skips without panicking when env vars are missing
	runBackwardCompatibilityTests(t, "memory", E2EStorageIntegration{}, compatScenario{
		Name:         "feature gates disabled on both old writer and new reader",
		Capabilities: capabilities.Memory(),
	})
}

func TestMustSkipForWriterVersion(t *testing.T) {
	tests := []struct {
		name             string
		writerVersion    string
		minWriterVersion string
		wantSkip         bool
		wantContains     string
	}{
		{
			name:             "no minimum never skips",
			writerVersion:    "v2.23.0",
			minWriterVersion: "",
			wantSkip:         false,
		},
		{
			name:             "main baseline never skips for a minimum",
			writerVersion:    oldVersionMain,
			minWriterVersion: "v2.24.0",
			wantSkip:         false,
		},
		{
			name:             "missing writer version skips when a minimum is set",
			writerVersion:    "",
			minWriterVersion: "v2.24.0",
			wantSkip:         true,
			wantContains:     oldVersionEnvVar,
		},
		{
			name:             "older release skips",
			writerVersion:    "v2.23.0",
			minWriterVersion: "v2.24.0",
			wantSkip:         true,
			wantContains:     "predates",
		},
		{
			name:             "same release runs",
			writerVersion:    "v2.24.0",
			minWriterVersion: "v2.24.0",
			wantSkip:         false,
		},
		{
			name:             "newer release runs",
			writerVersion:    "v2.25.0",
			minWriterVersion: "v2.24.0",
			wantSkip:         false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skip, reason := mustSkipForWriterVersion(t, tt.writerVersion, tt.minWriterVersion)
			assert.Equal(t, tt.wantSkip, skip)
			if tt.wantSkip {
				assert.Contains(t, reason, tt.wantContains)
				return
			}
			assert.Empty(t, reason)
		})
	}
}

func TestCompareReleaseVersions(t *testing.T) {
	tests := []struct {
		name    string
		a, b    string
		want    int
		wantErr bool
	}{
		{name: "equal", a: "v2.24.0", b: "v2.24.0", want: 0},
		{name: "less", a: "v2.23.0", b: "v2.24.0", want: -1},
		{name: "greater", a: "v2.25.1", b: "v2.24.0", want: 1},
		{name: "patch less", a: "v2.24.0", b: "v2.24.1", want: -1},
		{name: "missing v", a: "2.24.0", b: "v2.24.0", wantErr: true},
		{name: "too few parts", a: "v2.24", b: "v2.24.0", wantErr: true},
		{name: "non numeric", a: "v2.x.0", b: "v2.24.0", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := compareReleaseVersions(tt.a, tt.b)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOldRevisionConfig(t *testing.T) {
	oldDir := t.TempDir()
	hoisted := "config-overlays/clickhouse-hoisted-attributes.yaml"
	layout := "config-overlays/clickhouse-layout.yaml"
	oldOverlayDir := filepath.Join(oldDir, "internal", "integration", "config-overlays")
	require.NoError(t, os.MkdirAll(oldOverlayDir, 0o755))
	for _, overlay := range []string{hoisted, layout} {
		require.NoError(t, os.WriteFile(filepath.Join(oldDir, "internal", "integration", overlay), nil, 0o644))
	}

	t.Run("without overlays", func(t *testing.T) {
		config, overlays := oldRevisionConfig(oldDir, "../../config-clickhouse.yaml", nil)
		assert.Equal(t, filepath.Join(oldDir, "config-clickhouse.yaml"), config)
		assert.Empty(t, overlays)
	})

	t.Run("overlays come from the earlier checkout", func(t *testing.T) {
		config, overlays := oldRevisionConfig(oldDir, "../../config-clickhouse.yaml", []string{
			"config-overlays/clickhouse-hoisted-attributes.yaml",
			"config-overlays/clickhouse-layout.yaml",
		})
		assert.Equal(t, filepath.Join(oldDir, "config-clickhouse.yaml"), config)
		assert.Equal(t, []string{
			filepath.Join(oldDir, "internal", "integration", "config-overlays", "clickhouse-hoisted-attributes.yaml"),
			filepath.Join(oldDir, "internal", "integration", "config-overlays", "clickhouse-layout.yaml"),
		}, overlays)
	})

	t.Run("overlay missing from the earlier checkout comes from this checkout", func(t *testing.T) {
		missing := "config-overlays/clickhouse-cluster.yaml"
		config, overlays := oldRevisionConfig(oldDir, "../../config-clickhouse.yaml", []string{hoisted, missing, layout})
		assert.Equal(t, filepath.Join(oldDir, "config-clickhouse.yaml"), config)
		assert.Equal(t, []string{
			filepath.Join(oldDir, "internal", "integration", hoisted),
			missing,
			filepath.Join(oldDir, "internal", "integration", layout),
		}, overlays)
	})
}

func TestRunBackwardCompatibilityTests_SkipsPredatingWriter(t *testing.T) {
	t.Setenv(oldBinaryEnvVar, "/bin/true")
	t.Setenv(oldConfigDirEnvVar, t.TempDir())
	t.Setenv(oldVersionEnvVar, "v2.23.0")

	// The scenario must skip before e2eInitialize tries to start a real Jaeger.
	runBackwardCompatibilityTests(t, "memory", E2EStorageIntegration{
		ConfigFile: "config.yaml",
	}, compatScenario{
		Name:             "requires a newer writer",
		MinWriterVersion: "v2.24.0",
		Setup: func(t *testing.T) {
			t.Error("Setup must not run for a scenario that skips")
		},
		Capabilities: capabilities.Memory(),
	})
}
