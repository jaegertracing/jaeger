// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// Contains default parameter values used by handlers when optional request parameters are missing.

package app

import "time"

var (
	defaultDependencyLookbackDuration = time.Hour * 24
	defaultMetricsQueryStepDuration   = 5 * time.Second
)
