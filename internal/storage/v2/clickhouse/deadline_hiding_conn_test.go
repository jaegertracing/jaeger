// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// contextRecordingConn keeps the context of the last statement.
type contextRecordingConn struct {
	driver.Conn
	statementCtx context.Context
}

func (c *contextRecordingConn) Query(ctx context.Context, _ string, _ ...any) (driver.Rows, error) {
	c.statementCtx = ctx
	return &clickhousetest.Rows[int]{}, nil
}

func (c *contextRecordingConn) PrepareBatch(ctx context.Context, _ string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	c.statementCtx = ctx
	return &clickhousetest.Batch{}, nil
}

func TestDeadlineHidingConn(t *testing.T) {
	statements := []struct {
		name string
		run  func(ctx context.Context, conn driver.Conn) error
	}{
		{
			name: "Query",
			run: func(ctx context.Context, conn driver.Conn) error {
				rows, err := conn.Query(ctx, "SELECT 1")
				if err != nil {
					return err
				}
				defer rows.Close()
				return rows.Err()
			},
		},
		{
			name: "PrepareBatch",
			run: func(ctx context.Context, conn driver.Conn) error {
				batch, err := conn.PrepareBatch(ctx, "INSERT INTO spans")
				if err != nil {
					return err
				}
				defer batch.Close()
				return nil
			},
		},
	}
	for _, protocol := range []clickhouse.Protocol{clickhouse.Native, clickhouse.HTTP} {
		for _, statement := range statements {
			t.Run(protocol.String()+" "+statement.name, func(t *testing.T) {
				type contextKey struct{}
				errCause := errors.New("the request took too long")
				ctx, cancel := context.WithTimeoutCause(
					context.WithValue(t.Context(), contextKey{}, "value"), 20*time.Millisecond, errCause,
				)
				defer cancel()

				recorder := &contextRecordingConn{}
				require.NoError(t, statement.run(ctx, newDeadlineHidingConn(recorder, protocol)))
				_, hasDeadline := recorder.statementCtx.Deadline()
				assert.False(t, hasDeadline)
				assert.Equal(t, "value", recorder.statementCtx.Value(contextKey{}))

				// The driver derives a context with its own timeout to acquire a connection.
				derivedCtx, cancelDerived := context.WithTimeout(recorder.statementCtx, time.Hour)
				defer cancelDerived()
				for _, stoppedCtx := range []context.Context{recorder.statementCtx, derivedCtx} {
					select {
					case <-stoppedCtx.Done():
					case <-time.After(10 * time.Second):
						require.Fail(t, "the context outlived the deadline of its parent")
					}
					require.ErrorIs(t, stoppedCtx.Err(), context.DeadlineExceeded)
					assert.Equal(t, errCause, context.Cause(stoppedCtx))
				}
			})
		}
	}
}

// TestFactory_HidesDeadlineFromDriver checks the settings that the server receives with a query of
// a reader, and with the DESCRIBE TABLE request that the driver sends to prepare a batch of the
// writer.
func TestFactory_HidesDeadlineFromDriver(t *testing.T) {
	fakeServer := clickhousetest.NewServer(clickhousetest.FailureConfig{})
	t.Cleanup(fakeServer.Close)
	var (
		mu       sync.Mutex
		requests []url.Values
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Query())
		mu.Unlock()
		fakeServer.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	cfg := DefaultConfiguration()
	cfg.Protocol = "http"
	cfg.Addresses = []string{srv.Listener.Addr().String()}
	factory, err := NewFactory(t.Context(), cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, factory.Close()) })
	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)
	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	receivedSettings := func(sendRequest func() error) url.Values {
		mu.Lock()
		requests = nil
		mu.Unlock()
		require.NoError(t, sendRequest())
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, requests, 1)
		return requests[0]
	}

	querySettings := receivedSettings(func() error {
		_, err := reader.GetServices(ctx)
		return err
	})
	assert.NotContains(t, querySettings, "max_execution_time")
	assert.Equal(t, "1", querySettings.Get("cancel_http_readonly_queries_on_client_close"))
	assert.Equal(t, "2", querySettings.Get("readonly"))

	describeTableSettings := receivedSettings(func() error {
		return writer.WriteTraces(ctx, ptrace.NewTraces())
	})
	assert.NotContains(t, describeTableSettings, "max_execution_time")
	assert.NotContains(t, describeTableSettings, "readonly")
}
