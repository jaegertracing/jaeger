// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"net/http"
	"strings"

	"go.opentelemetry.io/collector/config/configopaque"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools"
)

const routeChat = "/api/ai/chat"

// Handler is the gateway's HTTP handler and the entry point for the jaeger-query
// AI gateway. It owns the turn registry and the endpoints (chat and, when MCP is
// enabled, the turn-scoped MCP endpoint), and mounts them on the caller-provided
// mux (see RegisterRoutes).
//
// Callers construct a Handler once (in jaegerquery's Start path), then call
// RegisterRoutes when wiring the HTTP mux. This mirrors the APIHandler /
// HTTPGateway pattern used by sibling jaeger-query subsystems and keeps all AI
// dependencies inside the jaegerai package.
type Handler struct {
	basePath string
	// chat is the chat endpoint (/api/ai/chat), always present.
	chat *chatEndpoint
	// mcp is the turn-scoped MCP endpoint. Non-nil only when the caller supplied an
	// MCP handler (HandlerParams.MCP); otherwise the endpoint is not mounted and the
	// gateway advertises AI chat only.
	mcp *turnScopedEndpoint
	// authMiddleware is HandlerParams.AuthMiddleware.
	authMiddleware func(http.Handler) http.Handler
}

// HandlerParams carries the dependencies for the AI gateway Handler. Grouping them
// in a struct keeps the constructor readable as the gateway gains MCP wiring on top
// of the chat parameters.
type HandlerParams struct {
	Logger   *zap.Logger
	AgentURL string
	// AgentHeaders are sent on the agent WebSocket handshake, for agents that
	// require authentication. See Config.AgentHeaders.
	AgentHeaders       configopaque.MapList
	BasePath           string
	MaxRequestBodySize int64
	// MCP is the telemetry MCP endpoint the query server built. Supplying it mounts
	// the turn-scoped endpoint on that same server, with this gateway's per-turn UI
	// tools layered on. Nil leaves the gateway chat-only.
	MCP *mcptools.Handler
	// MCPBaseURL is the scheme+authority (e.g. "https://jaeger.example.com:16686")
	// the gateway announces to the sidecar so it can dial the turn-scoped MCP
	// endpoint. Empty announces nothing — see chatEndpoint.announceMCP. Ignored when
	// MCP is nil.
	MCPBaseURL string
	// AuthMiddleware wraps the chat endpoint and the turn-scoped MCP endpoint
	// before they are mounted, which is where the query server puts the ai.auth
	// check. Nil mounts both bare. On the turn-scoped endpoint the check sees the
	// headers the agent sends on each tool call, which are the ones the chat
	// endpoint announced: the propagated bearer token and the header_forwarding
	// headers. A credential outside that set, such as one in a query parameter
	// listed under ai.auth.request_params, does not reach the check, so a tool
	// call is refused unless the operator forwards the header ai.auth reads.
	AuthMiddleware func(http.Handler) http.Handler
	// TrustedOrigins are origins whose browser requests the chat endpoint accepts
	// even though they differ from the gateway's own; see chatEndpoint.trustOrigins.
	// The query server passes its CORS allowed_origins.
	TrustedOrigins []string
	// SessionReuse enables keeping a conversation's ACP session between turns for a
	// caller the gateway can identify; see Config.SessionReuse. Off keeps the
	// fresh-session-per-turn behaviour with replay.
	SessionReuse bool
	// TenantScopeRequired is derived from the query server tenancy manager. When
	// true, a missing tenant in the request context disables session reuse.
	TenantScopeRequired bool
}

// NewHandler constructs a jaegerai.Handler, building the endpoints it will mount.
// basePath is normalized once so the registered mux patterns use a single
// canonical prefix. The chat and turn-scoped MCP endpoints share one turnRegistry
// so a chat turn and its MCP callbacks resolve to the same turn. When p.MCP is
// supplied, the turn-scoped MCP endpoint is layered onto that shared server.
func NewHandler(p HandlerParams) *Handler {
	basePath := normalizeBasePath(p.BasePath)
	turns := newTurnRegistry()
	chat := newChatEndpoint(p.Logger, turns, p.AgentURL, p.AgentHeaders, basePath, p.MaxRequestBodySize)
	chat.trustOrigins(p.TrustedOrigins)
	chat.sessionReuse = p.SessionReuse
	chat.tenantScopeRequired = p.TenantScopeRequired
	h := &Handler{basePath: basePath, chat: chat, authMiddleware: p.AuthMiddleware}
	if p.MCP != nil {
		h.mcp = turnScopedEndpointBuilder{
			baseHandler: p.MCP,
			turns:       turns,
			basePath:    basePath,
			logger:      p.Logger,
		}.build()
		// Hand the chat endpoint the endpoint's reachable base URL so each turn
		// announces it to the sidecar (see chatEndpoint.announceMCP). Setting it only
		// here is what keeps the announcement off when no endpoint is mounted.
		//
		// TrimRight, not TrimSuffix: config only has to be an absolute URL, so a
		// value like "http://host:16686//" is legal, and TrimSuffix would leave one
		// slash on. A doubled slash still reaches the endpoint — ServeMux redirects
		// to the cleaned path — but at the cost of a redirect on every MCP call.
		chat.mcpBaseURL = strings.TrimRight(p.MCPBaseURL, "/")
	}
	return h
}

// normalizeBasePath canonicalises the operator-supplied jaeger-query base path so
// route registration agrees on a single prefix. Empty and "/" both mean "no prefix"
// and are returned as "". Otherwise any trailing slash is trimmed so concatenating
// "/api/..." can never produce a double slash.
func normalizeBasePath(basePath string) string {
	if basePath == "" || basePath == "/" {
		return ""
	}
	return strings.TrimSuffix(basePath, "/")
}

// RegisterRoutes mounts the AI gateway endpoints on the provided mux:
//
//   - <basePath>/api/ai/chat              — streams ACP turns to/from the sidecar.
//   - <basePath>/api/ai/mcp/<id>[/...]    — turn-scoped MCP endpoint (only when MCP
//     is enabled). Both the slash and no-slash forms are mounted; the {mcpRouteID}
//     wildcard is more specific than the shared "/api/ai/mcp/" pattern jaeger-query
//     mounts, so all coexist.
func (h *Handler) RegisterRoutes(router *http.ServeMux) {
	router.Handle(h.basePath+routeChat, h.guarded(h.chat))
	if h.mcp != nil {
		h.mcp.registerRoutes(router, h.guarded(h.mcp))
	}
}

// guarded puts next behind the auth middleware when there is one.
func (h *Handler) guarded(next http.Handler) http.Handler {
	if h.authMiddleware == nil {
		return next
	}
	return h.authMiddleware(next)
}
