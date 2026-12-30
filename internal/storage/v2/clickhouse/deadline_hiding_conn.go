// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"context"
	"maps"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chtracestore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore"
)

var _ driver.Conn = (*deadlineHidingConn)(nil)

// deadlineHidingConn exists because the driver turns the deadline of a context into the setting
// max_execution_time. A user with readonly=1 may not change a setting, so every statement of
// that user would fail, and for any other user the setting would replace a lower limit in the
// user's profile. A query is still stopped when its context is done.
type deadlineHidingConn struct {
	driver.Conn
	querySettings clickhouse.Settings
}

func newDeadlineHidingConn(conn driver.Conn, protocol clickhouse.Protocol) *deadlineHidingConn {
	c := &deadlineHidingConn{Conn: conn}
	if protocol == clickhouse.HTTP {
		// Over HTTP the driver can only close the connection to stop a query, and by default
		// the server then runs the query to its end. The server applies the first setting only
		// to a query that is sent with the second.
		c.querySettings = clickhouse.Settings{
			"cancel_http_readonly_queries_on_client_close": 1,
			"readonly": 2,
		}
	}
	return c
}

func (c *deadlineHidingConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	ctx = withoutDeadline(ctx)
	if c.querySettings != nil {
		settings := c.querySettings
		if chtracestore.SkipUnusedShardsRequested(ctx) {
			// WithSettings replaces the settings of the context, which drops the
			// optimize_skip_unused_shards setting that the trace reader attached to a trace ID
			// lookup. Add it back, on a copy, so that the shared settings stay unchanged.
			settings = maps.Clone(settings)
			settings["optimize_skip_unused_shards"] = 1
		}
		ctx = clickhouse.Context(ctx, clickhouse.WithSettings(settings))
	}
	return c.Conn.Query(ctx, query, args...)
}

func (c *deadlineHidingConn) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	return c.Conn.PrepareBatch(withoutDeadline(ctx), query, opts...)
}

func withoutDeadline(ctx context.Context) context.Context {
	return contextWithoutDeadline{ctx}
}

// contextWithoutDeadline is done when its parent is done but does not report when that will be.
type contextWithoutDeadline struct {
	context.Context
}

func (contextWithoutDeadline) Deadline() (time.Time, bool) {
	return time.Time{}, false
}
