// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
)

// spansEngineConn answers the lookup of the table engines and the probe of FINAL support.
type spansEngineConn struct {
	driver.Conn

	tables         []tableEngine
	tableLookupErr error
	tableScanErr   error
	tableRowsErr   error
	probeErr       error
	probeQueries   []string
}

func (c *spansEngineConn) Query(_ context.Context, _ string, _ ...any) (driver.Rows, error) {
	return &clickhousetest.Rows[tableEngine]{
		Data:    c.tables,
		ScanErr: c.tableScanErr,
		RowsErr: c.tableRowsErr,
		ScanFn: func(dest any, src tableEngine) error {
			fields := dest.([]any)
			*fields[0].(*string) = src.name
			*fields[1].(*string) = src.engine
			return nil
		},
	}, c.tableLookupErr
}

func (c *spansEngineConn) Exec(_ context.Context, query string, _ ...any) error {
	c.probeQueries = append(c.probeQueries, query)
	return c.probeErr
}

func illegalFinal() error {
	return &clickhouse.Exception{Code: 181, Name: "ILLEGAL_FINAL", Message: "Storage MergeTree doesn't support FINAL"}
}

func TestSpansSupportFinal(t *testing.T) {
	tests := []struct {
		name          string
		tables        []tableEngine
		probeErr      error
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
			name:       "plain merge tree",
			tables:     []tableEngine{{name: "spans", engine: "MergeTree"}},
			probeErr:   illegalFinal(),
			wantExists: true,
		},
		{
			// The storage table lives only on remote shards, so the coordinator
			// cannot see its engine. The probe still reaches it.
			name:          "distributed with remote-only storage table",
			tables:        []tableEngine{{name: "spans", engine: "Distributed"}},
			wantSupported: true,
			wantExists:    true,
		},
		{
			name: "distributed with a shard that does not support FINAL",
			tables: []tableEngine{
				{name: "spans", engine: "Distributed"},
				{name: "spans_local", engine: "MergeTree"},
			},
			probeErr:   illegalFinal(),
			wantExists: true,
		},
		{
			name:       "probe fails",
			tables:     []tableEngine{{name: "spans", engine: "ReplacingMergeTree"}},
			probeErr:   assert.AnError,
			wantExists: true,
		},
		{
			name:       "probe fails with another ClickHouse error",
			tables:     []tableEngine{{name: "spans", engine: "ReplacingMergeTree"}},
			probeErr:   &clickhouse.Exception{Code: 497, Name: "ACCESS_DENIED"},
			wantExists: true,
		},
		{
			name: "no spans table",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &spansEngineConn{tables: tt.tables, probeErr: tt.probeErr}
			supported, exists, err := spansSupportFinal(t.Context(), conn)
			if tt.probeErr != nil && tt.wantExists && !isIllegalFinal(tt.probeErr) {
				require.ErrorContains(t, err, "failed to determine whether the spans table supports FINAL")
				require.ErrorIs(t, err, tt.probeErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantSupported, supported)
			assert.Equal(t, tt.wantExists, exists)
			if tt.wantExists {
				assert.Equal(t, []string{spansFinalProbe}, conn.probeQueries)
			} else {
				assert.Empty(t, conn.probeQueries)
			}
		})
	}
}

func isIllegalFinal(err error) bool {
	var exception *clickhouse.Exception
	return errors.As(err, &exception) && exception.Code == 181
}

func TestSpansSupportFinal_LookupErrors(t *testing.T) {
	tests := []struct {
		name string
		conn *spansEngineConn
	}{
		{name: "lookup fails", conn: &spansEngineConn{tableLookupErr: assert.AnError}},
		{name: "scan fails", conn: &spansEngineConn{
			tables:       []tableEngine{{name: "spans", engine: "MergeTree"}},
			tableScanErr: assert.AnError,
		}},
		{name: "rows fail", conn: &spansEngineConn{tableRowsErr: assert.AnError}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := spansSupportFinal(t.Context(), tt.conn)
			require.ErrorContains(t, err, "failed to read the engine of the spans table")
			require.ErrorIs(t, err, assert.AnError)
		})
	}
}

// blockingProbeConn blocks in Exec until the context is done, to check that
// the probe is bounded.
type blockingProbeConn struct {
	spansEngineConn
	execCtxErr error
}

func (c *blockingProbeConn) Exec(ctx context.Context, _ string, _ ...any) error {
	<-ctx.Done()
	c.execCtxErr = ctx.Err()
	return ctx.Err()
}

func TestSpansSupportFinal_ProbeIsBounded(t *testing.T) {
	newConn := func() *blockingProbeConn {
		return &blockingProbeConn{spansEngineConn: spansEngineConn{
			tables: []tableEngine{{name: "spans", engine: "ReplacingMergeTree"}},
		}}
	}

	t.Run("deadline", func(t *testing.T) {
		conn := newConn()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		_, _, err := spansSupportFinal(ctx, conn)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "failed to determine whether the spans table supports FINAL")
		require.ErrorIs(t, conn.execCtxErr, context.DeadlineExceeded)
	})

	t.Run("cancel", func(t *testing.T) {
		conn := newConn()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, _, err := spansSupportFinal(ctx, conn)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, conn.execCtxErr, context.Canceled)
	})
}
