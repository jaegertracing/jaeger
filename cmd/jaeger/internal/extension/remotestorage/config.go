// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package remotestorage

import (
	"github.com/asaskevich/govalidator"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configgrpc"

	"github.com/jaegertracing/jaeger/internal/tenancy"
)

type Config struct {
	configgrpc.ServerConfig `mapstructure:",squash"`
	// TenancyLegacy is the legacy multi_tenancy block of this component. The
	// block of the jaeger_storage extension replaces it (RFC 0024).
	TenancyLegacy tenancy.Options `mapstructure:"multi_tenancy"`
	Storage       string          `mapstructure:"storage" valid:"required"`
	// StorageExtensionID is the ID of the jaeger_storage extension that declares
	// the storage named in Storage (see jaegerstorage.GetExtension).
	StorageExtensionID component.ID `mapstructure:"storage_extension"`
}

func (cfg *Config) Validate() error {
	if err := tenancy.ValidateLegacyOptions(cfg.TenancyLegacy); err != nil {
		return err
	}
	_, err := govalidator.ValidateStruct(cfg)
	return err
}
