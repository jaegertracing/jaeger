// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.uber.org/zap/zaptest"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	depsmocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

func TestRegisterDisablesSessionReuseWhenEnabledTenantContextIsMissing(t *testing.T) {
	agent := resumeCapableAgent()
	wsURL, cleanup := startMockACPWebSocketServer(t, agent)
	defer cleanup()

	telset := telemetry.NoopSettings()
	querySvc := querysvc.NewQueryService(&tracestoremocks.Reader{}, &depsmocks.Reader{}, querysvc.QueryServiceOptions{})
	cfg := validConfig()
	cfg.AgentURL = wsURL
	cfg.SessionReuse = true
	r := http.NewServeMux()
	closer, err := Register(context.Background(), r, RegisterParams{
		Config:       &cfg,
		QueryService: querySvc,
		Tenancy:      tenancy.NewManager(&tenancy.Options{Enabled: true}),
		Telemetry:    telset,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })

	ctx := headerforwarding.ContextWithCaptured(context.Background(), []headerforwarding.CapturedHeader{
		{Header: &headerforwarding.ForwardedHeader{HTTPName: "X-User"}, Values: []string{"alice"}},
	})
	for i, runID := range []string{"run-1", "run-2"} {
		body, marshalErr := json.Marshal(ChatRequest{
			ThreadID: "thread-1",
			RunID:    runID,
			Messages: []aguitypes.Message{{Role: aguitypes.RoleUser, Content: "turn"}},
		})
		require.NoError(t, marshalErr)
		req := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(string(body))).WithContext(ctx)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, "turn %d", i+1)
	}

	agent.mu.Lock()
	newSessions := agent.newSessionCalls
	resumes := agent.resumeSessionCalls
	agent.mu.Unlock()
	require.Equal(t, 2, newSessions, "enabled tenancy with missing validated scope must use fresh sessions")
	require.Zero(t, resumes)
}

func TestRegister(t *testing.T) {
	telset := telemetry.NoopSettings()
	telset.Logger = zaptest.NewLogger(t)
	traceReader := &tracestoremocks.Reader{}
	querySvc := querysvc.NewQueryService(traceReader, &depsmocks.Reader{}, querysvc.QueryServiceOptions{})

	register := func(t *testing.T, cfg Config) (*http.ServeMux, io.Closer) {
		r := http.NewServeMux()
		closer, err := Register(context.Background(), r, RegisterParams{
			Config:       &cfg,
			QueryService: querySvc,
			Tenancy:      tenancy.NewManager(&tenancy.Options{}),
			Telemetry:    telset,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		return r, closer
	}
	status := func(r *http.ServeMux, method, path string) int {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(method, path, strings.NewReader(`{}`)))
		return rr.Code
	}

	t.Run("invalid config mounts nothing", func(t *testing.T) {
		r, _ := register(t, Config{})
		require.Equal(t, http.StatusNotFound, status(r, http.MethodPost, "/api/ai/chat"))
		require.Equal(t, http.StatusNotFound, status(r, http.MethodGet, "/api/ai/mcp/"))
	})

	t.Run("mcp without agent_url mounts the shared endpoint only", func(t *testing.T) {
		cfg := validConfig()
		cfg.AgentURL = ""
		cfg.MCP = configoptional.Some(MCPConfig{})
		r, _ := register(t, cfg)
		// The MCP transport judges the probe itself; anything but 404 proves the mount.
		require.NotEqual(t, http.StatusNotFound, status(r, http.MethodGet, "/api/ai/mcp/"))
		require.Equal(t, http.StatusNotFound, status(r, http.MethodPost, "/api/ai/chat"))
	})

	t.Run("agent_url and mcp mount both surfaces", func(t *testing.T) {
		cfg := validConfig()
		cfg.MCP = configoptional.Some(MCPConfig{})
		r, _ := register(t, cfg)
		require.NotEqual(t, http.StatusNotFound, status(r, http.MethodGet, "/api/ai/mcp/"))
		require.Equal(t, http.StatusBadRequest, status(r, http.MethodPost, "/api/ai/chat"))
	})

	t.Run("base path with a trailing slash yields no double slash in the mount", func(t *testing.T) {
		cfg := validConfig()
		cfg.AgentURL = ""
		cfg.MCP = configoptional.Some(MCPConfig{})
		r := http.NewServeMux()
		closer, err := Register(context.Background(), r, RegisterParams{
			Config:       &cfg,
			BasePath:     "/jaeger/",
			QueryService: querySvc,
			Tenancy:      tenancy.NewManager(&tenancy.Options{}),
			Telemetry:    telset,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		require.NotEqual(t, http.StatusNotFound, status(r, http.MethodGet, "/jaeger/api/ai/mcp/"))
	})

	t.Run("operator tunables reach the MCP endpoint", func(t *testing.T) {
		// The bug behind #8926 was a tunable that never reached the server, so
		// exercise the mount rather than applyTo alone: a non-default server_name
		// has to come back in the initialize result. Deleting
		// mcp.applyTo(&mcpParams) in Register must fail this test.
		cfg := validConfig()
		cfg.AgentURL = ""
		cfg.MCP = configoptional.Some(MCPConfig{ServerName: "custom"})
		r, _ := register(t, cfg)

		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
		req := httptest.NewRequest(http.MethodPost, "/api/ai/mcp/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		require.Contains(t, rr.Body.String(), `"name":"custom"`,
			"the initialize result must advertise the configured server_name")
	})

	t.Run("unreadable skills dir fails registration", func(t *testing.T) {
		cfg := validConfig()
		cfg.MCP = configoptional.Some(MCPConfig{SkillsDir: filepath.Join(t.TempDir(), "missing")})
		closer, err := Register(context.Background(), http.NewServeMux(), RegisterParams{Config: &cfg, Telemetry: telset})
		require.Error(t, err)
		require.Nil(t, closer)
	})
}
