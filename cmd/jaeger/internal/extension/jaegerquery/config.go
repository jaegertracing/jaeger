// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery

import (
	"fmt"
	"path"
	"strings"

	"github.com/asaskevich/govalidator"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"

	queryapp "github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

var _ confmap.Validator = (*Config)(nil)

// Config represents the configuration for jaeger-query,
type Config struct {
	queryapp.QueryOptions `mapstructure:",squash"`
	// Storage holds configuration related to the various data stores that are to be queried.
	Storage Storage `mapstructure:"storage"`
	// StorageExtensionID is the ID of the jaeger_storage extension that declares
	// the storages named in Storage (see jaegerstorage.GetExtension).
	StorageExtensionID component.ID `mapstructure:"storage_extension"`
	// QueryInterceptors lists extension IDs that implement
	// queryinterceptor.Interceptor. jaeger-query resolves them from the
	// collector host and applies them, in order, around every trace query:
	// OnTraceQuery before the search executes, OnTraceResult on the returned traces.
	// Empty by default, in which case the read path is unchanged.
	//
	// These IDs are also reported from Dependencies(), so the collector starts
	// each listed extension before jaeger-query — guaranteeing it is initialized
	// by the time its hooks are invoked.
	QueryInterceptors []component.ID `mapstructure:"query_interceptors"`
}

type Storage struct {
	// TracesPrimary contains the name of the primary trace storage that is being queried.
	TracesPrimary string `mapstructure:"traces" valid:"required"`
	// TracesArchive contains the name of the archive trace storage that is being queried.
	TracesArchive string `mapstructure:"traces_archive" valid:"optional"`
	// Metrics contains the name of the metric storage that is being queried.
	Metrics string `mapstructure:"metrics" valid:"optional"`
}

func (cfg *Config) Validate() error {
	// Normalize BasePath once so all downstream consumers see a clean value.
	bp := cfg.BasePath
	if bp != "" && bp != "/" {
		if !strings.HasPrefix(bp, "/") {
			return fmt.Errorf("invalid base_path %q: must start with '/'", bp)
		}
		// path.Clean collapses duplicate slashes and resolves . / .. segments,
		// producing a canonical path without a trailing slash.
		clean := path.Clean(bp)
		if clean != bp && clean+"/" != bp {
			// The value had duplicate slashes or traversal segments beyond a
			// single trailing slash — reject it so callers don't silently get
			// a different path than they intended.
			return fmt.Errorf("invalid base_path %q: must not contain dot segments, path traversal, or duplicate slashes (normalized: %q)", bp, clean)
		}
		cfg.BasePath = clean
	}
	if err := tenancy.ValidateLegacyOptions(cfg.TenancyLegacy); err != nil {
		return err
	}
	if _, err := govalidator.ValidateStruct(cfg); err != nil {
		return err
	}
	if err := queryapp.ValidateRequestTimeout(&cfg.QueryOptions); err != nil {
		return err
	}
	if err := queryapp.ValidateMaxSpansPerPage(&cfg.QueryOptions); err != nil {
		return err
	}
	if err := queryapp.ValidateMaxTracesPerPage(&cfg.QueryOptions); err != nil {
		return err
	}
	return queryapp.ValidateMaxSpansPerTrace(&cfg.QueryOptions)
}
