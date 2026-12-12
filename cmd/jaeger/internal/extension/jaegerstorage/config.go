// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerstorage

import (
	"go.opentelemetry.io/collector/confmap"

	"github.com/jaegertracing/jaeger/cmd/internal/storageconfig"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

var _ confmap.Validator = (*Config)(nil)

// Config embeds the shared storage configuration.
type Config struct {
	storageconfig.Config `mapstructure:",squash"`
	// Tenancy is the tenant list and the header name of every backend of this
	// extension and of every component that serves or writes its data.
	Tenancy tenancy.Options `mapstructure:"multi_tenancy"`
}

func (cfg *Config) Validate() error {
	// Delegate to shared validation logic
	if err := cfg.Config.Validate(); err != nil {
		return err
	}
	// A multi_tenancy block that a backend refuses fails at validation, before
	// any component starts, and also for a backend that no component uses.
	for _, backend := range cfg.TraceBackends {
		if err := backend.ValidateTenancy(cfg.Tenancy); err != nil {
			return err
		}
	}
	return nil
}
