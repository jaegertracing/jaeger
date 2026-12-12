// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package storagecleaner

import (
	"github.com/asaskevich/govalidator"
	"go.opentelemetry.io/collector/component"
)

type Config struct {
	TraceStorage string `valid:"required" mapstructure:"trace_storage"`
	// JaegerStorageID is the ID of the jaeger_storage extension that declares
	// the storage named in TraceStorage (see jaegerstorage.GetExtension).
	JaegerStorageID component.ID `mapstructure:"jaeger_storage"`
	Port            string       `mapstructure:"port"`
}

func (cfg *Config) Validate() error {
	_, err := govalidator.ValidateStruct(cfg)
	return err
}
