// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"os"

	"go.opentelemetry.io/collector/config/configoptional"

	ch "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse"
)

// ClickHouseClusterNameEnvVar names the environment variable that holds the name of the
// ClickHouse cluster under test, as the remote_servers of its nodes define it.
const ClickHouseClusterNameEnvVar = "CLICKHOUSE_CLUSTER_NAME"

// ClickHouseClusterName returns the name of the ClickHouse cluster under test. It is empty when
// the tests run against a single node.
func ClickHouseClusterName() string {
	return os.Getenv(ClickHouseClusterNameEnvVar)
}

// ClickHouseClusterTableEngine returns the table engine that the direct suite creates the
// schema with on the cluster named clusterName: the replicated engines with the paths that the
// server chooses, under the distributed layout.
func ClickHouseClusterTableEngine(clusterName string) ch.TableEngine {
	return ch.TableEngine{
		// A Replicated database rejects a Keeper path and a replica name in the engine.
		Replicated: configoptional.Some(ch.ReplicatedEngine{}),
		Cluster: configoptional.Some(ch.ClusterConfig{
			Name: clusterName,
		}),
	}
}
