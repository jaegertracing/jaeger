// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpansSupportFinal(t *testing.T) {
	tests := []struct {
		name          string
		tables        []tableEngine
		wantSupported bool
		wantExists    bool
	}{
		{
			name:          "replacing merge tree",
			tables:        []tableEngine{{name: "spans", engine: "ReplacingMergeTree"}},
			wantSupported: true,
			wantExists:    true,
		},
		{
			name:          "replicated replacing merge tree",
			tables:        []tableEngine{{name: "spans", engine: "ReplicatedReplacingMergeTree"}},
			wantSupported: true,
			wantExists:    true,
		},
		{
			name:       "plain merge tree",
			tables:     []tableEngine{{name: "spans", engine: "MergeTree"}},
			wantExists: true,
		},
		{
			name:       "replicated merge tree",
			tables:     []tableEngine{{name: "spans", engine: "ReplicatedMergeTree"}},
			wantExists: true,
		},
		{
			name: "distributed over replacing merge tree",
			tables: []tableEngine{
				{name: "spans", engine: "Distributed"},
				{name: "spans_local", engine: "ReplicatedReplacingMergeTree"},
			},
			wantSupported: true,
			wantExists:    true,
		},
		{
			name: "distributed over plain merge tree",
			tables: []tableEngine{
				{name: "spans", engine: "Distributed"},
				{name: "spans_local", engine: "MergeTree"},
			},
			wantExists: true,
		},
		{
			name: "no spans table",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &hoistedColumnConn{tables: tt.tables}
			supported, exists, err := spansSupportFinal(t.Context(), conn)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSupported, supported)
			assert.Equal(t, tt.wantExists, exists)
		})
	}
}

func TestSpansSupportFinal_Errors(t *testing.T) {
	tests := []struct {
		name string
		conn *hoistedColumnConn
	}{
		{name: "lookup fails", conn: &hoistedColumnConn{tableLookupErr: assert.AnError}},
		{name: "scan fails", conn: &hoistedColumnConn{
			tables:       []tableEngine{{name: "spans", engine: "MergeTree"}},
			tableScanErr: assert.AnError,
		}},
		{name: "rows fail", conn: &hoistedColumnConn{tableRowsErr: assert.AnError}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := spansSupportFinal(t.Context(), tt.conn)
			require.ErrorContains(t, err, "failed to read the engine of the spans table")
			require.ErrorIs(t, err, assert.AnError)
		})
	}
}
