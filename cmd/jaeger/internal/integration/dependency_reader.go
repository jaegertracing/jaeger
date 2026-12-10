// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
)

var _ depstore.Reader = (*dependencyReader)(nil)

// dependencyReader retrieves the dependency graph from the jaeger-v2 query
// service through the api_v3.QueryServiceClient of a traceReader, which owns
// the connection.
type dependencyReader struct {
	client api_v3.QueryServiceClient
}

func (r *dependencyReader) GetDependencies(
	ctx context.Context,
	query depstore.QueryParameters,
) ([]model.DependencyLink, error) {
	response, err := r.client.GetDependencies(ctx, &api_v3.GetDependenciesRequest{
		StartTime: query.StartTime,
		EndTime:   query.EndTime,
	})
	if err != nil {
		return nil, err
	}
	links := make([]model.DependencyLink, 0, len(response.GetDependencies()))
	for _, dependency := range response.GetDependencies() {
		links = append(links, model.DependencyLink{
			Parent:    dependency.GetParent(),
			Child:     dependency.GetChild(),
			CallCount: dependency.GetCallCount(),
		})
	}
	return links, nil
}
