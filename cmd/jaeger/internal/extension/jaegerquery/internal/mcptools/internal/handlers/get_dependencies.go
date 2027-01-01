// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	model "github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
)

// queryServiceGetDependenciesInterface defines the interface we need from QueryService for testing.
type queryServiceGetDependenciesInterface interface {
	GetDependencies(ctx context.Context, endTs time.Time, lookback time.Duration) ([]model.DependencyLink, error)
}

type getDependenciesHandler struct {
	queryService queryServiceGetDependenciesInterface
}

// NewGetDependenciesHandler creates a new get_service_dependencies handler.
func NewGetDependenciesHandler(
	queryService *querysvc.QueryService,
) mcp.ToolHandlerFor[types.GetDependenciesInput, types.GetDependenciesOutput] {
	h := &getDependenciesHandler{
		queryService: queryService,
	}
	return h.handle
}

func (h *getDependenciesHandler) handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input types.GetDependenciesInput,
) (*mcp.CallToolResult, types.GetDependenciesOutput, error) {
	now := time.Now()
	endTime, err := parseDependencyTime(input.EndTime, now, now, now)
	if err != nil {
		return nil, types.GetDependenciesOutput{}, fmt.Errorf("invalid end_time: %w", err)
	}

	defaultStart := endTime.Add(-24 * time.Hour)
	// Relative start times are offsets from end_time, so an explicit "-24h"
	// means the same as omitting start_time, even for a historical end_time.
	startTime, err := parseDependencyTime(input.StartTime, defaultStart, now, endTime)
	if err != nil {
		return nil, types.GetDependenciesOutput{}, fmt.Errorf("invalid start_time: %w", err)
	}

	if !startTime.Before(endTime) {
		return nil, types.GetDependenciesOutput{}, errors.New("start_time must be before end_time")
	}

	lookback := endTime.Sub(startTime)
	deps, err := h.queryService.GetDependencies(ctx, endTime, lookback)
	if err != nil {
		return nil, types.GetDependenciesOutput{}, fmt.Errorf("failed to get dependencies: %w", err)
	}

	// Storage backends such as Elasticsearch and Cassandra return one link per
	// stored snapshot, so the same caller/callee pair can appear several times
	// within the lookback window. Merge them into a single edge per pair.
	type edgeKey struct {
		caller string
		callee string
	}
	merged := make(map[edgeKey]uint64, len(deps))
	for _, d := range deps {
		merged[edgeKey{caller: d.Parent, callee: d.Child}] += d.CallCount
	}

	links := make([]types.DependencyLink, 0, len(merged))
	for k, callCount := range merged {
		links = append(links, types.DependencyLink{
			Caller:    k.caller,
			Callee:    k.callee,
			CallCount: callCount,
		})
	}

	// Sort by caller then callee for consistent ordering
	slices.SortFunc(links, func(a, b types.DependencyLink) int {
		if c := cmp.Compare(a.Caller, b.Caller); c != 0 {
			return c
		}
		return cmp.Compare(a.Callee, b.Callee)
	})

	return nil, types.GetDependenciesOutput{
		Dependencies: links,
	}, nil
}

// parseDependencyTime parses a time string, returning the default if the input is empty.
// "now" resolves to now, and relative offsets are subtracted from ref.
func parseDependencyTime(input string, defaultTime, now, ref time.Time) (time.Time, error) {
	if input == "" {
		return defaultTime, nil
	}
	return parseTimeParam(input, now, ref)
}

// parseTimeParam parses time parameters supporting RFC3339 and relative time formats.
// Relative formats: "-1h", "-30m", "-5s", "now"
func parseTimeParam(input string, now, ref time.Time) (time.Time, error) {
	input = strings.TrimSpace(input)

	if input == "now" {
		return now, nil
	}

	if strings.HasPrefix(input, "-") {
		duration, err := time.ParseDuration(input[1:])
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid relative time format: %w", err)
		}
		return ref.Add(-duration), nil
	}

	t, err := time.Parse(time.RFC3339, input)
	if err != nil {
		return time.Time{}, fmt.Errorf("time must be RFC3339 or relative format (e.g., '-1h', 'now'): %w", err)
	}
	return t, nil
}
