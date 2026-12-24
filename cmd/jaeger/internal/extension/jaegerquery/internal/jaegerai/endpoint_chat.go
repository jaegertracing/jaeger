// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	acp "github.com/coder/acp-go-sdk"
	"go.opentelemetry.io/collector/config/configopaque"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/auth/bearertoken"
	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/version"
)

// ChatRequest is the AG-UI payload accepted by the chat endpoint. It is the
// AG-UI RunAgentInput shape — messages, tools, context, thread/run ids — so
// the gateway can be addressed by stock AG-UI clients without translation.
type ChatRequest = aguitypes.RunAgentInput

// chatEndpoint manages the AI gateway requests. Incoming AG-UI RunAgentInput
// payloads are translated into ACP prompts against a sidecar agent, and the
// resulting ACP notifications are streamed back to the caller as AG-UI SSE
// events.
type chatEndpoint struct {
	Logger *zap.Logger
	// turns registers each turn's AG-UI run and UI tools so the
	// turn-scoped MCP endpoint can resolve an active turn. Always non-nil (set by
	// the constructor).
	turns *turnRegistry
	// sessions tracks active ACP sessions per conversation (caller + AG-UI
	// threadId), enabling session reuse across multi-turn conversations, and
	// serialises the turns of one conversation.
	sessions *sessionRegistry
	// callerIdentity derives the authenticated caller from the request context.
	// Always non-nil; tests replace it to act as different callers.
	callerIdentity func(context.Context) string
	// sessionReuse keeps a conversation's ACP session between turns. NewHandler
	// sets it from Config.SessionReuse; it only takes effect for a caller whose
	// identity the gateway can derive, so an unidentified caller always gets a
	// fresh session with replay.
	sessionReuse bool
	// tenantScopeRequired is true when query-server tenancy is enabled. A missing
	// tenant in the validated request context makes session reuse unsafe.
	tenantScopeRequired bool
	// mcpBaseURL is the scheme+authority announced for the turn-scoped MCP
	// endpoint. NewHandler sets it only when that endpoint is actually mounted and
	// a reachable address is known, so empty means announce nothing.
	mcpBaseURL   string
	sidecarWSURL string
	// sidecarHeaders are sent on the agent WebSocket handshake; see Config.AgentHeaders.
	sidecarHeaders     configopaque.MapList
	basePath           string
	maxRequestBodySize int64
	// crossOrigin rejects cross-origin browser requests. Always non-nil; NewHandler
	// adds the trusted origins.
	crossOrigin *http.CrossOriginProtection
}

// mcpServerName is the human-readable name the gateway gives its MCP server in the
// session/new announcement. Agents surface it in logs and tool namespacing, so keep
// it stable.
const mcpServerName = "jaeger"

// announceMCP builds this turn's NewSessionRequest.mcpServers, pointing the sidecar
// at the turn-scoped MCP endpoint. Without it the endpoint is dormant: it serves the
// telemetry tools and the turn's UI tools, but no agent knows the URL to dial.
//
// The announcement is capability-gated on the agent's InitializeResponse: ACP
// requires an agent to opt into each McpServer variant, and announcing one it cannot
// consume would make it fail the session. Streamable HTTP is the only variant the
// gateway offers today.
func (h *chatEndpoint) announceMCP(ctx context.Context, caps acp.AgentCapabilities, grant turnGrant) []acp.McpServer {
	if grant.routeID == "" || h.mcpBaseURL == "" || !caps.McpCapabilities.Http {
		return []acp.McpServer{}
	}
	return []acp.McpServer{{
		Http: &acp.McpServerHttpInline{
			Type:    "http",
			Name:    mcpServerName,
			Url:     h.mcpBaseURL + h.basePath + routeMCPPrefix + grant.routeID + "/",
			Headers: turnServerHeaders(ctx, grant),
		},
	}}
}

// turnServerHeaders lists the headers the agent must send on every request to the
// turn's MCP server: the turn's token, and the chat caller's identity as the query
// server's middleware captured it from the chat request: the propagated bearer
// token and the header_forwarding captures. The captures keep their inbound names,
// because the tool request comes back to this same server and its middleware reads
// those names; the handshake sends the captures under their outbound names and no
// bearer token (see DialWsAdapter). The agent returns the headers on its tool calls,
// so the same middleware that read the caller's identity from the chat request reads
// it from each tool call, and the turn-scoped endpoint never has to remember who
// the caller was.
func turnServerHeaders(ctx context.Context, grant turnGrant) []acp.HttpHeader {
	header := make(http.Header)
	for _, c := range headerforwarding.CapturedFromContext(ctx) {
		// Delete the name first, so that two header_forwarding entries that
		// read the same inbound header do not list all of its values twice.
		header.Del(c.Header.HTTPName)
		for _, v := range c.Values {
			header.Add(c.Header.HTTPName, v)
		}
	}
	bearertoken.SetAuthorizationHeader(ctx, header)
	header.Set(turnTokenHeader, grant.token)
	names := slices.Sorted(maps.Keys(header))
	headers := make([]acp.HttpHeader, 0, len(names))
	for _, name := range names {
		for _, v := range header.Values(name) {
			headers = append(headers, acp.HttpHeader{Name: name, Value: v})
		}
	}
	return headers
}

// newChatEndpoint wires the chat endpoint against a sidecar WebSocket URL.
// basePath is the jaeger-query base path; it is normalized once and kept on the endpoint
// for consistency with sibling handlers even though ServeHTTP does not currently
// read it. mcpBaseURL defaults to the zero value — the announcement stays off until
// NewHandler enables it — so tests that do not exercise MCP need no extra wiring.
func newChatEndpoint(logger *zap.Logger, turns *turnRegistry, sidecarWSURL string, sidecarHeaders configopaque.MapList, basePath string, maxRequestBodySize int64) *chatEndpoint {
	return newChatEndpointWithSessions(logger, turns, newSessionRegistry(0), sidecarWSURL, sidecarHeaders, basePath, maxRequestBodySize)
}

func newChatEndpointWithSessions(logger *zap.Logger, turns *turnRegistry, sessions *sessionRegistry, sidecarWSURL string, sidecarHeaders configopaque.MapList, basePath string, maxRequestBodySize int64) *chatEndpoint {
	if sessions == nil {
		sessions = newSessionRegistry(0)
	}
	return &chatEndpoint{
		Logger:             logger,
		turns:              turns,
		sessions:           sessions,
		sidecarWSURL:       sidecarWSURL,
		sidecarHeaders:     sidecarHeaders,
		basePath:           normalizeBasePath(basePath),
		maxRequestBodySize: maxRequestBodySize,
		crossOrigin:        http.NewCrossOriginProtection(),
		callerIdentity:     callerIdentity,
	}
}

// trustOrigins trusts the CORS allowed_origins in the cross-origin check. Wildcard
// and non-origin entries are skipped. Entries are lowercased because CORS matches
// origins case-insensitively but the check matches them exactly.
func (h *chatEndpoint) trustOrigins(origins []string) {
	for _, origin := range origins {
		if strings.Contains(origin, "*") {
			h.Logger.Warn("Wildcard CORS origin is not trusted by the AI chat endpoint", zap.String("origin", origin))
			continue
		}
		if err := h.crossOrigin.AddTrustedOrigin(strings.ToLower(origin)); err != nil {
			h.Logger.Warn("CORS origin is not trusted by the AI chat endpoint", zap.String("origin", origin), zap.Error(err))
		}
	}
}

func (h *chatEndpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Only POST method is supported", http.StatusMethodNotAllowed)
		return
	}

	// Refuse cross-origin browser requests before anything reaches the agent.
	// Without this, any page a user visits could POST a prompt here as a CORS
	// "simple" request (e.g. Content-Type: text/plain), which browsers send
	// without a preflight, and drive the agent on the user's behalf.
	if err := h.crossOrigin.Check(r); err != nil {
		h.Logger.Debug("Rejected cross-origin AI chat request",
			zap.Error(err),
			zap.String("origin", r.Header.Get("Origin")),
			zap.String("sec_fetch_site", r.Header.Get("Sec-Fetch-Site")),
			zap.String("host", r.Host))
		http.Error(w, "Cross-origin request rejected", http.StatusForbidden)
		return
	}

	// Limit the size of the request body to prevent memory/CPU abuse.
	r.Body = http.MaxBytesReader(w, r.Body, h.maxRequestBodySize)
	defer r.Body.Close()

	var req ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	prompt, err := latestUserMessageText(req.Messages)
	if err != nil {
		http.Error(w, "messages must include a user message with text content", http.StatusBadRequest)
		return
	}

	latestUserIdx := latestUserMessageIndex(req.Messages)

	if err := validateUIToolNames(req.Tools); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Preserve the original AG-UI tool declarations for the turn-scoped MCP
	// endpoint and browser events.
	rawUITools := encodeUIToolsAsRaw(req.Tools)

	ctx := r.Context()

	// Reuse is scoped to both the forwarded caller and the validated storage
	// tenant. If tenancy is enabled but an auth wrapper dropped the tenant from
	// context, the scope is unknown and this turn uses a fresh session with replay.
	principal := h.callerIdentity(ctx)
	sessionCaller, scopeKnown := sessionIdentity(ctx, principal, h.tenantScopeRequired)
	reuse := h.sessionReuse && scopeKnown && req.ThreadID != ""

	if reuse {
		// A cancelled waiter leaves the queue promptly and never starts ACP work.
		// A conversation that already holds its maximum turns is refused here
		// rather than queued, so one thread cannot pin unbounded handler state.
		unlockTurn, lockErr := h.sessions.lockTurn(ctx, sessionCaller, req.ThreadID)
		if lockErr != nil {
			http.Error(w, lockErr.Error(), http.StatusServiceUnavailable)
			return
		}
		if unlockTurn == nil {
			return
		}
		defer unlockTurn()
	}

	acpCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	adapter, err := DialWsAdapter(acpCtx, h.sidecarWSURL, h.sidecarHeaders, h.Logger)
	if err != nil {
		http.Error(w, "Failed to connect to agent backend", http.StatusBadGateway)
		return
	}
	defer adapter.Close()

	run := newAGUIRun(acpCtx, w, req.ThreadID, req.RunID)
	run.cancelPrompt = cancel

	// Register this turn's run and UI tools so the turn-scoped MCP endpoint can
	// confirm the turn is active, advertise its UI tools, and dispatch their calls
	// onto that run. The registry mints the route id and token, which we announce
	// to the sidecar below as the turn's MCP URL and header, and hands back a
	// closer.
	grant, closeTurn := h.turns.register(run, rawUITools)
	defer closeTurn()

	acpConn := acp.NewClientSideConnection(newACPClient(run), adapter, adapter)

	init, err := acpConn.Initialize(acpCtx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Fs:       acp.FileSystemCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
		ClientInfo: &acp.Implementation{
			Name:    "jaeger-ai-gateway",
			Version: version.Get().GitVersion,
		},
	})
	if err != nil {
		http.Error(w, fmt.Sprintf("Error initializing agent: %v", err), http.StatusBadGateway)
		return
	}

	// Enrich the existing HTTP server span (created by otelhttp around this
	// handler) with GenAI attributes identifying the sidecar agent handling
	// this turn. No new span: the agent's own name/version only becomes known
	// after this response, so it can't be set as a span-start attribute, and
	// a dedicated child span would just duplicate what the HTTP span already
	// records for timing/status.
	span := oteltrace.SpanFromContext(ctx)
	span.SetAttributes(otelsemconv.GenAIOperationNameInvokeAgent)
	if init.AgentInfo != nil {
		span.SetAttributes(otelsemconv.GenAIAgentName(init.AgentInfo.Name))
		if init.AgentInfo.Version != "" {
			span.SetAttributes(otelsemconv.GenAIAgentVersion(init.AgentInfo.Version))
		}
	}

	var (
		sessionID acp.SessionId
		isResumed bool
	)

	canResume := init.AgentCapabilities.SessionCapabilities.Resume != nil
	canClose := init.AgentCapabilities.SessionCapabilities.Close != nil

	if reuse {
		if existingSessionID, ok := h.sessions.get(sessionCaller, req.ThreadID); ok {
			if canResume {
				resumeReq := acp.ResumeSessionRequest{
					Cwd:        "/",
					SessionId:  existingSessionID,
					McpServers: h.announceMCP(ctx, init.AgentCapabilities, grant),
				}
				if _, err := acpConn.ResumeSession(acpCtx, resumeReq); err == nil {
					sessionID = existingSessionID
					isResumed = true
				} else {
					h.Logger.Debug("session/resume failed, falling back to session/new with replay",
						zap.String("thread_id", req.ThreadID),
						zap.String("session_id", string(existingSessionID)),
						zap.Error(err),
					)
					// Drop only the mapping this turn found; a concurrent turn on the
					// same thread may already have stored a newer session.
					h.sessions.deleteIfMatch(sessionCaller, req.ThreadID, existingSessionID)
				}
			} else {
				// This agent cannot resume. Discard its stale mapping so a later
				// resume-capable connection cannot skip the turns replayed here.
				h.sessions.deleteIfMatch(sessionCaller, req.ThreadID, existingSessionID)
			}
		}
	}

	if !isResumed {
		newSessionReq := acp.NewSessionRequest{
			// "/" is a placeholder: the gateway advertises no fs capability in
			// Initialize, so Cwd is never resolved against a real filesystem.
			// ACP requires the field to be non-empty, hence this constant.
			Cwd: "/",
			// Point the sidecar at this turn's turn-scoped MCP endpoint, on the
			// transports it advertised support for in Initialize.
			McpServers: h.announceMCP(ctx, init.AgentCapabilities, grant),
		}
		sess, err := acpConn.NewSession(acpCtx, newSessionReq)
		if err != nil {
			http.Error(w, fmt.Sprintf("Error creating session: %v", err), http.StatusBadGateway)
			return
		}
		sessionID = sess.SessionId

		if reuse && canResume {
			h.sessions.set(sessionCaller, req.ThreadID, sessionID)
		} else if canClose {
			defer closeACPSession(ctx, acpConn, init.AgentCapabilities, sessionID, h.Logger)
		}
	}
	span.SetAttributes(otelsemconv.GenAIConversationID(string(sessionID)))

	var promptBlocks []acp.ContentBlock
	if !isResumed && latestUserIdx > 0 {
		promptBlocks = append(promptBlocks, historyPromptBlocks(req.Messages, latestUserIdx)...)
	}
	promptBlocks = append(promptBlocks, acp.TextBlock(prompt))
	for _, ctxText := range contextTextEntries(req.Context) {
		promptBlocks = append(promptBlocks, acp.TextBlock(ctxText))
	}

	// Set streaming headers just before Prompt: SessionUpdate callbacks
	// start firing SSE frames from here on, and headers must be committed
	// before the first write. Earlier errors (decode/dial/initialize/
	// new_session) use http.Error with a standard status code since no
	// streaming contract has been established yet.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	run.startRun()

	// Prompt blocks until the sidecar completes the ACP turn. The
	// acp-go-sdk drains pending SessionUpdate notifications before the
	// call returns, so by the time we reach finishRun() all streamed
	// content has been written.
	//
	// Inject the active trace context into _meta so a sidecar that extracts
	// it (SEP-414 style, same as the MCP tool-call boundary) parents its own
	// agentic-loop spans under this request's span, joining what would
	// otherwise be two disconnected traces into one.
	promptResp, err := acpConn.Prompt(acpCtx, acp.PromptRequest{
		SessionId: sessionID,
		Prompt:    promptBlocks,
		Meta:      injectTraceContextIntoMeta(ctx, nil),
	})
	if err != nil {
		// Drop only the mapping this turn used, so a delayed failure cannot
		// discard a newer session that another turn of the thread stored. When
		// this turn still owns the session, close it here: this is the only
		// point that holds both the mapping and the connection it lives on.
		if reuse && h.sessions.deleteIfMatch(sessionCaller, req.ThreadID, sessionID) {
			closeACPSession(ctx, acpConn, init.AgentCapabilities, sessionID, h.Logger)
		}
		// The agent, not Jaeger, refused or failed the turn. Saying so names the
		// layer, because the agent's own error text rarely does.
		run.failRun(fmt.Sprintf("The agent failed the turn (ACP session/prompt): %v", err))
		return
	}

	run.finishRun(string(promptResp.StopReason))
	if reuse && run.streamWriteFailed() {
		if h.sessions.deleteIfMatch(sessionCaller, req.ThreadID, sessionID) {
			closeACPSession(ctx, acpConn, init.AgentCapabilities, sessionID, h.Logger)
		}
		return
	}

	// Refresh the idle timer only after the complete stream was delivered. If
	// any event write failed, the branch above evicts the session without touch.
	if reuse {
		h.sessions.touch(sessionCaller, req.ThreadID, sessionID)
	}
}
