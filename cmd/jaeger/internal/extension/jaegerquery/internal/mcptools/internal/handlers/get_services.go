// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"fmt"
	"regexp"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
)

const defaultServiceLimit = 100

// queryServiceGetServicesInterface defines the interface we need from QueryService for testing
type queryServiceGetServicesInterface interface {
	GetServices(ctx context.Context) ([]string, error)
}

// getServicesHandler implements the get_services MCP tool.
// This tool lists available service names, optionally filtered by a regex pattern.
type getServicesHandler struct {
	queryService queryServiceGetServicesInterface
}

// NewGetServicesHandler creates a new get_services handler and returns the handler function.
func NewGetServicesHandler(
	queryService *querysvc.QueryService,
) mcp.ToolHandlerFor[types.GetServicesInput, types.GetServicesOutput] {
	h := &getServicesHandler{
		queryService: queryService,
	}
	return h.handle
}

// handle processes the get_services tool request.
func (h *getServicesHandler) handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input types.GetServicesInput,
) (*mcp.CallToolResult, types.GetServicesOutput, error) {
	// Get all services from storage
	services, err := h.queryService.GetServices(ctx)
	if err != nil {
		return nil, types.GetServicesOutput{}, fmt.Errorf("failed to get services: %w", err)
	}

	// Apply pattern filter if provided
	if input.Pattern != "" {
		re, err := regexp.Compile(input.Pattern)
		if err != nil {
			return nil, types.GetServicesOutput{}, fmt.Errorf("invalid pattern: %w", err)
		}

		filtered := make([]string, 0, len(services))
		for _, service := range services {
			if re.MatchString(service) {
				filtered = append(filtered, service)
			}
		}
		services = filtered
	}

	// Storage backends may return a nil slice when no services exist;
	// normalize it so the result serializes as [] rather than null.
	if services == nil {
		services = []string{}
	}

	// Sort services for consistent ordering
	slices.Sort(services)

	// Apply limit, recording the pre-truncation total so the caller can detect
	// that results were cut (see issue #8901).
	limit := input.Limit
	if limit <= 0 {
		limit = defaultServiceLimit
	}
	totalCount := len(services)
	truncated := false
	if len(services) > limit {
		services = services[:limit]
		truncated = true
	}

	return nil, types.GetServicesOutput{
		Services:   services,
		TotalCount: totalCount,
		Truncated:  truncated,
	}, nil
}
