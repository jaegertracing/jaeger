// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhousetest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	chproto "github.com/ClickHouse/clickhouse-go/v2/lib/proto"

	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
)

var (
	PingQuery            = "SELECT 1"
	HandshakeQuery       = "SELECT displayName(), version(), revision(), timezone()"
	CurrentDatabaseQuery = "SELECT currentDatabase()"
)

// FailureConfig is a map of query body to error
type FailureConfig map[string]error

// NewServer creates a new HTTP test server that simulates a ClickHouse server.
// It should only be used in tests.
func NewServer(failures FailureConfig) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		query := string(body)

		block := chproto.NewBlock()

		for failQuery, failErr := range failures {
			if strings.Contains(query, failQuery) {
				http.Error(w, failErr.Error(), http.StatusInternalServerError)
				return
			}
		}

		switch query {
		case PingQuery:
			block.AddColumn("1", "UInt8")
			block.Append(uint8(1))
		case HandshakeQuery:
			block.AddColumn("displayName()", "String")
			block.AddColumn("version()", "String")
			block.AddColumn("revision()", "UInt32")
			block.AddColumn("timezone()", "String")
			block.Append("mock-server", "23.3.1", chproto.DBMS_MIN_REVISION_WITH_CUSTOM_SERIALIZATION, "UTC")
		case CurrentDatabaseQuery:
			block.AddColumn("currentDatabase()", "String")
			block.Append("default")
		case sql.SelectSpansColumns:
			block.AddColumn("name", "String")
			for _, col := range []string{
				"resource_schema_url",
				"scope_schema_url",
				"flags",
				"dropped_attributes_count",
				"dropped_events_count",
				"dropped_links_count",
				"events.dropped_attributes_count",
				"links.dropped_attributes_count",
				"links.flags",
				"scope_dropped_attributes_count",
			} {
				block.Append(col)
			}
		default:
		}

		var buf proto.Buffer
		block.Encode(&buf, clickhouse.ClientTCPProtocolVersion)

		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(buf.Buf)
	}))
}
