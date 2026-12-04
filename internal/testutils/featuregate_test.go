// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package testutils

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/collector/featuregate"
)

var testGate = featuregate.GlobalRegistry().MustRegister(
	"jaeger.test.setFeatureGate",
	featuregate.StageAlpha,
)

func TestSetFeatureGate(t *testing.T) {
	t.Run("enabled until the test ends", func(t *testing.T) {
		SetFeatureGate(t, testGate, true)
		assert.True(t, testGate.IsEnabled())
	})
	assert.False(t, testGate.IsEnabled())
}
