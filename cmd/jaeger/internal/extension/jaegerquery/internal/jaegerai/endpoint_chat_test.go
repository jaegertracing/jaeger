// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/coder/acp-go-sdk"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai/internal/acptest"
	"github.com/jaegertracing/jaeger/internal/auth/bearertoken"
	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/tenancy"
	"github.com/jaegertracing/jaeger/internal/version"
)

type mockACPAgent struct {
	acptest.UnimplementedAgent

	mu sync.Mutex

	initializeReq    *acp.InitializeRequest
	newSessionReq    *acp.NewSessionRequest
	promptReq        *acp.PromptRequest
	closeSessionReq  *acp.CloseSessionRequest
	resumeSessionReq *acp.ResumeSessionRequest

	newSessionCalls    int
	resumeSessionCalls int

	// agentCapabilities is what Initialize advertises back to the gateway.
	// Default zero value (empty caps) matches the legacy sidecar contract;
	// tests that exercise the capability-gated session/close path opt in
	// by setting SessionCapabilities.Close.
	agentCapabilities acp.AgentCapabilities

	// agentInfo is returned as InitializeResponse.AgentInfo when set. Left
	// nil by default to match sidecars that don't advertise identity.
	agentInfo *acp.Implementation

	promptStopReason acp.StopReason

	initializeErr    error
	newSessionErr    error
	promptErr        error
	closeSessionErr  error
	resumeSessionErr error

	// promptHook is called during Prompt before returning, allowing tests to
	// send SessionUpdate notifications via asc.
	promptHook func(context.Context, *acp.AgentSideConnection, acp.PromptRequest)

	// promptGate runs inside Prompt, so a test can hold a turn open and observe
	// whether another turn starts while it runs.
	promptGate func()

	// inFlightPrompts and peakPrompts record how many prompts overlapped.
	inFlightPrompts int
	peakPrompts     int

	// asc is set by startMockACPWebSocketServer so Prompt can send SessionUpdate notifications.
	asc *acp.AgentSideConnection
}

func (a *mockACPAgent) Initialize(_ context.Context, params acp.InitializeRequest) (acp.InitializeResponse, error) {
	if a.initializeErr != nil {
		return acp.InitializeResponse{}, a.initializeErr
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cp := params
	a.initializeReq = &cp
	return acp.InitializeResponse{
		ProtocolVersion:   params.ProtocolVersion,
		AgentCapabilities: a.agentCapabilities,
		AgentInfo:         a.agentInfo,
		AuthMethods:       []acp.AuthMethod{},
	}, nil
}

func (a *mockACPAgent) CloseSession(_ context.Context, params acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cp := params
	a.closeSessionReq = &cp
	if a.closeSessionErr != nil {
		return acp.CloseSessionResponse{}, a.closeSessionErr
	}
	return acp.CloseSessionResponse{}, nil
}

func (a *mockACPAgent) NewSession(_ context.Context, params acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	if a.newSessionErr != nil {
		return acp.NewSessionResponse{}, a.newSessionErr
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.newSessionCalls++
	cp := params
	a.newSessionReq = &cp
	return acp.NewSessionResponse{SessionId: "sess-test"}, nil
}

func (a *mockACPAgent) ResumeSession(_ context.Context, params acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.resumeSessionCalls++
	cp := params
	a.resumeSessionReq = &cp
	if a.resumeSessionErr != nil {
		return acp.ResumeSessionResponse{}, a.resumeSessionErr
	}
	return acp.ResumeSessionResponse{}, nil
}

func (a *mockACPAgent) Prompt(ctx context.Context, params acp.PromptRequest) (acp.PromptResponse, error) {
	a.mu.Lock()
	a.inFlightPrompts++
	if a.inFlightPrompts > a.peakPrompts {
		a.peakPrompts = a.inFlightPrompts
	}
	gate := a.promptGate
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.inFlightPrompts--
		a.mu.Unlock()
	}()
	if gate != nil {
		gate()
	}

	if a.promptErr != nil {
		return acp.PromptResponse{}, a.promptErr
	}
	a.mu.Lock()
	cp := params
	a.promptReq = &cp
	hook := a.promptHook
	conn := a.asc
	a.mu.Unlock()

	if hook != nil && conn != nil {
		hook(ctx, conn, cp)
	}

	reason := a.promptStopReason
	if reason == "" {
		reason = acp.StopReasonEndTurn
	}
	return acp.PromptResponse{StopReason: reason}, nil
}

func (a *mockACPAgent) snapshot() (*acp.InitializeRequest, *acp.NewSessionRequest, *acp.PromptRequest) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.initializeReq, a.newSessionReq, a.promptReq
}

func (a *mockACPAgent) capturedCloseRequest() *acp.CloseSessionRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closeSessionReq
}

func (a *mockACPAgent) capturedResumeRequest() *acp.ResumeSessionRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.resumeSessionReq
}

// peakConcurrentPrompts reports the most prompts that were ever in flight at the
// same time, which is how the serialisation tests observe overlapping turns.
func (a *mockACPAgent) peakConcurrentPrompts() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.peakPrompts
}

func startMockACPWebSocketServer(t *testing.T, agent *mockACPAgent) (string, func()) {
	t.Helper()

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		adapter := NewWsAdapter(conn, zap.NewNop())
		asc := acp.NewAgentSideConnection(agent, adapter, adapter)
		agent.mu.Lock()
		agent.asc = asc
		agent.mu.Unlock()

		<-asc.Done()
	}))

	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		server.Config.Shutdown(ctx)
		server.Close()
	}

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	return wsURL, cleanup
}

// newAGUIRequest builds a minimal AG-UI RunAgentInput carrying a single
// user message with the supplied prompt text. Tests that need richer
// payloads (tools, context, thread/run ids) construct ChatRequest
// inline.
func newAGUIRequest(prompt string) ChatRequest {
	return ChatRequest{
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: prompt}},
	}
}

func TestChatEndpointSendsACPProtocolRequests(t *testing.T) {
	agent := &mockACPAgent{}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "/jaeger", 1<<20)

	reqBody, err := json.Marshal(newAGUIRequest("trace for service checkout"))
	require.NoError(t, err, "failed to marshal request")

	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	req.Host = "gateway.example:16686"
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "unexpected status code, body=%q", rr.Body.String())

	initReq, sessionReq, promptReq := agent.snapshot()
	require.NotNil(t, initReq, "expected initialize request to be captured")
	require.NotNil(t, sessionReq, "expected new session request to be captured")
	require.NotNil(t, promptReq, "expected prompt request to be captured")

	require.EqualValues(t, acp.ProtocolVersionNumber, initReq.ProtocolVersion, "initialize protocol version mismatch")
	require.False(t, initReq.ClientCapabilities.Fs.ReadTextFile || initReq.ClientCapabilities.Fs.WriteTextFile || initReq.ClientCapabilities.Terminal, "unexpected client capabilities in initialize: %+v", initReq.ClientCapabilities)
	require.NotNil(t, initReq.ClientInfo, "client info should not be nil")
	require.Equal(t, "jaeger-ai-gateway", initReq.ClientInfo.Name, "client name mismatch")
	require.Equal(t, version.Get().GitVersion, initReq.ClientInfo.Version, "client version mismatch")

	require.Equal(t, "/", sessionReq.Cwd, "session/new cwd mismatch")
	require.Empty(t, sessionReq.McpServers,
		"the gateway does not announce the turn-scoped MCP endpoint yet — that is a follow-up PR")
	require.Empty(t, sessionReq.Meta,
		"Meta must be omitted when the AG-UI request carries no tools")

	require.EqualValues(t, "sess-test", promptReq.SessionId, "prompt sessionId mismatch")
	require.Len(t, promptReq.Prompt, 1, "prompt content length mismatch")
	require.NotNil(t, promptReq.Prompt[0].Text, "prompt text should not be nil")
	require.Equal(t, "trace for service checkout", promptReq.Prompt[0].Text.Text, "prompt text mismatch")

	require.Equal(t, "text/event-stream", rr.Header().Get("Content-Type"), "content type mismatch")
	require.Equal(t, "no-cache", rr.Header().Get("Cache-Control"), "cache-control mismatch")
	require.Empty(t, rr.Header().Get("Connection"), "Connection is a hop-by-hop header managed by net/http")
}

// spanRecorder wraps an in-memory tracer provider so tests can start a span
// standing in for the otelhttp-created request span, run the handler, then
// inspect what got recorded on it.
type spanRecorder struct {
	provider *tracesdk.TracerProvider
	exporter *tracetest.InMemoryExporter
	span     trace.Span
}

// exportedSpans ends the recorder's span, flushes the provider, and returns
// the exported spans.
func (s *spanRecorder) exportedSpans(t *testing.T) []tracetest.SpanStub {
	t.Helper()
	s.span.End()
	require.NoError(t, s.provider.ForceFlush(context.Background()))
	return s.exporter.GetSpans()
}

// newSpanRecordingRequest builds a request whose context carries a real,
// recording span (as otelhttp middleware would provide in production), so
// ServeHTTP's SpanFromContext(ctx) enriches an actual span instead of a
// no-op one.
func newSpanRecordingRequest(t *testing.T, method, target string, body []byte) (*http.Request, *httptest.ResponseRecorder, *spanRecorder) {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	provider := tracesdk.NewTracerProvider(
		tracesdk.WithSyncer(exporter),
		tracesdk.WithSampler(tracesdk.AlwaysSample()),
	)
	t.Cleanup(func() {
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	spanCtx, span := provider.Tracer("test").Start(context.Background(), "http.server")
	req := httptest.NewRequest(method, target, bytes.NewReader(body)).WithContext(spanCtx)
	return req, httptest.NewRecorder(), &spanRecorder{provider: provider, exporter: exporter, span: span}
}

func assertHasStringAttribute(t *testing.T, attrs []attribute.KeyValue, key, value string) {
	t.Helper()
	for _, attr := range attrs {
		if string(attr.Key) == key && attr.Value.AsString() == value {
			return
		}
	}
	t.Fatalf("attribute %s=%s not found in %+v", key, value, attrs)
}

func assertLacksAttribute(t *testing.T, attrs []attribute.KeyValue, key string) {
	t.Helper()
	for _, attr := range attrs {
		require.NotEqual(t, key, string(attr.Key), "attribute %s should not be set: %+v", key, attrs)
	}
}

func TestChatEndpointSetsGenAISpanAttributesWithAgentInfo(t *testing.T) {
	agent := &mockACPAgent{
		agentInfo: &acp.Implementation{Name: "gemini-sidecar", Version: "1.2.3"},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "/jaeger", 1<<20)

	reqBody, err := json.Marshal(newAGUIRequest("trace for service checkout"))
	require.NoError(t, err, "failed to marshal request")

	req, rr, recorder := newSpanRecordingRequest(t, http.MethodPost, "/api/ai/chat", reqBody)
	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, "unexpected status code, body=%q", rr.Body.String())

	spans := recorder.exportedSpans(t)
	require.Len(t, spans, 1, "handler must enrich the existing span, not create a new one")
	attrs := spans[0].Attributes

	assertHasStringAttribute(t, attrs, string(otelsemconv.GenAIOperationNameInvokeAgent.Key), "invoke_agent")
	assertHasStringAttribute(t, attrs, string(otelsemconv.GenAIAgentName("").Key), "gemini-sidecar")
	assertHasStringAttribute(t, attrs, string(otelsemconv.GenAIAgentVersion("").Key), "1.2.3")
	assertHasStringAttribute(t, attrs, string(otelsemconv.GenAIConversationID("").Key), "sess-test")
}

func TestChatEndpointSetsGenAISpanAttributesWithoutAgentInfo(t *testing.T) {
	agent := &mockACPAgent{} // legacy sidecar: no AgentInfo advertised
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "/jaeger", 1<<20)

	reqBody, err := json.Marshal(newAGUIRequest("trace for service checkout"))
	require.NoError(t, err, "failed to marshal request")

	req, rr, recorder := newSpanRecordingRequest(t, http.MethodPost, "/api/ai/chat", reqBody)
	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, "unexpected status code, body=%q", rr.Body.String())

	spans := recorder.exportedSpans(t)
	require.Len(t, spans, 1)
	attrs := spans[0].Attributes

	assertHasStringAttribute(t, attrs, string(otelsemconv.GenAIOperationNameInvokeAgent.Key), "invoke_agent")
	assertHasStringAttribute(t, attrs, string(otelsemconv.GenAIConversationID("").Key), "sess-test")
	assertLacksAttribute(t, attrs, string(otelsemconv.GenAIAgentName("").Key))
	assertLacksAttribute(t, attrs, string(otelsemconv.GenAIAgentVersion("").Key))
}

func TestChatEndpointInjectsTraceContextIntoPromptMeta(t *testing.T) {
	agent := &mockACPAgent{}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "/jaeger", 1<<20)

	reqBody, err := json.Marshal(newAGUIRequest("trace for service checkout"))
	require.NoError(t, err, "failed to marshal request")

	req, rr, recorder := newSpanRecordingRequest(t, http.MethodPost, "/api/ai/chat", reqBody)
	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, "unexpected status code, body=%q", rr.Body.String())

	spans := recorder.exportedSpans(t)
	require.Len(t, spans, 1)
	requestSpan := spans[0]

	_, _, promptReq := agent.snapshot()
	require.NotNil(t, promptReq, "expected prompt request to be captured")
	require.NotNil(t, promptReq.Meta, "expected Prompt _meta to carry the injected trace context")

	traceparent, ok := promptReq.Meta["traceparent"].(string)
	require.True(t, ok, "expected traceparent in Prompt _meta, got %+v", promptReq.Meta)
	assert.Contains(t, traceparent, requestSpan.SpanContext.TraceID().String(),
		"injected traceparent should carry the same trace id as the request span, so the sidecar can join the same trace")
}

func TestChatEndpointRegistersTurnInRegistry(t *testing.T) {
	turns := newTurnRegistry()
	var duringTurn int
	agent := &mockACPAgent{
		// Observe the registry mid-turn: by the time Prompt runs, the chat
		// handler has registered this turn's stream.
		promptHook: func(context.Context, *acp.AgentSideConnection, acp.PromptRequest) {
			duringTurn = turns.count()
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.turns = turns

	reqBody, err := json.Marshal(newAGUIRequest("where is the latency"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "body=%q", rr.Body.String())
	assert.Equal(t, 1, duringTurn, "the turn's stream must be registered while the turn is in flight")
	assert.Equal(t, 0, turns.count(), "the stream must be removed at end of turn")
}

func httpCaps(supported bool) acp.AgentCapabilities {
	return acp.AgentCapabilities{
		McpCapabilities: acp.McpCapabilities{Http: supported},
	}
}

const testBaseURL = "https://jaeger.example.com:16686"

// announceEndpoint is a chatEndpoint reduced to the fields announceMCP reads, so the
// announcement can be exercised without standing up a sidecar.
func announceEndpoint(baseURL, basePath string) *chatEndpoint {
	return &chatEndpoint{mcpBaseURL: baseURL, basePath: basePath}
}

func TestAnnounceMCPOverHTTP(t *testing.T) {
	got := announceEndpoint(testBaseURL, "").announceMCP(t.Context(), httpCaps(true), turnGrant{routeID: "route-1", token: "tok"})
	require.Len(t, got, 1)
	require.NotNil(t, got[0].Http)
	assert.Equal(t, "http", got[0].Http.Type)
	assert.Equal(t, mcpServerName, got[0].Http.Name)
	assert.Equal(t, testBaseURL+"/api/ai/mcp/route-1/", got[0].Http.Url)
	assert.Equal(t, []acp.HttpHeader{{Name: turnTokenHeader, Value: "tok"}}, got[0].Http.Headers,
		"the turn's token is announced as a header the agent must send")
}

// TestAnnounceMCPRequiresHTTPCapability is the core contract: ACP requires an agent
// to opt into each McpServer variant, so announcing HTTP to an agent that cannot
// consume it would make it fail the session.
func TestAnnounceMCPRequiresHTTPCapability(t *testing.T) {
	got := announceEndpoint(testBaseURL, "").announceMCP(t.Context(), httpCaps(false), turnGrant{routeID: "route-1", token: "tok"})
	assert.Empty(t, got, "an agent that did not advertise mcpCapabilities.http is offered nothing")
}

// TestTurnServerHeaders lists what the agent is told to send on every request to
// the turn's MCP server: the turn token always, and the chat caller's identity
// when the query server's middleware captured one on the chat request.
func TestTurnServerHeaders(t *testing.T) {
	grant := turnGrant{routeID: "route-1", token: "tok-turn"}

	t.Run("no identity on the chat request", func(t *testing.T) {
		got := turnServerHeaders(t.Context(), grant)
		assert.Equal(t, []acp.HttpHeader{{Name: turnTokenHeader, Value: "tok-turn"}}, got)
	})

	t.Run("bearer token and forwarded headers", func(t *testing.T) {
		ctx := bearertoken.ContextWithBearerToken(t.Context(), "tok-user")
		ctx = headerforwarding.ContextWithCaptured(ctx, []headerforwarding.CapturedHeader{
			{Header: &headerforwarding.ForwardedHeader{HTTPName: "X-User", HTTPOutboundName: "X-Forwarded-User"}, Values: []string{"alice"}},
			{Header: &headerforwarding.ForwardedHeader{HTTPName: "X-Identity-Token"}, Values: []string{"id-123"}},
		})
		got := turnServerHeaders(ctx, grant)
		assert.Equal(t, []acp.HttpHeader{
			{Name: "Authorization", Value: "Bearer tok-user"},
			{Name: "X-Identity-Token", Value: "id-123"},
			{Name: turnTokenHeader, Value: "tok-turn"},
			{Name: "X-User", Value: "alice"},
		}, got, "a renamed header keeps its inbound name, which is the name the query server's middleware reads when the request comes back")
	})

	t.Run("repeated forwarded header", func(t *testing.T) {
		ctx := headerforwarding.ContextWithCaptured(t.Context(), []headerforwarding.CapturedHeader{
			{
				Header: &headerforwarding.ForwardedHeader{HTTPName: "X-User"},
				Values: []string{"mallory", "alice"},
			},
		})
		got := turnServerHeaders(ctx, grant)
		assert.Equal(t, []acp.HttpHeader{
			{
				Name:  turnTokenHeader,
				Value: "tok-turn",
			},
			{
				Name:  "X-User",
				Value: "mallory",
			},
			{
				Name:  "X-User",
				Value: "alice",
			},
		}, got, "each value is its own entry, in the order received")
	})

	t.Run("two entries share an inbound name", func(t *testing.T) {
		ctx := headerforwarding.ContextWithCaptured(t.Context(), []headerforwarding.CapturedHeader{
			{
				Header: &headerforwarding.ForwardedHeader{
					HTTPName:         "X-User",
					HTTPOutboundName: "X-Forwarded-User",
				},
				Values: []string{"mallory", "alice"},
			},
			{
				Header: &headerforwarding.ForwardedHeader{
					HTTPName:         "X-User",
					HTTPOutboundName: "X-Original-User",
				},
				Values: []string{"mallory", "alice"},
			},
		})
		got := turnServerHeaders(ctx, grant)
		assert.Equal(t, []acp.HttpHeader{
			{
				Name:  turnTokenHeader,
				Value: "tok-turn",
			},
			{
				Name:  "X-User",
				Value: "mallory",
			},
			{
				Name:  "X-User",
				Value: "alice",
			},
		}, got, "the inbound header is listed once, however many entries forward it")
	})
}

// TestAnnounceMCPRequiresBaseURL covers both reasons mcpBaseURL is empty: the
// turn-scoped endpoint is not mounted at all, or it is mounted but no reachable
// address is known (see Config.ResolveMCPBaseURL).
func TestAnnounceMCPRequiresBaseURL(t *testing.T) {
	got := announceEndpoint("", "").announceMCP(t.Context(), httpCaps(true), turnGrant{routeID: "route-1", token: "tok"})
	assert.Empty(t, got, "with no reachable base URL the endpoint is not announced")
}

func TestAnnounceMCPRequiresRouteID(t *testing.T) {
	got := announceEndpoint(testBaseURL, "").announceMCP(t.Context(), httpCaps(true), turnGrant{})
	assert.Empty(t, got, "without a route id there is no turn-scoped endpoint to announce")
}

func TestAnnounceMCPEmbedsBasePath(t *testing.T) {
	got := announceEndpoint("http://127.0.0.1:16686", "/jaeger").announceMCP(t.Context(), httpCaps(true), turnGrant{routeID: "u-1", token: "tok"})
	require.Len(t, got, 1)
	assert.Equal(t, "http://127.0.0.1:16686/jaeger/api/ai/mcp/u-1/", got[0].Http.Url,
		"the announced URL must carry the query server's base path")
}

// TestChatEndpointAnnouncesMCPEndpoint is the end-to-end wiring check: the turn's
// route id is registered in the turn registry and announced to the sidecar as a
// reachable URL, so the agent can finally dial the endpoint that #8973 made serve
// telemetry + UI tools.
func TestChatEndpointAnnouncesMCPEndpoint(t *testing.T) {
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			McpCapabilities: acp.McpCapabilities{Http: true},
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "/jaeger", 1<<20)
	handler.mcpBaseURL = "https://jaeger.example.com:16686"

	reqBody, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	_, sessionReq, _ := agent.snapshot()
	require.NotNil(t, sessionReq)
	require.Len(t, sessionReq.McpServers, 1, "the endpoint must be announced")
	require.NotNil(t, sessionReq.McpServers[0].Http)

	url := sessionReq.McpServers[0].Http.Url
	assert.True(t, strings.HasPrefix(url, "https://jaeger.example.com:16686/jaeger/api/ai/mcp/"),
		"announced URL must point at this turn's turn-scoped endpoint, got %q", url)
	assert.True(t, strings.HasSuffix(url, "/"))
	headers := sessionReq.McpServers[0].Http.Headers
	require.Len(t, headers, 1, "the turn's token is announced beside the URL")
	assert.Equal(t, turnTokenHeader, headers[0].Name)
	assert.NotEmpty(t, headers[0].Value)
	assert.Zero(t, handler.turns.count(), "the turn's registry entry is removed once the turn ends")
}

// TestChatEndpointAnnouncesNothingWhenMCPDisabled covers AI chat without MCP: no
// endpoint is mounted, so the sidecar must be pointed at nothing.
func TestChatEndpointAnnouncesNothingWhenMCPDisabled(t *testing.T) {
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			McpCapabilities: acp.McpCapabilities{Http: true},
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20) // no mcpServer

	reqBody, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	_, sessionReq, _ := agent.snapshot()
	require.NotNil(t, sessionReq)
	assert.Empty(t, sessionReq.McpServers, "no MCP server may be announced when MCP is off")
}

// TestChatEndpointAnnouncesNothingWithoutBaseURL covers the case where the base
// URL resolves to empty — a remote sidecar the gateway cannot infer an address for
// (see resolveMCPBaseURL), and no override configured. MCP is enabled (the shared
// server is present), but with no reachable URL the gateway announces nothing and
// the turn still completes, rather than announcing a URL the sidecar would fail to
// dial.
func TestChatEndpointAnnouncesNothingWithoutBaseURL(t *testing.T) {
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			McpCapabilities: acp.McpCapabilities{Http: true},
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	// mcpBaseURL deliberately left empty — ai.mcp configured without ai.mcp.base_url.

	reqBody, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, "the turn must still succeed without a base URL")

	_, sessionReq, _ := agent.snapshot()
	require.NotNil(t, sessionReq)
	assert.Empty(t, sessionReq.McpServers, "nothing may be announced when ai.mcp.base_url is unset")
}

func TestChatEndpointAppendsContextEntriesToPromptBlocks(t *testing.T) {
	agent := &mockACPAgent{}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)

	reqBody, err := json.Marshal(ChatRequest{
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "where is the latency?"}},
		Context: []aguitypes.Context{
			{Description: "trace_id", Value: "abc-123"},
			{Value: "user pressed checkout"},
		},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	_, _, promptReq := agent.snapshot()
	require.NotNil(t, promptReq)
	require.Len(t, promptReq.Prompt, 3, "expected one user-message block plus two context blocks")
	require.Equal(t, "where is the latency?", promptReq.Prompt[0].Text.Text)
	require.Equal(t, "trace_id:\nabc-123", promptReq.Prompt[1].Text.Text)
	require.Equal(t, "user pressed checkout", promptReq.Prompt[2].Text.Text)
}

func TestChatEndpointEmitsRunFinishedWithStopReasonInResult(t *testing.T) {
	agent := &mockACPAgent{promptStopReason: acp.StopReasonMaxTokens}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	reqBody, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	events := parseSSEEvents(t, rr.Body.String())
	types := eventTypes(events)
	require.Equal(t, []string{"RUN_STARTED", "RUN_FINISHED"}, types,
		"a turn with no streamed text should emit just the lifecycle frames")
	// AG-UI's RUN_FINISHED schema has no top-level stopReason field, so
	// the sidecar's StopReason rides inside the schema-supported `result`
	// payload. The frontend can read result.stopReason if it cares.
	finishedEvent := events[1]
	_, hasStopReasonAtRoot := finishedEvent["stopReason"]
	assert.False(t, hasStopReasonAtRoot,
		"stopReason must not be a top-level field — extras at that level are forbidden by the schema")
	result, ok := finishedEvent["result"].(map[string]any)
	require.True(t, ok, "stopReason must be wrapped in the schema-supported result payload")
	assert.Equal(t, "max_tokens", result["stopReason"])
}

func TestChatEndpointPropagatesThreadAndRunIDs(t *testing.T) {
	agent := &mockACPAgent{}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)

	reqBody, err := json.Marshal(ChatRequest{
		ThreadID: "thread-xyz",
		RunID:    "run-789",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "hello"}},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	events := parseSSEEvents(t, rr.Body.String())
	require.NotEmpty(t, events)
	assert.Equal(t, "thread-xyz", events[0]["threadId"])
	assert.Equal(t, "run-789", events[0]["runId"])
}

type failingFlusherResponseWriter struct {
	header http.Header
	status int
}

func (w *failingFlusherResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingFlusherResponseWriter) Write([]byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return 0, errors.New("forced write failure")
}

func (w *failingFlusherResponseWriter) WriteHeader(statusCode int) {
	w.status = statusCode
}

func (*failingFlusherResponseWriter) Flush() {}

type failOnEventResponseWriter struct {
	header    http.Header
	status    int
	body      bytes.Buffer
	failEvent string
}

func (w *failOnEventResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failOnEventResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if strings.Contains(string(p), w.failEvent) {
		return 0, errors.New("forced terminal event write failure")
	}
	return w.body.Write(p)
}

func (w *failOnEventResponseWriter) WriteHeader(statusCode int) {
	w.status = statusCode
}

func (*failOnEventResponseWriter) Flush() {}

func TestNewChatEndpointPassesThroughConfig(t *testing.T) {
	h := newChatEndpoint(zap.NewNop(), newTurnRegistry(), "ws://localhost:1", nil, "/jaeger", 512)
	require.Equal(t, int64(512), h.maxRequestBodySize, "expected configured maxRequestBodySize")
	require.Equal(t, "ws://localhost:1", h.sidecarWSURL, "expected configured sidecarWSURL")
	require.Equal(t, "/jaeger", h.basePath, "expected configured basePath")
}

func TestChatEndpointMethodNotAllowed(t *testing.T) {
	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), "ws://127.0.0.1:1", nil, "", 1<<20)
	req := httptest.NewRequest(http.MethodGet, "/api/ai/chat", http.NoBody)
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusMethodNotAllowed, rr.Code, "unexpected status code")
}

func TestChatEndpointBadRequest(t *testing.T) {
	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), "ws://127.0.0.1:1", nil, "", 1<<20)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader("{"))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code, "unexpected status code")
}

func TestChatEndpointEmptyPrompt(t *testing.T) {
	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), "ws://127.0.0.1:1", nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("   "))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code, "unexpected status code")
	require.Contains(t, rr.Body.String(), "messages must include a user message with text content")
}

func TestChatEndpointNoUserMessage(t *testing.T) {
	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), "ws://127.0.0.1:1", nil, "", 1<<20)
	body, err := json.Marshal(ChatRequest{
		Messages: []aguitypes.Message{{Role: "assistant", Content: "no user message in this run"}},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code,
		"a RunAgentInput with no user message must fail with 400, not silently succeed")
	require.Contains(t, rr.Body.String(), "messages must include a user message with text content")
}

func TestChatEndpointRejectsBlankUIToolName(t *testing.T) {
	// End-to-end check: a tools array carrying a blank name must short-
	// circuit at the gateway boundary with a 400 — the request must
	// never reach the agent (no ACP dial). The unit tests on
	// validateUIToolNames pin the function-level contract; this
	// test pins that the handler wires the contract into the HTTP path.
	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), "ws://127.0.0.1:1", nil, "", 1<<20)

	body, err := json.Marshal(ChatRequest{
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "hi"}},
		Tools: []aguitypes.Tool{
			{Name: "good_tool"},
			{Name: "   "}, // blank — would prefix to "ui_   "
		},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code,
		"a blank tool name must fail validation before any sidecar work happens")
	assert.Contains(t, rr.Body.String(), "tools[1].name",
		"the 400 body must identify the offending tool index so the frontend can fix it")
}

func TestChatEndpointRequestBodyTooLarge(t *testing.T) {
	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), "ws://127.0.0.1:1", nil, "", 10)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{"messages":[{"role":"user","content":"this body exceeds the 10 byte limit"}]}`))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusRequestEntityTooLarge, rr.Code, "unexpected status code")
}

func TestChatEndpointDialFailure(t *testing.T) {
	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), "ws://127.0.0.1:1", nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err, "failed to marshal request")
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadGateway, rr.Code, "unexpected status code")
}

func TestChatEndpointInitializeError(t *testing.T) {
	agent := &mockACPAgent{initializeErr: errors.New("initialize failed")}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err, "failed to marshal request")
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadGateway, rr.Code, "unexpected status code, body=%q", rr.Body.String())
	require.Contains(t, rr.Body.String(), "Error initializing agent", "expected initialize error message")
}

func TestChatEndpointNewSessionError(t *testing.T) {
	agent := &mockACPAgent{newSessionErr: errors.New("new session failed")}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err, "failed to marshal request")
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadGateway, rr.Code, "unexpected status code, body=%q", rr.Body.String())
	require.Contains(t, rr.Body.String(), "Error creating session", "expected session error message")
}

func TestChatEndpointPromptError(t *testing.T) {
	// Once the SSE response has been committed (Content-Type set, RUN_STARTED
	// emitted), a Prompt failure cannot rewrite the status code — instead the
	// handler must emit a RUN_ERROR event so the AG-UI client can finalise.
	agent := &mockACPAgent{promptErr: errors.New("prompt failed")}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err, "failed to marshal request")
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code,
		"SSE response is already committed by the time Prompt is called, so the handler must signal failure inline")
	events := parseSSEEvents(t, rr.Body.String())
	types := eventTypes(events)
	require.Contains(t, types, "RUN_ERROR")
	for _, e := range events {
		if e["type"] == "RUN_ERROR" {
			require.Contains(t, e["message"], "The agent failed the turn")
			return
		}
	}
}

func TestChatEndpointSessionUpdateStreamedBeforePromptReturns(t *testing.T) {
	// The agent sends a SessionUpdate notification during Prompt, just before
	// returning the response. acp-go-sdk guarantees all notifications are
	// processed before Prompt() returns (via notificationWg.Wait), so the
	// streamed text must appear in the response without any grace period.
	agent := &mockACPAgent{
		promptHook: func(ctx context.Context, asc *acp.AgentSideConnection, _ acp.PromptRequest) {
			_ = asc.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: "sess-test",
				Update:    acp.UpdateAgentMessageText("streamed-via-notification"),
			})
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.Contains(t, rr.Body.String(), "streamed-via-notification",
		"streamed delta must be flushed (inside a TEXT_MESSAGE_CONTENT frame) before Prompt() returns")
}

func TestChatEndpointPromptErrorWriteFailure(t *testing.T) {
	// When the response writer fails after headers have been committed, the
	// handler still completes via failRun → write attempts → silent close.
	// The recorder reports whatever status the underlying writer captured;
	// here, Write sets it to 200 on the first call.
	agent := &mockACPAgent{promptErr: errors.New("prompt failed")}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err, "failed to marshal request")
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	w := &failingFlusherResponseWriter{}

	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.status,
		"Write captures status 200 when the first SSE frame attempt fails; no later WriteHeader override is allowed")
}

func TestChatEndpointWriteFailureCancelsPromptAndEvictsSession(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	sessions := newSessionRegistry(0)
	handler := newChatEndpointWithSessions(zap.NewNop(), newTurnRegistry(), sessions, wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")
	body, err := json.Marshal(ChatRequest{
		ThreadID: "thread-stream",
		RunID:    "run-1",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "stream this turn"}},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body)).WithContext(ctx)
	handler.ServeHTTP(&failingFlusherResponseWriter{}, req)

	assert.Zero(t, sessions.count(), "a failed initial stream write must evict the session")
	require.NotNil(t, agent.capturedCloseRequest(), "the handler must close the session it owned")
	assert.Equal(t, 1, agent.newSessionCalls)
	assert.Zero(t, agent.resumeSessionCalls)
}

func TestChatEndpointWriteFailureOnRunFinishedClosesSession(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	sessions := newSessionRegistry(0)
	var nowCalls int
	sessions.now = func() time.Time {
		nowCalls++
		return time.Now()
	}
	handler := newChatEndpointWithSessions(zap.NewNop(), newTurnRegistry(), sessions, wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")
	body, err := json.Marshal(ChatRequest{
		ThreadID: "thread-finish",
		RunID:    "run-1",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "finish this turn"}},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body)).WithContext(ctx)
	w := &failOnEventResponseWriter{failEvent: "RUN_FINISHED"}
	handler.ServeHTTP(w, req)

	assert.Contains(t, w.body.String(), "RUN_STARTED", "the stream should fail only at the terminal event")
	assert.Zero(t, sessions.count(), "failed terminal delivery must evict the session")
	require.NotNil(t, agent.capturedCloseRequest(), "the handler must close the session it owned")
	assert.Equal(t, 1, agent.newSessionCalls)
	assert.Zero(t, agent.resumeSessionCalls)
	assert.Equal(t, 2, nowCalls, "the initial lookup and insert use the clock, but failed delivery must not touch the mapping")
}

func TestChatEndpointSessionCloseFiresWhenAgentAdvertisesCapability(t *testing.T) {
	// Agent advertises session/close support; the gateway must issue a
	// session/close RPC for the session it created. The defer runs
	// synchronously inside ServeHTTP (LIFO with adapter.Close), so the
	// captured request is observable as soon as ServeHTTP returns.
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			SessionCapabilities: acp.SessionCapabilities{
				Close: &acp.SessionCloseCapabilities{},
			},
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err, "failed to marshal request")
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "unexpected status code, body=%q", rr.Body.String())

	closeReq := agent.capturedCloseRequest()
	require.NotNil(t, closeReq, "expected session/close to be issued when agent advertises the capability")
	require.EqualValues(t, "sess-test", closeReq.SessionId, "session/close session id mismatch")
}

func TestChatEndpointSessionCloseErrorIsSwallowed(t *testing.T) {
	// session/close is best-effort cleanup. If the agent returns an error
	// (or the call would otherwise fail), the handler must NOT surface
	// that to the user — the HTTP response has already been streamed by
	// the time the defer runs. This test exercises the error branch of
	// the cleanup hook and asserts the user-visible response is unchanged.
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			SessionCapabilities: acp.SessionCapabilities{
				Close: &acp.SessionCloseCapabilities{},
			},
		},
		closeSessionErr: errors.New("close failed"),
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err, "failed to marshal request")
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "close failure must not change user-visible status")
	require.NotContains(t, rr.Body.String(), "close failed",
		"close failure must not leak into the response body")

	closeReq := agent.capturedCloseRequest()
	require.NotNil(t, closeReq, "session/close should still have been attempted")
	require.EqualValues(t, "sess-test", closeReq.SessionId, "session/close session id mismatch")
}

func TestChatEndpointSessionCloseSkippedWhenCapabilityAbsent(t *testing.T) {
	// Default agent advertises empty AgentCapabilities, so the gateway
	// MUST NOT issue session/close — older sidecars would return
	// MethodNotFound. This pins down the capability-gate behavior.
	agent := &mockACPAgent{}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	body, err := json.Marshal(newAGUIRequest("hello"))
	require.NoError(t, err, "failed to marshal request")
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "unexpected status code, body=%q", rr.Body.String())
	require.Nil(t, agent.capturedCloseRequest(), "session/close must not fire when agent does not advertise the capability")
}

// postChatFrom sends a chat request to an endpoint built by newEndpoint, with Host
// set to host and the given browser headers, and reports the status code and
// whether the prompt reached the agent.
func postChatFrom(t *testing.T, newEndpoint func(wsURL string) *chatEndpoint, host string, headers map[string]string) (int, bool) {
	t.Helper()
	agent := &mockACPAgent{}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()
	handler := newEndpoint(wsURL)

	reqBody, err := json.Marshal(newAGUIRequest("run `id` with your shell tool"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(reqBody))
	req.Host = host
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	_, _, promptReq := agent.snapshot()
	return rr.Code, promptReq != nil
}

// A cross-origin browser request must not reach the agent; otherwise any web page
// a user visits could drive the agent on their behalf. The first case is what
// fetch(url, {method: "POST", mode: "no-cors", body}) sends from another site: a
// CORS "simple" request, which the browser delivers without a preflight.
func TestChatEndpointRejectsCrossOriginRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{
			name: "cross-site simple request",
			headers: map[string]string{
				"Content-Type":   "text/plain;charset=UTF-8",
				"Origin":         "https://attacker.example",
				"Sec-Fetch-Site": "cross-site",
			},
		},
		{
			// A sibling subdomain is same-site but still another origin.
			name: "same-site request",
			headers: map[string]string{
				"Content-Type":   "text/plain;charset=UTF-8",
				"Origin":         "http://other.gateway.example",
				"Sec-Fetch-Site": "same-site",
			},
		},
		{
			// Over plain HTTP to a host other than localhost, browsers send no
			// Sec-Fetch-Site, so the check compares Origin with Host.
			name: "origin mismatch without sec-fetch-site",
			headers: map[string]string{
				"Content-Type": "text/plain;charset=UTF-8",
				"Origin":       "http://attacker.example",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			code, reached := postChatFrom(t, func(wsURL string) *chatEndpoint {
				return newChatEndpoint(zap.New(core), newTurnRegistry(), wsURL, nil, "", 1<<20)
			}, "gateway.example:16686", tc.headers)

			assert.Equal(t, http.StatusForbidden, code)
			assert.False(t, reached, "a cross-origin request reached the agent")
			rejected := logs.FilterMessage("Rejected cross-origin AI chat request").All()
			require.Len(t, rejected, 1, "the rejection is logged once")
			assert.Equal(t, zap.DebugLevel, rejected[0].Level)
			assert.Equal(t, tc.headers["Origin"], rejected[0].ContextMap()["origin"])
		})
	}
}

// Requests from the Jaeger UI itself are same-origin and must still reach the agent,
// whether the browser signals that with Sec-Fetch-Site or only with a matching Origin.
func TestChatEndpointAllowsSameOriginRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{name: "sec-fetch-site", headers: map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://gateway.example:16686"}},
		{name: "origin only", headers: map[string]string{"Origin": "http://gateway.example:16686"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.headers["Content-Type"] = "application/json"
			code, reached := postChatFrom(t, func(wsURL string) *chatEndpoint {
				return newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
			}, "gateway.example:16686", tc.headers)

			assert.Equal(t, http.StatusOK, code)
			assert.True(t, reached, "a same-origin request must reach the agent")
		})
	}
}

// Origins in the query server's CORS allowed_origins are trusted, so a UI served
// from another origin, or a gateway behind a reverse proxy that rewrites Host,
// keeps working.
func TestChatEndpointAllowsTrustedOrigin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{
			name:    "ui on another origin",
			headers: map[string]string{"Origin": "https://ui.example.com", "Sec-Fetch-Site": "cross-site"},
		},
		{
			// The proxy rewrites Host to the upstream address, so over plain HTTP
			// the public Origin no longer matches it.
			name:    "host rewritten by a reverse proxy",
			headers: map[string]string{"Origin": "http://jaeger.example.com"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.headers["Content-Type"] = "application/json"
			code, reached := postChatFrom(t, func(wsURL string) *chatEndpoint {
				h := NewHandler(HandlerParams{
					Logger:             zap.NewNop(),
					AgentURL:           wsURL,
					MaxRequestBodySize: 1 << 20,
					TrustedOrigins:     []string{"https://ui.example.com", "http://jaeger.example.com"},
				})
				return h.chat
			}, "jaeger-query:16686", tc.headers)

			assert.Equal(t, http.StatusOK, code)
			assert.True(t, reached, "a request from a trusted origin must reach the agent")
		})
	}
}

// The CORS middleware matches origins case-insensitively, so a mixed-case entry in
// allowed_origins must still let the browser's lowercase Origin through, without
// trusting anything else.
func TestChatEndpointTrustsMixedCaseOrigin(t *testing.T) {
	newEndpoint := func(wsURL string) *chatEndpoint {
		h := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
		h.trustOrigins([]string{"HTTPS://UI.Example.com"})
		return h
	}

	code, reached := postChatFrom(t, newEndpoint, "jaeger-query:16686", map[string]string{
		"Origin":         "https://ui.example.com",
		"Sec-Fetch-Site": "cross-site",
	})
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, reached, "the configured origin must reach the agent")

	code, reached = postChatFrom(t, newEndpoint, "jaeger-query:16686", map[string]string{
		"Origin":         "https://attacker.example",
		"Sec-Fetch-Site": "cross-site",
	})
	assert.Equal(t, http.StatusForbidden, code)
	assert.False(t, reached, "an unrelated origin must not reach the agent")
}

// Only exact origins can be trusted. A wildcard, or an entry that is not a bare
// origin, must not widen what the chat endpoint accepts, and the operator is told.
func TestChatEndpointTrustOriginsSkipsInexactEntries(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	newEndpoint := func(wsURL string) *chatEndpoint {
		h := newChatEndpoint(zap.New(core), newTurnRegistry(), wsURL, nil, "", 1<<20)
		h.trustOrigins([]string{"*", "https://*.example.com", "https://ui.example.com/app"})
		return h
	}

	for _, origin := range []string{"https://attacker.example", "https://ui.example.com"} {
		code, reached := postChatFrom(t, newEndpoint, "jaeger-query:16686", map[string]string{
			"Origin":         origin,
			"Sec-Fetch-Site": "cross-site",
		})
		assert.Equal(t, http.StatusForbidden, code, "origin %s", origin)
		assert.False(t, reached, "origin %s reached the agent", origin)
	}

	assert.Equal(t, 4, logs.FilterMessage("Wildcard CORS origin is not trusted by the AI chat endpoint").Len(),
		"each wildcard entry is reported, once per endpoint built")
	assert.Equal(t, 2, logs.FilterMessage("CORS origin is not trusted by the AI chat endpoint").Len(),
		"each entry that is not a bare origin is reported, once per endpoint built")
}

func TestChatEndpointMultiTurnSessionReuse(t *testing.T) {
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			SessionCapabilities: acp.SessionCapabilities{
				Resume: &acp.SessionResumeCapabilities{},
				Close:  &acp.SessionCloseCapabilities{},
			},
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	callerCtx := callerContext("alice")

	// Turn 1
	body1, err := json.Marshal(ChatRequest{
		ThreadID: "thread-abc",
		RunID:    "run-1",
		Messages: []aguitypes.Message{
			{Role: aguitypes.RoleUser, Content: "turn 1 question"},
		},
	})
	require.NoError(t, err)

	req1 := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body1)).WithContext(callerCtx)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)

	require.Equal(t, http.StatusOK, rr1.Code)
	assert.Equal(t, 1, agent.newSessionCalls, "turn 1 must create a new session")
	assert.Equal(t, 0, agent.resumeSessionCalls, "turn 1 must not call resume")
	require.NotNil(t, agent.promptReq)
	require.Len(t, agent.promptReq.Prompt, 1)
	assert.Equal(t, acp.TextBlock("turn 1 question"), agent.promptReq.Prompt[0])
	assert.Nil(t, agent.capturedCloseRequest(), "session should stay open for subsequent turns on thread")

	// Turn 2
	body2, err := json.Marshal(ChatRequest{
		ThreadID: "thread-abc",
		RunID:    "run-2",
		Messages: []aguitypes.Message{
			{Role: aguitypes.RoleUser, Content: "turn 1 question"},
			{Role: aguitypes.RoleAssistant, Content: "turn 1 reply"},
			{Role: aguitypes.RoleUser, Content: "turn 2 follow-up"},
		},
	})
	require.NoError(t, err)

	req2 := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body2)).WithContext(callerCtx)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)

	require.Equal(t, http.StatusOK, rr2.Code)
	assert.Equal(t, 1, agent.newSessionCalls, "turn 2 must not create another new session")
	assert.Equal(t, 1, agent.resumeSessionCalls, "turn 2 must resume the existing session")
	require.NotNil(t, agent.capturedResumeRequest())
	assert.Equal(t, acp.SessionId("sess-test"), agent.capturedResumeRequest().SessionId)
	require.NotNil(t, agent.promptReq)
	require.Len(t, agent.promptReq.Prompt, 1, "resumed session prompt must only carry latest user message, not duplicate replay")
	assert.Equal(t, acp.TextBlock("turn 2 follow-up"), agent.promptReq.Prompt[0])
	assert.Nil(t, agent.capturedCloseRequest(), "session should remain open across turns")
}

func TestChatEndpointMultiTurnReplayFallbackWithoutResumeCapability(t *testing.T) {
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			SessionCapabilities: acp.SessionCapabilities{
				Close: &acp.SessionCloseCapabilities{},
			},
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	callerCtx := callerContext("alice")

	// Turn 1
	body1, err := json.Marshal(ChatRequest{
		ThreadID: "thread-xyz",
		RunID:    "run-1",
		Messages: []aguitypes.Message{
			{Role: aguitypes.RoleUser, Content: "turn 1 question"},
		},
	})
	require.NoError(t, err)

	req1 := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body1)).WithContext(callerCtx)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)
	require.Equal(t, http.StatusOK, rr1.Code)
	assert.Equal(t, 1, agent.newSessionCalls)

	// Turn 2
	body2, err := json.Marshal(ChatRequest{
		ThreadID: "thread-xyz",
		RunID:    "run-2",
		Messages: []aguitypes.Message{
			{Role: aguitypes.RoleUser, Content: "turn 1 question"},
			{Role: aguitypes.RoleAssistant, Content: "turn 1 answer"},
			{Role: aguitypes.RoleUser, Content: "turn 2 question"},
		},
	})
	require.NoError(t, err)

	req2 := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body2)).WithContext(callerCtx)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)
	require.Equal(t, http.StatusOK, rr2.Code)
	assert.Equal(t, 2, agent.newSessionCalls, "without resume capability, each turn creates new session")
	assert.Equal(t, 0, agent.resumeSessionCalls)

	require.NotNil(t, agent.promptReq)
	require.Len(t, agent.promptReq.Prompt, 3, "replay fallback must prepend previous turns into prompt blocks")
	assert.Equal(t, acp.TextBlock("[User]:\nturn 1 question"), agent.promptReq.Prompt[0])
	assert.Equal(t, acp.TextBlock("[Assistant]:\nturn 1 answer"), agent.promptReq.Prompt[1])
	assert.Equal(t, acp.TextBlock("turn 2 question"), agent.promptReq.Prompt[2])
}

func TestChatEndpointMultiTurnResumeFailureFallsBackToNewSessionWithReplay(t *testing.T) {
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			SessionCapabilities: acp.SessionCapabilities{
				Resume: &acp.SessionResumeCapabilities{},
				Close:  &acp.SessionCloseCapabilities{},
			},
		},
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	callerCtx := callerContext("alice")

	// Turn 1
	body1, err := json.Marshal(ChatRequest{
		ThreadID: "thread-fail",
		RunID:    "run-1",
		Messages: []aguitypes.Message{
			{Role: aguitypes.RoleUser, Content: "first turn"},
		},
	})
	require.NoError(t, err)

	req1 := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body1)).WithContext(callerCtx)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)
	require.Equal(t, http.StatusOK, rr1.Code)
	assert.Equal(t, 1, agent.newSessionCalls)

	// Make resume fail for Turn 2
	agent.resumeSessionErr = errors.New("session expired on agent backend")

	body2, err := json.Marshal(ChatRequest{
		ThreadID: "thread-fail",
		RunID:    "run-2",
		Messages: []aguitypes.Message{
			{Role: aguitypes.RoleUser, Content: "first turn"},
			{Role: aguitypes.RoleAssistant, Content: "first reply"},
			{Role: aguitypes.RoleUser, Content: "second turn"},
		},
	})
	require.NoError(t, err)

	req2 := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body2)).WithContext(callerCtx)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)
	require.Equal(t, http.StatusOK, rr2.Code)

	assert.Equal(t, 1, agent.resumeSessionCalls, "resume was attempted")
	assert.Equal(t, 2, agent.newSessionCalls, "fell back to new session when resume failed")
	require.NotNil(t, agent.promptReq)
	require.Len(t, agent.promptReq.Prompt, 3, "fallback must include replay history")

	// The replacement session takes the thread's mapping over; the dead one does
	// not linger beside it.
	assert.Equal(t, 1, handler.sessions.count())
	sid, ok := handler.sessions.get(sessionIdentityForTest(callerCtx, t, handler.tenantScopeRequired), "thread-fail")
	require.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-test"), sid)
	assert.Equal(t, acp.TextBlock("[User]:\nfirst turn"), agent.promptReq.Prompt[0])
	assert.Equal(t, acp.TextBlock("[Assistant]:\nfirst reply"), agent.promptReq.Prompt[1])
	assert.Equal(t, acp.TextBlock("second turn"), agent.promptReq.Prompt[2])
}

func TestNewChatEndpointWithSessionsDefaultsNilRegistry(t *testing.T) {
	// Wiring paths that do not care about multi-turn reuse may pass a nil
	// registry; the constructor must substitute a usable default rather than
	// panic on the first sessions.get call in ServeHTTP.
	h := newChatEndpointWithSessions(zap.NewNop(), newTurnRegistry(), nil, "ws://127.0.0.1:0", nil, "", 1<<20)
	require.NotNil(t, h.sessions, "a nil session registry must be replaced with a default")
}

func TestChatEndpointInvalidatesSessionWhenResumeUnavailable(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")
	postTurn := func(runID string, messages []aguitypes.Message) *httptest.ResponseRecorder {
		body, err := json.Marshal(ChatRequest{ThreadID: "thread-capability", RunID: runID, Messages: messages})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body)).WithContext(ctx)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	require.Equal(t, http.StatusOK, postTurn("run-1", []aguitypes.Message{
		{Role: aguitypes.RoleUser, Content: "first"},
	}).Code)
	require.Equal(t, 1, handler.sessions.count(), "a resumable first turn should store its mapping")

	agent.mu.Lock()
	agent.agentCapabilities.SessionCapabilities.Resume = nil
	agent.mu.Unlock()
	require.Equal(t, http.StatusOK, postTurn("run-2", []aguitypes.Message{
		{Role: aguitypes.RoleUser, Content: "first"},
		{Role: aguitypes.RoleAssistant, Content: "answer 1"},
		{Role: aguitypes.RoleUser, Content: "middle"},
	}).Code)
	assert.Equal(t, 0, agent.resumeSessionCalls, "a connection without resume must not try the stored session")
	assert.Equal(t, 2, agent.newSessionCalls, "the middle turn must start a fresh session")
	assert.Zero(t, handler.sessions.count(), "a non-resumable fallback must invalidate the old mapping")

	agent.mu.Lock()
	agent.agentCapabilities.SessionCapabilities.Resume = &acp.SessionResumeCapabilities{}
	agent.mu.Unlock()
	require.Equal(t, http.StatusOK, postTurn("run-3", []aguitypes.Message{
		{Role: aguitypes.RoleUser, Content: "first"},
		{Role: aguitypes.RoleAssistant, Content: "answer 1"},
		{Role: aguitypes.RoleUser, Content: "middle"},
		{Role: aguitypes.RoleAssistant, Content: "answer 2"},
		{Role: aguitypes.RoleUser, Content: "last"},
	}).Code)
	assert.Equal(t, 0, agent.resumeSessionCalls, "the third turn must not resume the stale first session")
	assert.Equal(t, 3, agent.newSessionCalls, "a later resumable connection must start fresh with replay")
	assert.Equal(t, 1, handler.sessions.count())
	require.NotNil(t, agent.promptReq)
	require.Len(t, agent.promptReq.Prompt, 5)
	assert.Equal(t, acp.TextBlock("[User]:\nfirst"), agent.promptReq.Prompt[0])
	assert.Equal(t, acp.TextBlock("[Assistant]:\nanswer 1"), agent.promptReq.Prompt[1])
	assert.Equal(t, acp.TextBlock("[User]:\nmiddle"), agent.promptReq.Prompt[2])
	assert.Equal(t, acp.TextBlock("[Assistant]:\nanswer 2"), agent.promptReq.Prompt[3])
	assert.Equal(t, acp.TextBlock("last"), agent.promptReq.Prompt[4])
}

func TestChatEndpointMultiTurnPromptFailureEvictsSession(t *testing.T) {
	// When the agent fails a turn on a thread with a registered session, the
	// gateway must evict the mapping. Keeping it would pin every later turn on
	// the thread to a session the agent may already have torn down, turning a
	// recoverable failure into a permanent one.
	agent := &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			SessionCapabilities: acp.SessionCapabilities{
				Resume: &acp.SessionResumeCapabilities{},
			},
		},
		promptErr: errors.New("prompt failed"),
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	sessions := newSessionRegistry(0)
	callerCtx := callerContext("alice")
	sessions.set(sessionIdentityForTest(callerCtx, t, false), "thread-abc", "sess-stale")
	handler := newChatEndpointWithSessions(zap.NewNop(), newTurnRegistry(), sessions, wsURL, nil, "", 1<<20)
	handler.sessionReuse = true

	body, err := json.Marshal(ChatRequest{
		ThreadID: "thread-abc",
		RunID:    "run-1",
		Messages: []aguitypes.Message{
			{Role: aguitypes.RoleUser, Content: "is the agent still there?"},
		},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body)).WithContext(callerCtx)
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 1, agent.resumeSessionCalls, "the registered session must be resumed before prompting")
	assert.Equal(t, 0, agent.newSessionCalls, "a successfully resumed session must not be recreated")
	assert.Equal(t, 0, sessions.count(), "a failed turn must evict the thread's session from the registry")
	if _, ok := sessions.get(sessionIdentityForTest(callerCtx, t, false), "thread-abc"); ok {
		t.Fatal("thread-abc must no longer map to the failed session")
	}
	require.Contains(t, eventTypes(parseSSEEvents(t, rr.Body.String())), "RUN_ERROR")
}

// callerContext presents a chat request as a caller named by a header_forwarding
// capture, which is the only source the gateway derives a principal from.
func callerContext(user string) context.Context {
	return headerforwarding.ContextWithCaptured(context.Background(), []headerforwarding.CapturedHeader{
		{Header: &headerforwarding.ForwardedHeader{HTTPName: "X-User"}, Values: []string{user}},
	})
}

func sessionIdentityForTest(ctx context.Context, t *testing.T, tenantRequired bool) string {
	t.Helper()
	identity, ok := sessionIdentity(ctx, callerIdentity(ctx), tenantRequired)
	require.True(t, ok, "test context must provide a session identity")
	return identity
}

// postChatWithContext sends one chat turn on the given context, so a test can
// present a different authenticated caller on each request.
func postChatWithContext(ctx context.Context, t *testing.T, handler *chatEndpoint, threadID, runID, prompt string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(ChatRequest{
		ThreadID: threadID,
		RunID:    runID,
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: prompt}},
	})
	require.NoError(t, err)
	return postChatBodyWithContext(ctx, handler, body)
}

func postChatBodyWithContext(ctx context.Context, handler *chatEndpoint, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body)).WithContext(ctx)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func resumeCapableAgent() *mockACPAgent {
	return &mockACPAgent{
		agentCapabilities: acp.AgentCapabilities{
			SessionCapabilities: acp.SessionCapabilities{
				Resume: &acp.SessionResumeCapabilities{},
				Close:  &acp.SessionCloseCapabilities{},
			},
		},
	}
}

// A thread id is client-supplied, so two callers can present the same one. The
// second must not land in the first caller's conversation.
func TestChatEndpointScopesSessionReuseToCaller(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true

	alice := callerContext("alice")
	bob := callerContext("bob")

	require.Equal(t, http.StatusOK, postChatWithContext(alice, t, handler, "thread-shared", "run-1", "alice turn 1").Code)
	require.Equal(t, http.StatusOK, postChatWithContext(bob, t, handler, "thread-shared", "run-2", "bob turn 1").Code)

	assert.Equal(t, 2, agent.newSessionCalls, "another caller must not resume this thread's session")
	assert.Equal(t, 0, agent.resumeSessionCalls, "another caller must not resume this thread's session")

	// The original caller still gets its own warm session back.
	require.Equal(t, http.StatusOK, postChatWithContext(alice, t, handler, "thread-shared", "run-3", "alice turn 2").Code)
	assert.Equal(t, 2, agent.newSessionCalls)
	assert.Equal(t, 1, agent.resumeSessionCalls, "the same caller resumes its own thread")
}

// Two turns of one conversation must not drive the same ACP session at once:
// the second resume can replace the MCP configuration the first is using, and
// two concurrent initialisations can orphan a session.
func TestChatEndpointSerialisesTurnsOnOneThread(t *testing.T) {
	agent := resumeCapableAgent()
	// Hold the first prompt open until the test releases it. A sleep only gives
	// the second turn a window to slip in; this makes the window the whole test
	// and fails as soon as a second prompt enters.
	firstPromptEntered := make(chan struct{})
	releaseFirstPrompt := make(chan struct{})
	var enteredOnce sync.Once
	agent.promptGate = func() {
		enteredOnce.Do(func() { close(firstPromptEntered) })
		<-releaseFirstPrompt
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")

	bodies := make([][]byte, 2)
	for i := range bodies {
		body, err := json.Marshal(ChatRequest{
			ThreadID: "thread-serial",
			RunID:    fmt.Sprintf("run-%d", i+1),
			Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "turn"}},
		})
		require.NoError(t, err)
		bodies[i] = body
	}

	var wg sync.WaitGroup
	var releaseOnce sync.Once
	releasePrompts := func() { releaseOnce.Do(func() { close(releaseFirstPrompt) }) }
	// Release the held prompt and join the turns on every exit, so a failed
	// assertion cannot leave the mock blocked or the requests queued.
	t.Cleanup(func() {
		releasePrompts()
		wg.Wait()
	})
	codes := make([]int, len(bodies))
	for i, body := range bodies {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body)).WithContext(ctx)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			codes[i] = rr.Code
		})
	}

	select {
	case <-firstPromptEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the first turn never reached the agent")
	}
	// The first prompt is held open, so the second turn can only be waiting on
	// the conversation lock. Wait for it to join the lock rather than for a fixed
	// window: with the lock removed the second turn never queues, so this fails
	// instead of quietly running after the first one finishes.
	deadline := time.Now().Add(2 * time.Second)
	for {
		held := 0
		handler.sessions.mu.RLock()
		for _, lock := range handler.sessions.locks {
			held += lock.refs
		}
		handler.sessions.mu.RUnlock()
		if held == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the second turn never queued on the conversation lock, %d turns held", held)
		}
		time.Sleep(time.Millisecond)
	}
	assert.Equal(t, 1, agent.peakConcurrentPrompts(), "turns on one thread must not overlap")

	releasePrompts()
	wg.Wait()

	for i, code := range codes {
		assert.Equal(t, http.StatusOK, code, "turn %d", i)
	}
	assert.Equal(t, 1, agent.peakConcurrentPrompts(), "turns on one thread must not overlap")
}

// A conversation already holding its maximum turns answers 503 instead of
// queueing another request behind the running turn.
func TestChatEndpointRefusesTurnWhenConversationQueueIsFull(t *testing.T) {
	agent := resumeCapableAgent()
	firstPromptEntered := make(chan struct{})
	releaseFirstPrompt := make(chan struct{})
	var enteredOnce sync.Once
	agent.promptGate = func() {
		enteredOnce.Do(func() { close(firstPromptEntered) })
		<-releaseFirstPrompt
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")

	var wg sync.WaitGroup
	var releaseOnce sync.Once
	releasePrompts := func() { releaseOnce.Do(func() { close(releaseFirstPrompt) }) }
	// Release the held prompt and join the turns whatever happens, so a failed
	// assertion cannot leave them blocked.
	t.Cleanup(func() {
		releasePrompts()
		wg.Wait()
	})
	codes := make([]int, maxTurnsPerConversation)
	for i := range maxTurnsPerConversation {
		body, err := json.Marshal(ChatRequest{
			ThreadID: "thread-full",
			RunID:    fmt.Sprintf("run-%d", i+1),
			Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "turn"}},
		})
		require.NoError(t, err)
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", bytes.NewReader(body)).WithContext(ctx)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			codes[i] = rr.Code
		})
	}

	select {
	case <-firstPromptEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the first turn never reached the agent")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		held := 0
		handler.sessions.mu.RLock()
		for _, lock := range handler.sessions.locks {
			held += lock.refs
		}
		handler.sessions.mu.RUnlock()
		if held == maxTurnsPerConversation {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the conversation held %d turns, want %d", held, maxTurnsPerConversation)
		}
		time.Sleep(time.Millisecond)
	}

	extraCtx, cancelExtra := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancelExtra()
	require.Equal(t, http.StatusServiceUnavailable, postChatWithContext(extraCtx, t, handler, "thread-full", "run-extra", "turn").Code,
		"a conversation at its limit must answer 503 rather than queue the request")

	releasePrompts()
	wg.Wait()

	for i, code := range codes {
		assert.Equal(t, http.StatusOK, code, "turn %d", i)
	}
}

// When a turn fails while it still owns the thread's session, it closes that
// session: this is the only point that holds both the mapping and the
// connection the session lives on.
func TestChatEndpointClosesOwnedSessionWhenPromptFails(t *testing.T) {
	agent := resumeCapableAgent()
	agent.promptErr = errors.New("prompt failed")
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	sessions := newSessionRegistry(0)
	handler := newChatEndpointWithSessions(zap.NewNop(), newTurnRegistry(), sessions, wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")

	rr := postChatWithContext(ctx, t, handler, "thread-close", "run-1", "hello")
	require.Equal(t, http.StatusOK, rr.Code)

	closed := agent.capturedCloseRequest()
	require.NotNil(t, closed, "the failed turn must close the session it owned")
	assert.Equal(t, acp.SessionId("sess-test"), closed.SessionId)
	assert.Equal(t, 0, sessions.count())
}

// A failed turn must leave another caller's session untouched: it only closes
// the session it created and owned.
func TestChatEndpointPromptFailureLeavesForeignSessionUntouched(t *testing.T) {
	agent := resumeCapableAgent()
	agent.promptErr = errors.New("prompt failed")
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	sessions := newSessionRegistry(0)
	bobCtx := callerContext("bob")
	sessions.set(sessionIdentityForTest(bobCtx, t, false), "thread-shared", acp.SessionId("sess-b"))
	handler := newChatEndpointWithSessions(zap.NewNop(), newTurnRegistry(), sessions, wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")

	rr := postChatWithContext(ctx, t, handler, "thread-shared", "run-1", "hello")
	require.Equal(t, http.StatusOK, rr.Code)

	closed := agent.capturedCloseRequest()
	require.NotNil(t, closed)
	assert.Equal(t, acp.SessionId("sess-test"), closed.SessionId,
		"only the session this turn created may be closed, never the other caller's")

	sid, ok := sessions.get(sessionIdentityForTest(bobCtx, t, false), "thread-shared")
	assert.True(t, ok, "the other caller's mapping must survive")
	assert.Equal(t, acp.SessionId("sess-b"), sid)
}

// A turn that runs longer than the idle TTL must keep its conversation's
// session: the sweep skips a conversation with a turn in flight, and the
// success touch refreshes it when the turn ends.
func TestChatEndpointKeepsSessionOfALongRunningTurn(t *testing.T) {
	agent := resumeCapableAgent()
	sessions := newSessionRegistry(time.Minute)
	clock := newFakeClock()
	sessions.now = clock.now
	sessions.lastSweep = clock.now()

	agent.promptGate = func() {
		// The turn outlives the TTL and another conversation arrives, so its
		// traffic runs a sweep while this turn is still in flight.
		clock.advance(2 * time.Minute)
		sessions.set("", "other-thread", acp.SessionId("sess-other"))
	}

	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpointWithSessions(zap.NewNop(), newTurnRegistry(), sessions, wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")
	rr := postChatWithContext(ctx, t, handler, "long-thread", "run-1", "hello")
	require.Equal(t, http.StatusOK, rr.Code)

	sid, ok := sessions.get(sessionIdentityForTest(ctx, t, false), "long-thread")
	require.True(t, ok, "a turn that outlives the TTL must keep its conversation's mapping")
	assert.Equal(t, acp.SessionId("sess-test"), sid)
}

// Reuse is off unless the operator turns it on, even for an identified caller.
func TestChatEndpointScopesSessionReuseToTenant(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	handler.tenantScopeRequired = true
	aliceTenantA := tenancy.WithTenant(callerContext("alice"), "tenant-a")
	aliceTenantB := tenancy.WithTenant(callerContext("alice"), "tenant-b")

	require.Equal(t, http.StatusOK, postChatWithContext(aliceTenantA, t, handler, "thread-shared", "run-a1", "first tenant turn").Code)
	require.Equal(t, http.StatusOK, postChatWithContext(aliceTenantA, t, handler, "thread-shared", "run-a2", "same tenant turn").Code)
	require.Equal(t, http.StatusOK, postChatWithContext(aliceTenantB, t, handler, "thread-shared", "run-b1", "other tenant turn").Code)

	assert.Equal(t, 2, agent.newSessionCalls, "a tenant change must start a fresh session")
	assert.Equal(t, 1, agent.resumeSessionCalls, "only the same caller and tenant may resume")
	assert.Equal(t, 2, handler.sessions.count(), "each tenant keeps a separately scoped mapping")
}

func TestChatEndpointDoesNotReuseWhenTenantScopeIsMissing(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	handler.tenantScopeRequired = true
	ctx := callerContext("alice")

	require.Equal(t, http.StatusOK, postChatWithContext(ctx, t, handler, "thread-unscoped", "run-1", "turn 1").Code)
	require.Equal(t, http.StatusOK, postChatWithContext(ctx, t, handler, "thread-unscoped", "run-2", "turn 2").Code)

	assert.Equal(t, 2, agent.newSessionCalls, "an unidentified tenant scope must fall back to fresh sessions")
	assert.Equal(t, 0, agent.resumeSessionCalls)
	assert.Equal(t, 0, handler.sessions.count(), "an unknown tenant scope must not be stored")
}

func TestChatEndpointDoesNotReuseWhenDisabled(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	ctx := callerContext("alice")

	require.Equal(t, http.StatusOK, postChatWithContext(ctx, t, handler, "thread-off", "run-1", "turn 1").Code)
	require.Equal(t, http.StatusOK, postChatWithContext(ctx, t, handler, "thread-off", "run-2", "turn 2").Code)

	assert.Equal(t, 2, agent.newSessionCalls, "reuse must stay off unless configured")
	assert.Equal(t, 0, agent.resumeSessionCalls)
	require.NotNil(t, agent.capturedCloseRequest(), "a turn that keeps no session closes the one it made")
	assert.Equal(t, 0, handler.sessions.count())
}

// Reuse is configured but the caller is unidentified, so there is no conversation
// to scope a session to: fresh session with replay, every turn.
func TestChatEndpointDoesNotReuseWithoutIdentity(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true

	require.Equal(t, http.StatusOK, postChatWithContext(context.Background(), t, handler, "thread-anon", "run-1", "turn 1").Code)
	require.Equal(t, http.StatusOK, postChatWithContext(context.Background(), t, handler, "thread-anon", "run-2", "turn 2").Code)

	assert.Equal(t, 2, agent.newSessionCalls, "an unidentified caller must not reuse a session")
	assert.Equal(t, 0, agent.resumeSessionCalls)
	assert.Equal(t, 0, handler.sessions.count())
}

// ai.auth admits a request without naming who sent it, so it cannot enable reuse
// on its own even when the operator asked for reuse.
func TestChatEndpointDoesNotReuseWithAuthOnly(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	passthrough := func(next http.Handler) http.Handler { return next }
	h := NewHandler(HandlerParams{
		Logger:             zap.NewNop(),
		AgentURL:           wsURL,
		MaxRequestBodySize: 1 << 20,
		AuthMiddleware:     passthrough,
		SessionReuse:       true,
	})
	handler := h.chat

	// A caller holding a valid credential, as ai.auth would have admitted.
	ctx := bearertoken.ContextWithBearerToken(context.Background(), "service-token")

	require.Equal(t, http.StatusOK, postChatWithContext(ctx, t, handler, "thread-auth", "run-1", "turn 1").Code)
	require.Equal(t, http.StatusOK, postChatWithContext(ctx, t, handler, "thread-auth", "run-2", "turn 2").Code)

	assert.Equal(t, 2, agent.newSessionCalls, "ai.auth alone must not enable reuse")
	assert.Equal(t, 0, agent.resumeSessionCalls)
}

// The conversation lock is per conversation: two different threads must not wait
// on each other.
func TestChatEndpointDifferentThreadsRunInParallel(t *testing.T) {
	agent := resumeCapableAgent()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	agent.promptGate = func() {
		first := false
		once.Do(func() { first = true })
		if first {
			close(started)
			<-release
		}
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")

	slowBody, err := json.Marshal(ChatRequest{
		ThreadID: "thread-a",
		RunID:    "run-a",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "slow turn"}},
	})
	require.NoError(t, err)
	otherBody, err := json.Marshal(ChatRequest{
		ThreadID: "thread-b",
		RunID:    "run-b",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "other thread"}},
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	first := make(chan int, 1)
	wg.Go(func() {
		first <- postChatBodyWithContext(ctx, handler, slowBody).Code
	})
	<-started

	second := make(chan int, 1)
	go func() {
		second <- postChatBodyWithContext(ctx, handler, otherBody).Code
	}()
	select {
	case code := <-second:
		assert.Equal(t, http.StatusOK, code, "a turn on another thread must not wait for the first")
	case <-time.After(5 * time.Second):
		t.Fatal("a turn on another thread waited for the first conversation")
	}

	close(release)
	wg.Wait()
	assert.Equal(t, http.StatusOK, <-first)
}

// A request cancelled before it queues must not start a sidecar turn.
func TestChatEndpointCancelledWaiterReturnsBeforeHolderFinishes(t *testing.T) {
	agent := resumeCapableAgent()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	agent.promptGate = func() {
		first := false
		once.Do(func() { first = true })
		if first {
			close(started)
			<-release
		}
	}
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx := callerContext("alice")
	firstBody, err := json.Marshal(ChatRequest{
		ThreadID: "thread-c",
		RunID:    "run-1",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "first"}},
	})
	require.NoError(t, err)
	secondBody, err := json.Marshal(ChatRequest{
		ThreadID: "thread-c",
		RunID:    "run-2",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "second"}},
	})
	require.NoError(t, err)
	var wg sync.WaitGroup
	firstResponse := make(chan *httptest.ResponseRecorder, 1)
	wg.Go(func() {
		firstResponse <- postChatBodyWithContext(ctx, handler, firstBody)
	})
	<-started

	cancelledCtx, cancel := context.WithCancel(ctx)
	waiterResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		waiterResponse <- postChatBodyWithContext(cancelledCtx, handler, secondBody)
	}()
	identity := sessionIdentityForTest(ctx, t, false)
	key := sessionKey{caller: identity, threadID: "thread-c"}
	deadline := time.Now().Add(2 * time.Second)
	for {
		handler.sessions.mu.RLock()
		lock := handler.sessions.locks[key]
		refs := 0
		if lock != nil {
			refs = lock.refs
		}
		handler.sessions.mu.RUnlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			close(release)
			t.Fatal("request did not queue behind the active conversation turn")
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	select {
	case rr := <-waiterResponse:
		assert.Empty(t, rr.Body.String(), "a cancelled waiter must return before writing a response")
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter remained blocked on the active turn")
	}
	agent.mu.Lock()
	newSessions := agent.newSessionCalls
	peakPrompts := agent.peakPrompts
	agent.mu.Unlock()
	assert.Equal(t, 1, newSessions, "the cancelled waiter must not start ACP work")
	assert.Equal(t, 1, peakPrompts, "the cancelled waiter must not overlap the active prompt")

	handler.sessions.mu.RLock()
	lock := handler.sessions.locks[key]
	refs := 0
	if lock != nil {
		refs = lock.refs
	}
	handler.sessions.mu.RUnlock()
	assert.Equal(t, 1, refs, "cancellation must drop only the waiter's lock reference")

	close(release)
	wg.Wait()
	assert.Equal(t, http.StatusOK, (<-firstResponse).Code)
	handler.sessions.mu.RLock()
	locks := len(handler.sessions.locks)
	handler.sessions.mu.RUnlock()
	assert.Zero(t, locks, "the completed holder must leave no lock entry")
}

func TestChatEndpointAlreadyCancelledRequestDoesNotStartTurn(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	handler := newChatEndpoint(zap.NewNop(), newTurnRegistry(), wsURL, nil, "", 1<<20)
	handler.sessionReuse = true
	ctx, cancel := context.WithCancel(callerContext("alice"))
	cancel()
	rr := postChatWithContext(ctx, t, handler, "thread-c", "run-1", "already cancelled")
	assert.Empty(t, rr.Body.String(), "an already-cancelled request must return without starting a response")
	agent.mu.Lock()
	newSessions := agent.newSessionCalls
	resumes := agent.resumeSessionCalls
	agent.mu.Unlock()
	assert.Zero(t, newSessions, "an already-cancelled waiter must not start ACP work")
	assert.Zero(t, resumes)
	handler.sessions.mu.RLock()
	locks := len(handler.sessions.locks)
	handler.sessions.mu.RUnlock()
	assert.Zero(t, locks, "an already-cancelled waiter must leave no lock entry")
}
