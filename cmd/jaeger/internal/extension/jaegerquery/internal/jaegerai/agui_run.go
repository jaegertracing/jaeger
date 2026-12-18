// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguisse "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/encoding/sse"
	"github.com/coder/acp-go-sdk"
	"go.uber.org/zap"
)

// aguiRunIDSeq is the process-wide monotonic counter that newIDStem
// appends to its time-derived stem.
var aguiRunIDSeq atomic.Uint64

// aguiRun is the server side of one AG-UI run for one chat turn. It writes the
// run's events as AG-UI SSE frames into the HTTP response; acpClient translates
// the agent's output onto it and the turn-scoped MCP endpoint feeds it UI tool calls.
//
// Events are constructed via the typed AG-UI SDK constructors so that
// schema-required fields (toolCallName, messageId, etc.) are positional —
// forgetting one is a compile error rather than a runtime ZodError on the
// frontend. Framing is delegated to the SDK's SSEWriter.
//
// All mutable fields (closed, threadID, runID, messageID, textOpen) are
// guarded by mu. acpClient.SessionUpdate runs on a goroutine other than the
// one driving Prompt, and lifecycle calls (startRun, finishRun, failRun) come
// from the chat handler, so every entry point that touches
// state or writes a frame must acquire the lock first.
type aguiRun struct {
	requestCtx context.Context
	w          http.ResponseWriter
	sse        *aguisse.SSEWriter
	mu         sync.Mutex
	closed     bool
	threadID   string
	runID      string
	messageID  string
	textOpen   bool
}

func newAGUIRun(ctx context.Context, w http.ResponseWriter, threadID, runID string) *aguiRun {
	return &aguiRun{
		requestCtx: ctx,
		w:          w,
		sse:        aguisse.NewSSEWriter(),
		threadID:   threadID,
		runID:      runID,
	}
}

// emit writes a typed AG-UI event as a single SSE frame. The SDK's
// SSEWriter handles JSON encoding, newline escaping, and flushing.
// Must be called with c.mu held; on context cancellation or write error
// the run is marked closed so subsequent emissions are dropped.
func (c *aguiRun) emit(event aguievents.Event) {
	if c.closed {
		return
	}
	if c.requestCtx != nil {
		select {
		case <-c.requestCtx.Done():
			c.closed = true
			return
		default:
		}
	}
	if err := c.sse.WriteEvent(c.requestCtx, c.w, event); err != nil {
		c.closed = true
	}
}

// startRun emits RUN_STARTED and allocates a message id for the assistant
// text stream. ThreadID and RunID are preserved if the caller provided them
// via the AG-UI RunAgentInput payload; otherwise time-derived defaults fill
// in so the frontend always sees stable identifiers per run.
func (c *aguiRun) startRun() {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Allocate one stem per startRun and derive all three IDs from it.
	// Sharing the stem makes the trio visibly correlated in logs/traces — a
	// thread-N-K, run-N-K, msg-N-K triplet tells a debugger at a glance
	// they came from the same run startup. Only the first text message of
	// the run carries the shared stem; closeText clears messageID and
	// ensureTextStart mints a fresh stem for each later message.
	stem := newIDStem()
	if c.threadID == "" {
		c.threadID = "thread-" + stem
	}
	if c.runID == "" {
		c.runID = "run-" + stem
	}
	if c.messageID == "" {
		c.messageID = "msg-" + stem
	}
	c.emit(aguievents.NewRunStartedEvent(c.threadID, c.runID))
}

// newIDStem returns "<nanos>-<seq>". The nanosecond keeps IDs time-sortable
// across processes, and the counter keeps two stems minted in the same
// nanosecond distinct on systems with coarse clock resolution.
func newIDStem() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), aguiRunIDSeq.Add(1))
}

// finishRun closes any open text message and emits RUN_FINISHED. The
// AG-UI schema has no top-level stopReason field, so the sidecar's stop
// reason is forwarded via the schema-supported `result` payload as
// `{"stopReason": "<reason>"}`. Empty stop reasons are omitted so the
// emitted event stays compact.
func (c *aguiRun) finishRun(stopReason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeText()
	if stopReason != "" {
		c.emit(aguievents.NewRunFinishedEventWithOptions(
			c.threadID, c.runID,
			aguievents.WithResult(map[string]any{"stopReason": stopReason}),
		))
		return
	}
	c.emit(aguievents.NewRunFinishedEvent(c.threadID, c.runID))
}

// failRun emits RUN_ERROR with the supplied message. It is safe to call from
// any handler error path; an open text message is closed first so frontends
// can finalize rendering before reporting the failure.
func (c *aguiRun) failRun(message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeText()
	c.emit(aguievents.NewRunErrorEvent(message, aguievents.WithRunID(c.runID)))
}

// ensureTextStart emits TEXT_MESSAGE_START when streamed assistant text is
// observed and no message is open. Subsequent chunks are emitted as
// TEXT_MESSAGE_CONTENT. A messageID is allocated lazily here as well as in
// startRun so an out-of-order SessionUpdate (no preceding startRun) still
// produces a schema-valid event — the SDK rejects events with empty required
// fields at encode time. Must be called with c.mu held.
func (c *aguiRun) ensureTextStart() {
	if c.textOpen {
		return
	}
	if c.messageID == "" {
		c.messageID = "msg-" + newIDStem()
	}
	c.emit(aguievents.NewTextMessageStartEvent(c.messageID))
	c.textOpen = true
}

// closeText emits TEXT_MESSAGE_END for the open text message, if any, and
// clears messageID so the next text chunk starts a new message. The
// @assistant-ui/react-ag-ui aggregator keeps one text part per messageId, so
// text that arrives after a tool call must carry a new id to render after
// the tool call rather than be appended to the text before it. Must be
// called with c.mu held.
func (c *aguiRun) closeText() {
	if !c.textOpen {
		return
	}
	c.emit(aguievents.NewTextMessageEndEvent(c.messageID))
	c.textOpen = false
	c.messageID = ""
}

// EmitUIToolCall fires the TOOL_CALL_START / TOOL_CALL_ARGS /
// TOOL_CALL_END lifecycle for a UI tool the agent invoked via the
// turn-scoped MCP endpoint, writing the events onto the browser SSE stream so
// the frontend executes the tool. It acquires c.mu like the other entry points,
// so it is safe to call concurrently with the SessionUpdate path.
func (c *aguiRun) EmitUIToolCall(toolCallID, toolName string, rawArgs any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeText()
	c.emit(aguievents.NewToolCallStartEvent(toolCallID, toolName))
	if rawArgs != nil {
		c.emit(aguievents.NewToolCallArgsEvent(toolCallID, marshalToolArgsDelta(rawArgs)))
	}
	c.emit(aguievents.NewToolCallEndEvent(toolCallID))
}

var _ acp.Client = (*acpClient)(nil)

// acpClient is the gateway's side of the ACP connection to the sidecar agent
// for one chat turn. The ACP SDK calls it with the agent's session updates and
// permission requests; it translates each update into events on the turn's
// aguiRun and declines the file and terminal operations the gateway does not
// offer.
type acpClient struct {
	run *aguiRun
}

func newACPClient(run *aguiRun) *acpClient {
	return &acpClient{run: run}
}

// RequestPermission auto-accepts tool calls by selecting the first
// allow-flavoured option the agent offers. The gateway curates which tools
// an agent can invoke through two pre-approved channels:
//   - MCP tools the operator wires up at deploy time (read-only telemetry
//     queries against Jaeger).
//   - UI tools the frontend declares for the chat turn (browser-
//     side AG-UI tools the user is implicitly authorising by sending the
//     prompt).
//
// Filesystem and terminal capabilities are disabled in Initialize, so a
// well-behaved agent will not have other tools to ask about; if one does
// ask, we still accept because the tool itself was already curated upstream.
// AG-UI has no permission-request event shape to bubble a per-call prompt
// up to the browser, so deferring would be useless.
//
// The previous "always cancel" policy was incompatible with agents like the
// Claude Agent SDK, which routes every tool call through canUseTool / a
// session/request_permission RPC; the cancelled outcome aborted every call
// as "Tool use aborted". The Gemini sidecar never hit this because Gemini's
// tool path does not issue ACP permission requests.
//
// If the agent presents no allow-kind option (e.g. only reject choices),
// we fall through to cancelled so a misconfigured agent cannot be coerced
// into a forbidden action.
func (*acpClient) RequestPermission(_ context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	for _, opt := range req.Options {
		if opt.Kind == acp.PermissionOptionKindAllowOnce || opt.Kind == acp.PermissionOptionKindAllowAlways {
			return acp.RequestPermissionResponse{
				Outcome: acp.RequestPermissionOutcome{
					Selected: &acp.RequestPermissionOutcomeSelected{OptionId: opt.OptionId},
				},
			}, nil
		}
	}
	return acp.RequestPermissionResponse{
		Outcome: acp.RequestPermissionOutcome{
			Cancelled: &acp.RequestPermissionOutcomeCancelled{},
		},
	}, nil
}

func (c *acpClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	run := c.run
	run.mu.Lock()
	defer run.mu.Unlock()
	u := n.Update
	if u.AgentMessageChunk != nil && u.AgentMessageChunk.Content.Text != nil {
		text := u.AgentMessageChunk.Content.Text.Text
		// The AG-UI SDK rejects an empty delta and closes the stream.
		// Whitespace between tokens and paragraphs is a real delta and is kept.
		// Whitespace before the first visible text must not open a message.
		if text != "" && (run.textOpen || strings.TrimSpace(text) != "") {
			run.ensureTextStart()
			run.emit(aguievents.NewTextMessageContentEvent(run.messageID, text))
		}
	}
	if u.ToolCall != nil {
		run.closeText()
		// The agent populates ACP Title with the tool name it was offered, which
		// for a UI tool carries UIToolPrefix. Strip it so the frontend sees the
		// name it registered.
		run.emit(aguievents.NewToolCallStartEvent(
			string(u.ToolCall.ToolCallId),
			stripUIToolPrefix(u.ToolCall.Title),
		))
		if u.ToolCall.RawInput != nil {
			run.emit(aguievents.NewToolCallArgsEvent(
				string(u.ToolCall.ToolCallId),
				marshalToolArgsDelta(u.ToolCall.RawInput),
			))
		}
		// A tool_call update can carry the finished call in one shot: its final
		// status and output. Emit the result and close the call the same way a
		// follow-up tool_call_update would, otherwise the call stays open and
		// the AG-UI client rejects RUN_FINISHED.
		if u.ToolCall.RawOutput != nil {
			run.emit(aguievents.NewToolCallResultEvent(
				toolResultMessageID(u.ToolCall.ToolCallId),
				string(u.ToolCall.ToolCallId),
				flattenToolResultContent(u.ToolCall.RawOutput),
			))
		}
		status := valueOrUnknown(u.ToolCall.Status)
		if status == string(acp.ToolCallStatusCompleted) || status == string(acp.ToolCallStatusFailed) {
			run.emit(aguievents.NewToolCallEndEvent(string(u.ToolCall.ToolCallId)))
		}
	}
	if u.ToolCallUpdate != nil {
		if u.ToolCallUpdate.RawInput != nil {
			run.emit(aguievents.NewToolCallArgsEvent(
				string(u.ToolCallUpdate.ToolCallId),
				marshalToolArgsDelta(u.ToolCallUpdate.RawInput),
			))
		}
		if u.ToolCallUpdate.RawOutput != nil {
			run.emit(aguievents.NewToolCallResultEvent(
				toolResultMessageID(u.ToolCallUpdate.ToolCallId),
				string(u.ToolCallUpdate.ToolCallId),
				flattenToolResultContent(u.ToolCallUpdate.RawOutput),
			))
		}
		status := valueOrUnknown(u.ToolCallUpdate.Status)
		if status == string(acp.ToolCallStatusCompleted) || status == string(acp.ToolCallStatusFailed) {
			run.emit(aguievents.NewToolCallEndEvent(string(u.ToolCallUpdate.ToolCallId)))
		}
	}
	return nil
}

// The methods below are the acp.Client operations the gateway does not offer:
// filesystem and terminal. They return errors because the chat endpoint
// advertises these capabilities as disabled during Initialize.

var errNotSupported = errors.New("operation not supported by jaeger-ai-gateway")

func (*acpClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, errNotSupported
}

func (*acpClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, errNotSupported
}

func (*acpClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, errNotSupported
}

func (*acpClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, errNotSupported
}

func (*acpClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, errNotSupported
}

func (*acpClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, errNotSupported
}

func (*acpClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, errNotSupported
}

// closeACPSession is a best-effort cleanup hook: it tells the agent to
// release the session before the gateway tears down the WebSocket. Meant
// to be invoked via `defer` in ServeHTTP, after defer adapter.Close so it
// fires first (LIFO) while the connection is still open.
//
// The capability gate ensures we never call session/close against agents
// that don't advertise support — they would respond with MethodNotFound.
// WithoutCancel detaches the request context's cancellation so cleanup
// still runs after the client disconnects mid-stream, while preserving
// values such as tracing. The 5s deadline keeps a stuck agent from
// hanging the goroutine indefinitely. Errors are Debug-logged because the
// HTTP response has already been streamed by the time this runs.
func closeACPSession(ctx context.Context, conn *acp.ClientSideConnection, caps acp.AgentCapabilities, sessionID acp.SessionId, logger *zap.Logger) {
	if caps.SessionCapabilities.Close == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := conn.CloseSession(closeCtx, acp.CloseSessionRequest{
		SessionId: sessionID,
	})
	if err != nil {
		logger.Debug("session/close failed", zap.String("session_id", string(sessionID)), zap.Error(err))
	}
}
