// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package metricstore

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCloneDimensions(t *testing.T) {
	assert.Nil(t, CloneDimensions(nil))
	assert.Nil(t, CloneDimensions([]Dimension{}))

	original := []Dimension{
		{Name: "deployment.environment", DisplayName: "Environment", Values: []string{"prod", "staging"}},
		{Name: "region", Values: []string{"us"}},
	}
	clone := CloneDimensions(original)
	assert.Equal(t, []Dimension{
		{Name: "deployment.environment", DisplayName: "Environment", Values: []string{"prod", "staging"}},
		{Name: "region", DisplayName: "region", Values: []string{"us"}},
	}, clone)

	clone[0].Values[0] = "changed"
	assert.Equal(t, "prod", original[0].Values[0])
	assert.Empty(t, original[1].DisplayName)
}
