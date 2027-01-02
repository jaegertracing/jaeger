// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchAllQuery(t *testing.T) {
	src, err := NewMatchAllQuery().Source()
	require.NoError(t, err)

	b, err := json.Marshal(src)
	require.NoError(t, err)
	assert.JSONEq(t, `{"match_all":{}}`, string(b))
}
