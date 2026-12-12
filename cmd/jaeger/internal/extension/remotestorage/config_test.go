// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package remotestorage

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestValidate(t *testing.T) {
	tests := []struct {
		name        string
		config      *Config
		expectedErr string
	}{
		{
			name:        "Empty config",
			config:      &Config{},
			expectedErr: "Storage: non zero value required",
		},
		{
			name: "Non empty-config",
			config: &Config{
				Storage: "some-storage",
			},
			expectedErr: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			if tt.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.Equal(t, tt.expectedErr, err.Error())
			}
		})
	}
}

func TestValidateLegacyTenancy(t *testing.T) {
	cfg := &Config{
		Storage:       "some-storage",
		TenancyLegacy: tenancy.Options{Enabled: true},
	}

	testutils.SetFeatureGate(t, tenancy.RejectLegacyLocationsGate, false)
	require.NoError(t, cfg.Validate())

	testutils.SetFeatureGate(t, tenancy.RejectLegacyLocationsGate, true)
	require.ErrorContains(t, cfg.Validate(), "move the block to jaeger_storage.multi_tenancy")
}
