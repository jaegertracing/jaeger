// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package depstore

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
)

var _ depstore.Reader = (*Reader)(nil)

type Reader struct {
	conn driver.Conn
}

func NewDependencyReader(conn driver.Conn) *Reader {
	return &Reader{conn: conn}
}

// dependencyKey groups dependency links by (parent, child, source) for merging.
type dependencyKey struct {
	parent string
	child  string
	source string
}

func (r *Reader) GetDependencies(ctx context.Context, query depstore.QueryParameters) ([]model.DependencyLink, error) {
	rows, err := r.conn.Query(
		ctx,
		sql.SelectDependencies,
		sql.TimeBoundUnixNano(query.StartTime),
		sql.TimeBoundUnixNano(query.EndTime),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query dependencies: %w", err)
	}
	defer rows.Close()

	// Merge dependencies from all snapshots in the time range.
	merged := make(map[dependencyKey]uint64)

	for rows.Next() {
		var blob string
		if err := rows.Scan(&blob); err != nil {
			return nil, fmt.Errorf("failed to scan dependency row: %w", err)
		}
		var links []dependencyLink
		if err := json.Unmarshal([]byte(blob), &links); err != nil {
			return nil, fmt.Errorf("failed to unmarshal dependencies JSON: %w", err)
		}
		for _, link := range links {
			modelLink := link.toModel()
			key := dependencyKey{
				parent: modelLink.Parent,
				child:  modelLink.Child,
				source: modelLink.Source,
			}
			merged[key] += modelLink.CallCount
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read dependency rows: %w", err)
	}

	if len(merged) == 0 {
		return nil, nil
	}

	dependencies := make([]model.DependencyLink, 0, len(merged))
	for k, callCount := range merged {
		dependencies = append(dependencies, model.DependencyLink{
			Parent:    k.parent,
			Child:     k.child,
			CallCount: callCount,
			Source:    k.source,
		})
	}
	return dependencies, nil
}
