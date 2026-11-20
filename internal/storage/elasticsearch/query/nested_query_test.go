// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNestedQuerySource(t *testing.T) {
	inner := NewBoolQuery().Must(
		NewMatchQuery("tags.key", "http.status_code"),
		NewRegexpQuery("tags.value", "200"),
	)
	src, err := NewNestedQuery("tags", inner).Source()
	require.NoError(t, err)
	nested := src.(map[string]any)["nested"].(map[string]any)
	assert.Equal(t, "tags", nested["path"])
	assert.Contains(t, nested, "query")
}

func TestNestedQueryPropagatesInnerError(t *testing.T) {
	_, err := NewNestedQuery("tags", errQuery{}).Source()
	require.ErrorIs(t, err, errBadQuery)
}

func TestNestedQuerySource_DefaultDoesNotEmitIgnoreUnmapped(t *testing.T) {
	src, err := NewNestedQuery("tags", NewBoolQuery()).Source()
	require.NoError(t, err)
	nested := src.(map[string]any)["nested"].(map[string]any)
	assert.NotContains(t, nested, "ignore_unmapped",
		"ignore_unmapped must not be emitted when IgnoreUnmapped has not been called")
}

func TestNestedQuerySource_IgnoreUnmappedTrue(t *testing.T) {
	src, err := NewNestedQuery("tags", NewBoolQuery()).IgnoreUnmapped(true).Source()
	require.NoError(t, err)
	nested := src.(map[string]any)["nested"].(map[string]any)
	assert.Equal(t, true, nested["ignore_unmapped"])
}

func TestNestedQuerySource_IgnoreUnmappedFalse(t *testing.T) {
	src, err := NewNestedQuery("tags", NewBoolQuery()).IgnoreUnmapped(false).Source()
	require.NoError(t, err)
	nested := src.(map[string]any)["nested"].(map[string]any)
	assert.Equal(t, false, nested["ignore_unmapped"])
}
