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
	endTime, err := parseDependencyTime(input.EndTime, now, now)
	if err != nil {
		return nil, types.GetDependenciesOutput{}, fmt.Errorf("invalid end_time: %w", err)
	}

	// Relative start_time values anchor to endTime when end_time is an
	// absolute timestamp, so an explicit "-24h" behaves like the omitted
	// default instead of anchoring to now. With a relative end_time, both
	// values anchor to the same captured now, preserving the lookback.
	startAnchor := now
	if isRelativeTime(input.StartTime) {
		if _, err := time.Parse(time.RFC3339, strings.TrimSpace(input.EndTime)); err == nil {
			startAnchor = endTime
		}
	}
	defaultStart := endTime.Add(-24 * time.Hour)
	startTime, err := parseDependencyTime(input.StartTime, defaultStart, startAnchor)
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

	links := make([]types.DependencyLink, 0, len(deps))
	for _, d := range deps {
		links = append(links, types.DependencyLink{
			Caller:    d.Parent,
			Callee:    d.Child,
			CallCount: d.CallCount,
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

// isRelativeTime reports whether input uses a relative form ("-1h", "now")
// rather than an absolute RFC3339 timestamp.
func isRelativeTime(input string) bool {
	input = strings.TrimSpace(input)
	return input == "now" || strings.HasPrefix(input, "-")
}

// parseDependencyTime parses a time string, returning defaultTime if the input
// is empty. Relative values ("-1h", "now") are anchored to anchor.
func parseDependencyTime(input string, defaultTime time.Time, anchor time.Time) (time.Time, error) {
	if input == "" {
		return defaultTime, nil
	}
	return parseTimeParam(input, anchor)
}

// parseTimeParam parses time parameters supporting RFC3339 and relative time formats.
// Relative formats: "-1h", "-30m", "-5s", "now". Relative values are resolved
// against anchor instead of calling time.Now() again.
func parseTimeParam(input string, anchor time.Time) (time.Time, error) {
	input = strings.TrimSpace(input)

	if input == "now" {
		return anchor, nil
	}

	if strings.HasPrefix(input, "-") {
		duration, err := time.ParseDuration(input[1:])
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid relative time format: %w", err)
		}
		return anchor.Add(-duration), nil
	}

	t, err := time.Parse(time.RFC3339, input)
	if err != nil {
		return time.Time{}, fmt.Errorf("time must be RFC3339 or relative format (e.g., '-1h', 'now'): %w", err)
	}
	return t, nil
}
