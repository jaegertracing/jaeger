// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package sql

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFinalClause(t *testing.T) {
	assert.Equal(t, " FINAL", FinalClause(true))
	assert.Empty(t, FinalClause(false))
}
