// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tenancy

import (
	"fmt"

	"go.opentelemetry.io/collector/featuregate"
	"go.uber.org/zap"
)

// ownerLocation names the multi_tenancy block of the owner, which replaces the
// legacy blocks. It names the block of each binary, because a gRPC storage
// backend is built in both and does not know which one it runs in.
const ownerLocation = "jaeger_storage.multi_tenancy (remote-storage binary: top-level multi_tenancy)"

// RejectLegacyLocationsGate retires the multi_tenancy blocks of jaeger_query,
// of remote_storage and of a gRPC storage backend, which are the "legacy
// blocks". The jaeger_storage extension owns the block, so that a backend and
// the components that serve its data work with one tenant list (RFC 0024).
var RejectLegacyLocationsGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.tenancy.config.rejectLegacyLocations",
	featuregate.StageAlpha,
	featuregate.WithRegisterFromVersion("v2.24.0"),
	featuregate.WithRegisterDescription(
		"When enabled, a multi_tenancy block that is enabled under jaeger_query, "+
			"remote_storage or a gRPC storage backend fails the validation of the "+
			"configuration; use "+ownerLocation+" instead.",
	),
	featuregate.WithRegisterReferenceURL("https://github.com/jaegertracing/jaeger/blob/main/docs/rfc/0024-multi-tenancy.md"),
)

// ValidateLegacyOptions fails for a legacy block that is enabled while
// RejectLegacyLocationsGate is enabled. The error does not name the component,
// because confmap adds the path of the configuration that failed.
func ValidateLegacyOptions(legacy Options) error {
	if !legacy.Enabled || !RejectLegacyLocationsGate.IsEnabled() {
		return nil
	}
	return fmt.Errorf(
		"multi_tenancy is not accepted in this location: move the block to %s, or disable the feature gate %s",
		ownerLocation,
		RejectLegacyLocationsGate.ID(),
	)
}

// ResolvedOptions returns the options that a component with a legacy block
// works with: the block of the owner when that block is enabled, and the
// legacy block otherwise. The block of the owner wins because the storage
// backends receive only that block, and a component that preferred its legacy
// block would check requests against another tenant list.
func ResolvedOptions(owner, legacy Options, legacyLocation string, logger *zap.Logger) Options {
	if owner.Enabled {
		if legacy.Enabled {
			logger.Warn(
				"multi_tenancy under "+legacyLocation+" is deprecated and is ignored",
				zap.String("migration", "remove the block; "+ownerLocation+" is enabled and replaces it"),
			)
		}
		return owner
	}
	if legacy.Enabled {
		logger.Warn(
			"multi_tenancy under "+legacyLocation+" is deprecated",
			zap.String(
				"migration",
				"move the block to "+ownerLocation+". "+
					"In the jaeger binary the exporter then requires the tenancy header: "+
					"set include_metadata on each receiver and add the header to "+
					"metadata_keys of each batching stage",
			),
		)
	}
	return legacy
}
