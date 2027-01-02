// Copyright (c) 2026 The Jaeger Authors.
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

func TestNestedQuerySource_IgnoreUnmappedToggle(t *testing.T) {
	// IgnoreUnmapped(true) followed by IgnoreUnmapped(false) must omit ignore_unmapped from JSON.
	q := NewNestedQuery("tags", NewMatchQuery("tags.key", "env"))
	q.IgnoreUnmapped(true).IgnoreUnmapped(false)
	source, err := q.Source()
	require.NoError(t, err)
	nested := source.(map[string]any)["nested"].(map[string]any)
	_, hasKey := nested["ignore_unmapped"]
	assert.False(t, hasKey, "ignore_unmapped must be omitted when set to false after true")
}
