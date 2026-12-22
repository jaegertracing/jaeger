// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"

	ch "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
)

// ClickHouseHoistedAttributes hoists a subset of the corpus attributes that the tag and filter
// searches look for: all four scalar types, a key present at both levels, a key stored with
// two types, and a key whose only value is zero. The last entry is in no span; its key needs
// escaping and its column name is a ClickHouse keyword, which a real server has to accept.
var ClickHouseHoistedAttributes = []ch.HoistedAttribute{
	{
		// The text-search cases of the filter suite search this attribute in its column, and
		// the attribute "summary" of the same span in the typed groups. The column has a text
		// index, so the fulltext cases must return from the index what they return from a scan.
		Key:       "note",
		Level:     "span",
		Type:      "string",
		Column:    "span_note",
		TextIndex: configoptional.Some(ch.TextIndex{}),
	},
	{
		Key:    "sameplacetag1",
		Level:  "span",
		Type:   "string",
		Column: "span_tag1",
	},
	{
		Key:    "sameplacetag2",
		Level:  "span",
		Type:   "int",
		Column: "span_tag2",
	},
	{
		Key:    "sameplacetag3",
		Level:  "span",
		Type:   "double",
		Column: "span_tag3",
	},
	{
		Key:    "sameplacetag4",
		Level:  "span",
		Type:   "bool",
		Column: "span_tag4",
	},
	{
		Key:    "sameplacetag1",
		Level:  "resource",
		Type:   "string",
		Column: "resource_tag1",
	},
	{
		Key:    "zone",
		Level:  "span",
		Type:   "string",
		Column: "span_zone",
	},
	{
		Key:    "zone",
		Level:  "resource",
		Type:   "string",
		Column: "resource_zone",
	},
	{
		Key:    "retry.count",
		Level:  "span",
		Type:   "int",
		Column: "retry_count",
		Codec:  "ZSTD(3)",
	},
	{
		Key:    "queue.depth",
		Level:  "span",
		Type:   "int",
		Column: "queue_depth",
	},
	{
		Key:    "deployment.environment",
		Level:  "resource",
		Type:   "string",
		Column: "deployment_environment",
	},
	{
		Key:    `it's a \key`,
		Level:  "span",
		Type:   "string",
		Column: "index",
	},
}

// RecreateClickHouseDatabase drops the database and creates it empty, because a database left by
// an earlier run may hold tables with other hoisted columns. On a cluster (ClickHouseClusterName)
// it creates the database on every node with the Replicated engine, because that engine delivers
// the schema statements of the backend to every node.
func RecreateClickHouseDatabase(t *testing.T, name string) {
	t.Helper()
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{"127.0.0.1:9000"},
		Auth: clickhouse.Auth{
			Username: "default",
			Password: "password",
		},
	})
	require.NoError(t, err)
	defer conn.Close()
	var onCluster, engine string
	if clusterName := ClickHouseClusterName(); clusterName != "" {
		onCluster = " ON CLUSTER " + clusterName
		// Every node registers under one Keeper path with its own {shard} and {replica} macros,
		// which is what makes the nodes one Replicated database.
		engine = " ENGINE = Replicated('/clickhouse/databases/" + name + "', '{shard}', '{replica}')"
	}
	require.NoError(t, conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+onCluster+" SYNC"))
	require.NoError(t, conn.Exec(context.Background(), "CREATE DATABASE "+name+onCluster+engine))
}
