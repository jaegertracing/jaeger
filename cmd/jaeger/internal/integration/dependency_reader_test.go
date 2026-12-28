// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
)

type dependenciesClient struct {
	api_v3.QueryServiceClient
	request  *api_v3.GetDependenciesRequest
	response *api_v3.DependenciesResponse
	err      error
}

func (c *dependenciesClient) GetDependencies(
	_ context.Context,
	request *api_v3.GetDependenciesRequest,
	_ ...grpc.CallOption,
) (*api_v3.DependenciesResponse, error) {
	c.request = request
	return c.response, c.err
}

func TestDependencyReaderGetDependencies(t *testing.T) {
	client := &dependenciesClient{
		response: &api_v3.DependenciesResponse{
			Dependencies: []*api_v3.Dependency{
				{
					Parent:    "frontend",
					Child:     "backend",
					CallCount: 3,
				},
			},
		},
	}
	reader := &dependencyReader{client: client}
	startTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	endTime := startTime.Add(time.Hour)

	links, err := reader.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: startTime,
		EndTime:   endTime,
	})

	require.NoError(t, err)
	assert.Equal(t, []model.DependencyLink{
		{
			Parent:    "frontend",
			Child:     "backend",
			CallCount: 3,
		},
	}, links)
	assert.Equal(t, startTime, client.request.StartTime)
	assert.Equal(t, endTime, client.request.EndTime)
}

func TestDependencyReaderGetDependenciesError(t *testing.T) {
	reader := &dependencyReader{client: &dependenciesClient{err: errors.New("unavailable")}}
	_, err := reader.GetDependencies(context.Background(), depstore.QueryParameters{})
	require.ErrorContains(t, err, "unavailable")
}
