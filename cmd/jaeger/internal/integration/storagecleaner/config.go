// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package storagecleaner

import (
	"github.com/asaskevich/govalidator"
	"go.opentelemetry.io/collector/component"
)

type Config struct {
	TraceStorage string `valid:"required" mapstructure:"trace_storage"`
	// StorageExtensionID is the ID of the jaeger_storage extension that declares
	// the storage named in TraceStorage (see jaegerstorage.GetExtension).
	StorageExtensionID component.ID `mapstructure:"storage_extension"`
	Port               string       `mapstructure:"port"`
}

func (cfg *Config) Validate() error {
	_, err := govalidator.ValidateStruct(cfg)
	return err
}
