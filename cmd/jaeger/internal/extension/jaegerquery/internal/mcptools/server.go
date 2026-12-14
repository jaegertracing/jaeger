// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

// Package mcptools serves the Jaeger telemetry tools over MCP. The tools query a
// *querysvc.QueryService; NewHandler serves them over streamable HTTP, and
// Handler.AddReceivingMiddleware lets the AI gateway add its per-turn UI tools to
// the same server.
package mcptools

import (
	"embed"
	"fmt"
	"io/fs"
	"maps"
	"reflect"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/handlers"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

const (
	findSpansToolName         = "find_spans"
	getServiceMetricsToolName = "get_service_metrics"
)

// maxMetricsDataPoints bounds the data points one get_service_metrics call may
// return, summed over all series. It is fixed: there is no setting for it.
const maxMetricsDataPoints = 1000

//go:embed INSTRUCTIONS.md
var serverInstructions string

// skillsEmbedFS holds the built-in skill playbooks served by the read_skill
// tool. The root SKILL.md is a progressive-disclosure gateway to the sub-skills
// under skills/.
//
//go:embed all:skills
var skillsEmbedFS embed.FS

// toolAnnotations marks every tool as read-only and closed-world, because each one
// only queries Jaeger's own storage or serves a skill file. The MCP defaults for a
// tool without annotations say that it may modify its environment and may reach
// external systems.
var toolAnnotations = &mcp.ToolAnnotations{
	ReadOnlyHint:  true,
	OpenWorldHint: new(false),
}

// newServer builds an *mcp.Server with the Jaeger telemetry tools and the
// tracing/metrics/recovery middleware registered. It takes *querysvc.QueryService
// directly (rather than fetching it from the component host), which keeps it
// dependency-free of the jaegerquery extension package and avoids the import
// cycle a host-based lookup would create now that the tools live under
// jaegerquery/internal.
func newServer(telset telemetry.Settings, queryAPI *querysvc.QueryService, params ServerParams) *mcp.Server {
	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    params.ServerName,
			Version: params.ServerVersion,
		},
		&mcp.ServerOptions{
			Instructions: serverInstructions,
		},
	)
	registerTools(server, queryAPI, params)

	mw := []mcp.Middleware{
		createTracingMiddleware(telset.TracerProvider),
	}
	metricsMiddleware, err := createMetricsMiddleware(telset.MeterProvider)
	if err != nil {
		telset.Logger.Warn("failed to create MCP metrics middleware, continuing without metrics", zap.Error(err))
	} else {
		mw = append(mw, metricsMiddleware)
	}
	mw = append(
		mw,
		// Inside tracing and metrics, so they record a recovered panic as a failed call.
		// Middleware added later through Handler.AddReceivingMiddleware wraps this
		// chain, so the Handler guards it with a recovery of its own.
		createRecoveryMiddleware(telset.Logger),
		// The filter runs inside the recovery, so a panic in its capability lookup fails
		// only that request.
		createFindSpansFilterMiddleware(queryAPI),
	)
	server.AddReceivingMiddleware(mw...)
	return server
}

// RegisterTools registers all Jaeger telemetry MCP tools on the given server,
// wiring each handler to the supplied QueryService. params supplies the per-tool
// limits (search results, span details, read-file size).
func registerTools(server *mcp.Server, queryAPI *querysvc.QueryService, params ServerParams) {
	s := struct { // alias to minimize code diff during move
		mcpServer *mcp.Server
		params    ServerParams
		queryAPI  *querysvc.QueryService
		skillsFS  fs.FS
	}{
		mcpServer: server,
		params:    params,
		queryAPI:  queryAPI,
	}
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "get_services",
		Description: "List service names known to Jaeger. Supports optional regex filtering via 'pattern'.",
		Annotations: toolAnnotations,
	}, handlers.NewGetServicesHandler(s.queryAPI))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "get_span_names",
		Description: "List span/operation names for a given service, with their span kinds " +
			"(SERVER, CLIENT, INTERNAL, etc.)",
		Annotations: toolAnnotations,
	}, handlers.NewGetSpanNamesHandler(s.queryAPI))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "find_traces",
		Description: "Find traces matching one SQL statement in 'sql'. Returns lightweight summaries " +
			"(trace_id, duration, span_count, error flag, etc.) without individual spans or attributes. " +
			"The statement is SELECT DISTINCT trace_id FROM spans WHERE ... or SELECT * FROM traces " +
			"WHERE trace_id IN (SELECT trace_id FROM spans WHERE ...), with both bounds on start_time. " +
			types.NoColumnList,
		Annotations: toolAnnotations,
	}, handlers.NewFindTracesHandler(s.queryAPI, s.params.MaxSearchResults))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "get_span_details",
		Description: "Fetch full span data (attributes, events, links, status) for specific spans. " +
			"Returns verbose output per span.",
		Annotations: toolAnnotations,
	}, handlers.NewGetSpanDetailsHandler(s.queryAPI, s.params.MaxSpanDetailsPerRequest))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: findSpansToolName,
		Description: "Find spans matching one SQL statement in 'sql', across however many traces. " +
			"Returns lightweight summaries (trace_id, span_id, service, span_name, duration, " +
			"status) without attributes or events; use get_span_details for those. " +
			"The statement is SELECT * FROM spans WHERE ... with both bounds on start_time. " +
			types.NoColumnList,
		Annotations: toolAnnotations,
	}, handlers.NewFindSpansHandler(s.queryAPI, s.params.MaxSearchResults))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "get_trace_errors",
		Description: "Get full details for all error-status spans in a trace. " +
			"Results may be truncated to the server limit; " +
			"compare total_error_count with the number of returned spans to detect truncation.",
		Annotations: toolAnnotations,
	}, handlers.NewGetTraceErrorsHandler(s.queryAPI, s.params.MaxSpanDetailsPerRequest))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "get_trace_topology",
		Description: "Get the structural overview of a trace as a flat, depth-first span list. " +
			"Each span includes a 'path' field encoding ancestry as slash-delimited span IDs " +
			"(e.g. 'rootID/parentID/spanID'). " +
			"Results may be truncated to the server limit, keeping a depth-first prefix " +
			"(later roots and sibling subtrees are omitted); " +
			"compare total_span_count with the number of returned spans to detect truncation. " +
			"Does NOT include attributes, events, or links.",
		Annotations: toolAnnotations,
	}, handlers.NewGetTraceTopologyHandler(s.queryAPI, s.params.MaxSpanDetailsPerRequest))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "get_critical_path",
		Description: "Identify the critical latency path through a trace: the chain of spans " +
			"that determined end-to-end duration. " +
			"Higher self_time_us values indicate where time is concentrated on the critical path.",
		Annotations: toolAnnotations,
	}, handlers.NewGetCriticalPathHandler(s.queryAPI))

	if s.params.MetricsQueryService != nil {
		// error not possible: the input is a struct of plain JSON types
		metricsInputSchema, _ := jsonschema.For[types.GetServiceMetricsInput](&jsonschema.ForOptions{
			TypeSchemas: map[reflect.Type]*jsonschema.Schema{
				reflect.TypeFor[types.MetricType](): {
					Type: "string",
					Enum: []any{
						string(types.MetricTypeLatency),
						string(types.MetricTypeCallRate),
						string(types.MetricTypeErrorRate),
					},
				},
				reflect.TypeFor[types.SpanKind](): {
					Type: "string",
					Enum: spanKindEnum(),
				},
			},
		})
		mcp.AddTool(s.mcpServer, &mcp.Tool{
			Name: getServiceMetricsToolName,
			Description: "Get RED metrics (latency percentile, call rate, error rate) for services " +
				"as time series from Service Performance Monitoring. " +
				"Each series is per-bucket data points over the query window. " +
				fmt.Sprintf("A call may return at most %d data points across all series; "+
					"use a larger step for a longer window.", maxMetricsDataPoints),
			InputSchema: metricsInputSchema,
			Annotations: toolAnnotations,
		}, handlers.NewGetServiceMetricsHandler(s.params.MetricsQueryService, maxMetricsDataPoints))
	}

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "get_service_dependencies",
		Description: "Get the service dependency graph showing caller-callee pairs. " +
			"Returns edges with call counts over a configurable time window (default: last 24h).",
		Annotations: toolAnnotations,
	}, handlers.NewGetDependenciesHandler(s.queryAPI))

	// error not possible because we embed /skills dir
	s.skillsFS, _ = fs.Sub(skillsEmbedFS, "skills")
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "read_skill",
		Description: "Read a skill file for trace analysis. " +
			"Skills are organized using progressive disclosure. " +
			"Start with SKILL.md which will guide you to more specific sub-skills.",
		Annotations: toolAnnotations,
	}, handlers.NewReadSkillHandler(s.skillsFS, s.params.CustomSkillsFS, s.params.MaxReadFileSize))
}

// spanKindEnum lists the span kind names the span_kinds parameter accepts, in
// the proto enum order.
func spanKindEnum() []any {
	var names []any
	for _, v := range slices.Sorted(maps.Keys(metrics.SpanKind_name)) {
		names = append(names, jptrace.ProtoSpanKindToString(metrics.SpanKind_name[v]))
	}
	return names
}
