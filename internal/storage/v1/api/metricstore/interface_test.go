// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package metricstore

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMapSpanKindsToOpenTelemetry(t *testing.T) {
	kinds, err := MapSpanKindsToOpenTelemetry([]string{"server", "CLIENT"})
	require.NoError(t, err)
	assert.Equal(t, []string{"SPAN_KIND_SERVER", "SPAN_KIND_CLIENT"}, kinds)

	_, err = MapSpanKindsToOpenTelemetry([]string{"sideways"})
	require.EqualError(t, err, "unsupported span kind: 'sideways'")
}

func TestDefaultSpanKinds(t *testing.T) {
	assert.Equal(t, []string{"SPAN_KIND_SERVER"}, DefaultSpanKinds())
}
