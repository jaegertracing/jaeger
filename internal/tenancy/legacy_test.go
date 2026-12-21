// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tenancy

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestValidateLegacyOptions(t *testing.T) {
	tests := []struct {
		name        string
		gateEnabled bool
		legacy      Options
		expectedErr string
	}{
		{
			name:        "gate disabled, block enabled",
			gateEnabled: false,
			legacy:      Options{Enabled: true},
		},
		{
			name:        "gate enabled, block not enabled",
			gateEnabled: true,
			legacy:      Options{Header: "x-scope"},
		},
		{
			name:        "gate enabled, block enabled",
			gateEnabled: true,
			legacy:      Options{Enabled: true},
			expectedErr: "multi_tenancy is not accepted in this location: " +
				"move the block to jaeger_storage.multi_tenancy " +
				"(remote-storage binary: top-level multi_tenancy), " +
				"or disable the feature gate jaeger.tenancy.config.rejectLegacyLocations",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testutils.SetFeatureGate(t, RejectLegacyLocationsGate, test.gateEnabled)
			err := ValidateLegacyOptions(test.legacy)
			if test.expectedErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, test.expectedErr)
		})
	}
}

func TestResolvedOptions(t *testing.T) {
	owner := Options{
		Enabled: true,
		Header:  "x-owner",
		Tenants: []string{"acme"},
	}
	legacy := Options{
		Enabled: true,
		Header:  "x-legacy",
		Tenants: []string{"globex"},
	}
	tests := []struct {
		name     string
		owner    Options
		legacy   Options
		expected Options
		// expectedWarning is the message of the one warning, and
		// expectedMigration is its migration field.
		expectedWarning   string
		expectedMigration string
	}{
		{
			name:     "neither block is enabled",
			owner:    Options{},
			legacy:   Options{Header: "x-legacy"},
			expected: Options{Header: "x-legacy"},
		},
		{
			name:     "only the block of the owner is enabled",
			owner:    owner,
			legacy:   Options{},
			expected: owner,
		},
		{
			name:            "only the legacy block is enabled",
			owner:           Options{},
			legacy:          legacy,
			expected:        legacy,
			expectedWarning: "multi_tenancy under jaeger_query is deprecated",
			expectedMigration: "move the block to jaeger_storage.multi_tenancy " +
				"(remote-storage binary: top-level multi_tenancy). " +
				"In the jaeger binary the exporter then requires the tenancy header: " +
				"set include_metadata on each receiver and add the header to " +
				"metadata_keys of each batching stage",
		},
		{
			name:            "both blocks are enabled",
			owner:           owner,
			legacy:          legacy,
			expected:        owner,
			expectedWarning: "multi_tenancy under jaeger_query is deprecated and is ignored",
			expectedMigration: "remove the block; jaeger_storage.multi_tenancy " +
				"(remote-storage binary: top-level multi_tenancy) is enabled and replaces it",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			got := ResolvedOptions(test.owner, test.legacy, "jaeger_query", zap.New(core))
			assert.Equal(t, test.expected, got)
			if test.expectedWarning == "" {
				assert.Empty(t, logs.All())
				return
			}
			require.Len(t, logs.All(), 1)
			entry := logs.All()[0]
			assert.Equal(t, test.expectedWarning, entry.Message)
			assert.Equal(t, test.expectedMigration, entry.ContextMap()["migration"])
		})
	}
}
