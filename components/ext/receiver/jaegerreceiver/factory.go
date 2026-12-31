// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerreceiver

import (
	impl "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/jaegerreceiver"

	_ "github.com/jaegertracing/jaeger/internal/gogocodec" // force gogo codec registration
)

var NewFactory = impl.NewFactory
