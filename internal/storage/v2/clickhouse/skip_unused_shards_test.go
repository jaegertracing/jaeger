// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	chproto "github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// recordedQuery is one statement the reader sent over HTTP, with the ClickHouse settings
// that clickhouse-go put in the request URL.
type recordedQuery struct {
	sql      string
	settings map[string]string
}

// recordingServer is a ClickHouse HTTP mock that records every statement except the
// handshake and the ping. It answers the candidate trace ID search with one trace ID, so
// that FindTraceIDs and FindTraceSummaries go on to the statements that look traces up by ID, and
// every other statement with no rows.
type recordingServer struct {
	mu      sync.Mutex
	queries []recordedQuery
}

func (s *recordingServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	query := string(body)
	block := chproto.NewBlock()
	switch query {
	case clickhousetest.PingQuery:
		block.AddColumn("1", "UInt8")
		block.Append(uint8(1))
	case clickhousetest.HandshakeQuery:
		block.AddColumn("displayName()", "String")
		block.AddColumn("version()", "String")
		block.AddColumn("revision()", "UInt32")
		block.AddColumn("timezone()", "String")
		block.Append("mock-server", "23.3.1", chproto.DBMS_MIN_REVISION_WITH_CUSTOM_SERIALIZATION, "UTC")
	default:
		settings := map[string]string{}
		for k, v := range r.URL.Query() {
			settings[k] = v[0]
		}
		s.mu.Lock()
		s.queries = append(s.queries, recordedQuery{sql: strings.Join(strings.Fields(query), " "), settings: settings})
		s.mu.Unlock()
		switch {
		case strings.Contains(query, "SELECT DISTINCT"):
			block.AddColumn("trace_id", "String")
			block.Append("c81e728d9d4c2f636f067f89cc14862c")
		case strings.Contains(query, "max(s.start_time)"):
			block.AddColumn("max(s.start_time)", "DateTime")
			block.AddColumn("trace_id", "String")
			block.Append(time.Unix(1700000000, 0).UTC(), "c81e728d9d4c2f636f067f89cc14862c")
		default:
		}
	}
	var buf proto.Buffer
	block.Encode(&buf, clickhouse.ClientTCPProtocolVersion)
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(buf.Buf)
}

func (s *recordingServer) take() []recordedQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	queries := s.queries
	s.queries = nil
	return queries
}

// carriesSkipUnusedShards reports whether the statement was sent with
// optimize_skip_unused_shards = 1.
func carriesSkipUnusedShards(q recordedQuery) bool {
	return q.settings["optimize_skip_unused_shards"] == "1"
}

func TestOptimizeSkipUnusedShards_PerStatement(t *testing.T) {
	traceID := pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	calls := []struct {
		name string
		call func(t *testing.T, r tracestore.Reader)
	}{
		{
			name: "GetTraces",
			call: func(t *testing.T, r tracestore.Reader) {
				_, err := jiter.FlattenWithErrors(r.GetTraces(context.Background(), tracestore.GetTraceParams{TraceID: traceID}))
				require.NoError(t, err)
			},
		},
		{
			name: "FindTraceSummaries",
			call: func(t *testing.T, r tracestore.Reader) {
				for _, err := range r.FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{Attributes: pcommon.NewMap()}) {
					require.NoError(t, err)
				}
			},
		},
		{
			name: "FindTraceIDs",
			call: func(t *testing.T, r tracestore.Reader) {
				for _, err := range r.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{Attributes: pcommon.NewMap()}) {
					require.NoError(t, err)
				}
			},
		},
		{
			name: "GetServices",
			call: func(t *testing.T, r tracestore.Reader) {
				_, err := r.GetServices(context.Background())
				require.NoError(t, err)
			},
		},
		{
			name: "GetOperations",
			call: func(t *testing.T, r tracestore.Reader) {
				_, err := r.GetOperations(context.Background(), tracestore.OperationQueryParams{ServiceName: "svc"})
				require.NoError(t, err)
			},
		},
	}

	for _, enabled := range []bool{false, true} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			recorder := &recordingServer{}
			srv := httptest.NewServer(recorder)
			defer srv.Close()

			cfg := DefaultConfiguration()
			cfg.Protocol = "http"
			cfg.Addresses = []string{srv.Listener.Addr().String()}
			cfg.OptimizeSkipUnusedShards = enabled
			f, err := NewFactory(context.Background(), cfg, telemetry.NoopSettings())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, f.Close()) })
			reader, err := f.CreateTraceReader()
			require.NoError(t, err)
			recorder.take()

			for _, c := range calls {
				t.Run(c.name, func(t *testing.T) {
					c.call(t, reader)
					queries := recorder.take()
					require.NotEmpty(t, queries)
					sawTraceIDLookup := false
					for _, q := range queries {
						byTraceID := strings.Contains(q.sql, "WHERE s.trace_id = ") ||
							strings.Contains(q.sql, "WHERE (s.trace_id = ") ||
							strings.Contains(q.sql, "FROM trace_id_timestamps WHERE trace_id IN (")
						want := enabled && byTraceID
						assert.Equal(t, want, carriesSkipUnusedShards(q), "statement: %s", q.sql)
						if _, present := q.settings["optimize_skip_unused_shards"]; !want {
							assert.False(t, present, "setting must be absent: %s", q.sql)
						}
						sawTraceIDLookup = sawTraceIDLookup || byTraceID
					}
					if c.name == "GetTraces" || c.name == "FindTraceIDs" || c.name == "FindTraceSummaries" {
						assert.True(t, sawTraceIDLookup, "expected a statement that filters by trace ID")
					} else {
						assert.False(t, sawTraceIDLookup)
					}
				})
			}
		})
	}
}

func TestDefaultConfiguration_OptimizeSkipUnusedShardsOff(t *testing.T) {
	assert.False(t, DefaultConfiguration().OptimizeSkipUnusedShards)
}
