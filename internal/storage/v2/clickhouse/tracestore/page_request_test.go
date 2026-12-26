// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// TestNewPageRequest_FingerprintError shows that a query that cannot be fingerprinted gets no
// page request: its token could not be checked against the query, and the token of the next
// page could not be built.
func TestNewPageRequest_FingerprintError(t *testing.T) {
	errFingerprint := errors.New("query cannot be fingerprinted")
	page, err := newPageRequest(
		func() ([]byte, error) { return nil, errFingerprint },
		nil,
		tracestore.Pagination{PageSize: 10},
		defaultSpanSort(t),
		tracestore.MaxPageSize,
	)
	require.ErrorIs(t, err, errFingerprint)
	assert.Equal(t, pageRequest{}, page)
}
