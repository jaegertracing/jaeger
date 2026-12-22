// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"
)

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
