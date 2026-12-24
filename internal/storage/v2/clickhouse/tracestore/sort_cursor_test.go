// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

func defaultSpanSort(t *testing.T) []sortTerm {
	t.Helper()
	_, sort, err := spanSort(nil)
	require.NoError(t, err)
	return sort
}

func TestSortCursor_Encoding(t *testing.T) {
	row := spanSearchRow("a", "0000000000000001", now)
	cursor := spanSortCursor(row, defaultSpanSort(t))
	assert.Equal(t, sortCursor{now.UnixNano(), traceIDHex1, "0000000000000001"}, cursor)
	decoded, err := decodeSortCursor(cursor.encode(), defaultSpanSort(t))
	require.NoError(t, err)
	assert.Equal(t, cursor, decoded)

	// A cursor of a one-term order carries one value.
	cursor = sortCursor{int64(5)}
	decoded, err = decodeSortCursor(cursor.encode(), []sortTerm{{column: columnDuration}})
	require.NoError(t, err)
	assert.Equal(t, cursor, decoded)
}

// TestSortCursor_Refusal shows the cursor is decoded against the types of its terms: a value
// that is not an integer is refused for a numeric column.
func TestSortCursor_Refusal(t *testing.T) {
	_, err := decodeSortCursor([]byte(`[1.5]`), []sortTerm{{column: columnDuration}})
	require.ErrorIs(t, err, tracestore.ErrPaginationInvalid)
	require.ErrorContains(t, err, "value 0 is not of type integer")
}
