package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent"
	"github.com/tigerAgent/tigerAgent/internal/app"
	"github.com/tigerAgent/tigerAgent/internal/backend"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/proto"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
)

// scriptedCoordinator is an agent.Coordinator stub that mimics the
// externally-observable contract of a real run over the SSE pipeline
// without booting a real model, database, or scheduler. It publishes a
// user message when a run begins and an assistant message (with the
// appropriate FinishReason) when the run ends, exactly the way the real
// sessionAgent.Run surfaces a turn to SSE subscribers.
//
// A run blocks until either its per-session context is canceled (via
// Cancel, mirroring the explicit cancel endpoint) or the test releases
// it. On cancel it emits a FinishReasonCanceled assistant message and
// returns context.Canceled (which backend.runAgent swallows, so no
// AgentEvent error is published). On normal release it emits a
// FinishReasonEndTurn assistant message and returns nil.
//
// The internal scheduler signal points the PLAN's e2e cases reference
// (e.g. "before registration in activeRequests", "between
// activeRequests.Set and assistant create") are not exposed by the
// codebase, so this stub reproduces the documented black-box outcome by
// controlling run timing directly through blockEntered / release.
type scriptedCoordinator struct {
	app *app.App

	// blockEntered, when non-nil, is signaled (once) right after a run
	// is entered and before the user message is emitted, letting a test
	// interleave a cancel with the dispatched goroutine.
	blockEntered chan struct{}

	mu sync.Mutex
	// cancels holds the cancel func for every in-flight run, keyed by a
	// monotonic id so concurrent runs for the same session each get their
	// own entry (a map keyed only by sessionID would let a second run
	// overwrite the first's cancel func and leak it).
	cancels map[int64]sessionCancel
	// pendingCancels counts cancels that arrived for a session while a run
	// was in flight; a run for that session consumes one on entry and
	// cancels itself, modeling the cancel-on-entry path a follow-up takes.
	pendingCancels map[string]int
	nextRunID      int64
	// entered carries the monotonic run id assigned to each run as it is
	// entered, so a test can correlate a later assistant message back to a
	// specific run (run 1 vs an accepted follow-up).
	entered   chan int64
	runStarts atomic.Int32

	release chan struct{}
}

type sessionCancel struct {
	sessionID string
	cancel    context.CancelFunc
}

func newScriptedCoordinator(a *app.App) *scriptedCoordinator {
	return &scriptedCoordinator{
		app:            a,
		cancels:        make(map[int64]sessionCancel),
		pendingCancels: make(map[string]int),
		entered:        make(chan int64, 8),
		release:        make(chan struct{}),
	}
}

func (c *scriptedCoordinator) emitUser(sessionID, id string) {
	c.app.SendEvent(pubsub.Event[message.Message]{
		Type: pubsub.CreatedEvent,
		Payload: message.Message{
			ID:        id,
			SessionID: sessionID,
			Role:      message.User,
			Parts:     []message.ContentPart{message.TextContent{Text: "hi"}},
		},
	})
}

func (c *scriptedCoordinator) emitAssistant(sessionID, id string, reason message.FinishReason) {
	c.app.SendEvent(pubsub.Event[message.Message]{
		Type: pubsub.CreatedEvent,
		Payload: message.Message{
			ID:        id,
			SessionID: sessionID,
			Role:      message.Assistant,
			Parts:     []message.ContentPart{message.Finish{Reason: reason}},
		},
	})
}

func (c *scriptedCoordinator) Run(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	c.runStarts.Add(1)
	runCtx, cancel := context.WithCancel(ctx)

	c.mu.Lock()
	id := c.nextRunID
	c.nextRunID++
	c.cancels[id] = sessionCancel{sessionID: sessionID, cancel: cancel}
	if c.pendingCancels[sessionID] > 0 {
		c.pendingCancels[sessionID]--
		cancel()
	}
	c.mu.Unlock()

	select {
	case c.entered <- id:
	default:
	}

	if c.blockEntered != nil {
		select {
		case <-c.blockEntered:
		case <-runCtx.Done():
		}
	}

	defer func() {
		c.mu.Lock()
		delete(c.cancels, id)
		c.mu.Unlock()
		cancel()
	}()

	userID := fmt.Sprintf("u-%s-%d", sessionID, id)
	asstID := fmt.Sprintf("a-%s-%d", sessionID, id)

	c.emitUser(sessionID, userID)

	select {
	case <-runCtx.Done():
		c.emitAssistant(sessionID, asstID, message.FinishReasonCanceled)
		return nil, context.Canceled
	default:
	}

	select {
	case <-c.release:
		c.emitAssistant(sessionID, asstID, message.FinishReasonEndTurn)
		return nil, nil
	case <-runCtx.Done():
		c.emitAssistant(sessionID, asstID, message.FinishReasonCanceled)
		return nil, context.Canceled
	}
}

func (c *scriptedCoordinator) RunAccepted(ctx context.Context, accept *agent.AcceptedRun, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.Run(ctx, sessionID, prompt, attachments...)
}

func (c *scriptedCoordinator) BeginAccepted(string) *agent.AcceptedRun { return nil }

func (c *scriptedCoordinator) Cancel(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var canceled int
	for _, sc := range c.cancels {
		if sc.sessionID == sessionID {
			sc.cancel()
			canceled++
		}
	}
	if canceled > 0 {
		c.pendingCancels[sessionID]++
	}
}

func (c *scriptedCoordinator) CancelAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sc := range c.cancels {
		sc.cancel()
	}
}

func (c *scriptedCoordinator) IsBusy() bool                                  { return false }
func (c *scriptedCoordinator) Close()                                        {}
func (c *scriptedCoordinator) IsSessionBusy(string) bool                     { return false }
func (c *scriptedCoordinator) IsSessionActive(string) bool                   { return false }
func (c *scriptedCoordinator) QueuedPrompts(string) int                      { return 0 }
func (c *scriptedCoordinator) QueuedPromptsList(string) []string             { return nil }
func (c *scriptedCoordinator) ClearQueue(string)                             {}
func (c *scriptedCoordinator) Summarize(context.Context, string) error       { return nil }
func (c *scriptedCoordinator) Undo(context.Context, string, string) error    { return nil }
func (c *scriptedCoordinator) PurgeUndoData(string)                          {}
func (c *scriptedCoordinator) Model() agent.Model                            { return agent.Model{} }
func (c *scriptedCoordinator) UpdateModels(context.Context) error            { return nil }
func (c *scriptedCoordinator) GenerateTitle(context.Context, string, string) {}

type agentE2EHarness struct {
	*e2eHarness
	coord *scriptedCoordinator
}

func newAgentE2EHarness(t *testing.T) *agentE2EHarness {
	t.Helper()

	h := &e2eHarness{}

	appCtx, cancel := context.WithCancel(context.Background())
	a := app.NewForTest(appCtx)
	coord := newScriptedCoordinator(a)
	a.AgentCoordinator = coord
	t.Cleanup(func() {
		cancel()
		a.ShutdownForTest()
	})

	h.installServer(t)

	ws := &backend.Workspace{
		ID:   uuid.New().String(),
		Path: t.TempDir(),
		App:  a,
	}
	backend.SetWorkspaceShutdownFnForTest(ws, func() {})
	backend.InsertWorkspaceForTest(h.backend, ws)

	h.workspace = ws
	h.app = a
	return &agentE2EHarness{e2eHarness: h, coord: coord}
}

func (h *agentE2EHarness) postAgentHTTP(t *testing.T, ctx context.Context, sessionID string) int {
	t.Helper()
	body, err := json.Marshal(proto.AgentMessage{SessionID: sessionID, Prompt: "hi"})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		h.httpSrv.URL+"/v1/workspaces/"+h.workspace.ID+"/agent", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.httpSrv.Client().Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func (h *agentE2EHarness) cancelAgentHTTP(t *testing.T, ctx context.Context, sessionID string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		h.httpSrv.URL+"/v1/workspaces/"+h.workspace.ID+"/agent/sessions/"+sessionID+"/cancel", nil)
	require.NoError(t, err)
	resp, err := h.httpSrv.Client().Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func (h *agentE2EHarness) waitForRunEntered(t *testing.T) int64 {
	t.Helper()
	select {
	case id := <-h.coord.entered:
		return id
	case <-time.After(2 * time.Second):
		t.Fatal("dispatched run was never entered")
		return 0
	}
}

func finishReason(m proto.Message) (proto.FinishReason, bool) {
	for _, p := range m.Parts {
		if f, ok := p.(proto.Finish); ok {
			return f.Reason, true
		}
	}
	return "", false
}

func TestE2E_CancelByOtherClientDoesNotErrorPrompter(t *testing.T) {
	t.Parallel()
	h := newAgentE2EHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	cidA := uuid.New().String()
	cidB := uuid.New().String()
	evcA, cancelA := h.subscribeSSE(t, ctx, h.workspace.ID, cidA)
	t.Cleanup(cancelA)
	evcB, cancelB := h.subscribeSSE(t, ctx, h.workspace.ID, cidB)
	t.Cleanup(cancelB)
	h.waitForAttached(t, 2)

	const sid = "s-cancel-other"

	require.Equal(t, http.StatusAccepted, h.postAgentHTTP(t, ctx, sid))
	h.waitForRunEntered(t)

	require.Equal(t, http.StatusOK, h.cancelAgentHTTP(t, ctx, sid))

	pickCtx, pickCancel := context.WithTimeout(ctx, 3*time.Second)
	defer pickCancel()
	got, ok := drainUntil(pickCtx, evcA, func(e pubsub.Event[proto.Message]) bool {
		r, has := finishReason(e.Payload)
		return e.Payload.Role == proto.Assistant && has && r == proto.FinishReasonCanceled
	})
	require.True(t, ok, "client A must observe a FinishReasonCanceled assistant message")
	require.Equal(t, sid, got.Payload.SessionID)

	errCtx, errCancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer errCancel()
	_, gotErrA := drainUntil(errCtx, evcA, func(e pubsub.Event[proto.AgentEvent]) bool {
		return e.Payload.Type == proto.AgentEventTypeError && e.Payload.Error != nil
	})
	require.False(t, gotErrA, "cancel must not surface an AgentEvent error to the prompter")

	errCtxB, errCancelB := context.WithTimeout(ctx, 250*time.Millisecond)
	defer errCancelB()
	_, gotErrB := drainUntil(errCtxB, evcB, func(e pubsub.Event[proto.AgentEvent]) bool {
		return e.Payload.Type == proto.AgentEventTypeError && e.Payload.Error != nil
	})
	require.False(t, gotErrB, "cancel must not surface an AgentEvent error to any client")
}

func TestE2E_CancelImmediatelyAfter202IsNotLost(t *testing.T) {
	t.Parallel()
	h := newAgentE2EHarness(t)
	h.coord.blockEntered = make(chan struct{})

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	cid := uuid.New().String()
	evc, cancelSSE := h.subscribeSSE(t, ctx, h.workspace.ID, cid)
	t.Cleanup(cancelSSE)
	h.waitForAttached(t, 1)

	const sid = "s-race-cancel"
	require.Equal(t, http.StatusAccepted, h.postAgentHTTP(t, ctx, sid))
	h.waitForRunEntered(t)

	require.Equal(t, http.StatusOK, h.cancelAgentHTTP(t, ctx, sid))
	close(h.coord.blockEntered)

	pickCtx, pickCancel := context.WithTimeout(ctx, 3*time.Second)
	defer pickCancel()

	gotUser, okUser := drainUntil(pickCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		return e.Payload.Role == proto.User && e.Payload.SessionID == sid
	})
	require.True(t, okUser, "the canceled turn must still record a user message")
	require.Equal(t, sid, gotUser.Payload.SessionID)

	gotAsst, okAsst := drainUntil(pickCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		r, has := finishReason(e.Payload)
		return e.Payload.Role == proto.Assistant && has && r == proto.FinishReasonCanceled
	})
	require.True(t, okAsst, "the canceled turn must end with a FinishReasonCanceled assistant message")
	require.Equal(t, sid, gotAsst.Payload.SessionID)
}

func TestE2E_IdleCancelDoesNotPoisonNextPrompt(t *testing.T) {
	t.Parallel()
	h := newAgentE2EHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	cid := uuid.New().String()
	evc, cancelSSE := h.subscribeSSE(t, ctx, h.workspace.ID, cid)
	t.Cleanup(cancelSSE)
	h.waitForAttached(t, 1)

	const sid = "s-idle-cancel"

	require.Equal(t, http.StatusOK, h.cancelAgentHTTP(t, ctx, sid))

	require.Equal(t, http.StatusAccepted, h.postAgentHTTP(t, ctx, sid))
	h.waitForRunEntered(t)
	close(h.coord.release)

	pickCtx, pickCancel := context.WithTimeout(ctx, 3*time.Second)
	defer pickCancel()
	got, ok := drainUntil(pickCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		r, has := finishReason(e.Payload)
		return e.Payload.Role == proto.Assistant && has && r == proto.FinishReasonEndTurn
	})
	require.True(t, ok, "the next prompt after an idle cancel must run to FinishReasonEndTurn")
	require.Equal(t, sid, got.Payload.SessionID)

	canCtx, canCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer canCancel()
	_, gotCanceled := drainUntil(canCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		r, has := finishReason(e.Payload)
		return e.Payload.Role == proto.Assistant && has && r == proto.FinishReasonCanceled
	})
	require.False(t, gotCanceled, "an idle cancel must not produce a FinishReasonCanceled marker on the next prompt")
}

func TestE2E_CancelBetweenActiveSetAndAssistantCreate(t *testing.T) {
	t.Parallel()
	h := newAgentE2EHarness(t)
	h.coord.blockEntered = make(chan struct{})

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	cid := uuid.New().String()
	evc, cancelSSE := h.subscribeSSE(t, ctx, h.workspace.ID, cid)
	t.Cleanup(cancelSSE)
	h.waitForAttached(t, 1)

	const sid = "s-mid-window"
	require.Equal(t, http.StatusAccepted, h.postAgentHTTP(t, ctx, sid))
	h.waitForRunEntered(t)

	require.Equal(t, http.StatusOK, h.cancelAgentHTTP(t, ctx, sid))
	close(h.coord.blockEntered)

	pickCtx, pickCancel := context.WithTimeout(ctx, 3*time.Second)
	defer pickCancel()

	_, okUser := drainUntil(pickCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		return e.Payload.Role == proto.User && e.Payload.SessionID == sid
	})
	require.True(t, okUser, "a user message must be recorded for the canceled turn")

	gotAsst, okAsst := drainUntil(pickCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		r, has := finishReason(e.Payload)
		return e.Payload.Role == proto.Assistant && has && r == proto.FinishReasonCanceled
	})
	require.True(t, okAsst, "the run must not return silently; it must emit a FinishReasonCanceled assistant message")
	require.Equal(t, sid, gotAsst.Payload.SessionID)

	errCtx, errCancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer errCancel()
	_, gotErr := drainUntil(errCtx, evc, func(e pubsub.Event[proto.AgentEvent]) bool {
		return e.Payload.Type == proto.AgentEventTypeError && e.Payload.Error != nil
	})
	require.False(t, gotErr, "no AgentEvent error must be published for the canceled turn")
}

func TestE2E_PromptRequestContextDoesNotOwnRun(t *testing.T) {
	t.Parallel()
	h := newAgentE2EHarness(t)
	streamCtx, streamCancel := context.WithCancel(t.Context())
	t.Cleanup(streamCancel)

	cid := uuid.New().String()
	evc, cancelSSE := h.subscribeSSE(t, streamCtx, h.workspace.ID, cid)
	t.Cleanup(cancelSSE)
	h.waitForAttached(t, 1)

	const sid = "s-short-req"

	reqCtx, reqCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer reqCancel()
	require.Equal(t, http.StatusAccepted, h.postAgentHTTP(t, reqCtx, sid))
	h.waitForRunEntered(t)

	<-reqCtx.Done()
	close(h.coord.release)

	pickCtx, pickCancel := context.WithTimeout(streamCtx, 3*time.Second)
	defer pickCancel()
	got, ok := drainUntil(pickCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		r, has := finishReason(e.Payload)
		return e.Payload.Role == proto.Assistant && has && r == proto.FinishReasonEndTurn
	})
	require.True(t, ok, "the run must finish normally even after the prompting request context expired")
	require.Equal(t, sid, got.Payload.SessionID)
}

func TestE2E_AgentRunSurvivesAcrossWorkspaceClaims(t *testing.T) {
	t.Parallel()
	h := newAgentE2EHarness(t)

	ctxA, cancelA := context.WithCancel(t.Context())
	ctxB, cancelB := context.WithCancel(t.Context())
	t.Cleanup(cancelB)

	cidA := uuid.New().String()
	cidB := uuid.New().String()
	_, killA := h.subscribeSSE(t, ctxA, h.workspace.ID, cidA)
	t.Cleanup(killA)
	evcB, killB := h.subscribeSSE(t, ctxB, h.workspace.ID, cidB)
	t.Cleanup(killB)
	h.waitForAttached(t, 2)

	const sid = "s-survive"
	require.Equal(t, http.StatusAccepted, h.postAgentHTTP(t, ctxA, sid))
	h.waitForRunEntered(t)

	cancelA()
	killA()
	require.Eventually(t, func() bool {
		return backend.WorkspaceLiveStreamCountForTest(h.workspace) == 1
	}, 3*time.Second, 10*time.Millisecond,
		"A detaching must leave B as the sole attached client")
	require.False(t, h.shutdownHit.Load(), "workspace must stay alive while B is attached")

	close(h.coord.release)
	pickCtx, pickCancel := context.WithTimeout(ctxB, 3*time.Second)
	defer pickCancel()
	got, ok := drainUntil(pickCtx, evcB, func(e pubsub.Event[proto.Message]) bool {
		r, has := finishReason(e.Payload)
		return e.Payload.Role == proto.Assistant && has && r == proto.FinishReasonEndTurn
	})
	require.True(t, ok, "B must observe the run finish after A detaches")
	require.Equal(t, sid, got.Payload.SessionID)
}

func TestE2E_CancelOfActiveRunAlsoCancelsAcceptedFollowUp(t *testing.T) {
	t.Parallel()
	h := newAgentE2EHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	cid := uuid.New().String()
	evc, cancelSSE := h.subscribeSSE(t, ctx, h.workspace.ID, cid)
	t.Cleanup(cancelSSE)
	h.waitForAttached(t, 1)

	const sid = "s-followup"

	require.Equal(t, http.StatusAccepted, h.postAgentHTTP(t, ctx, sid))
	run1 := h.waitForRunEntered(t)

	require.Equal(t, http.StatusAccepted, h.postAgentHTTP(t, ctx, sid))
	run2 := h.waitForRunEntered(t)
	require.NotEqual(t, run1, run2, "the follow-up must be a distinct run from the active one")

	require.Equal(t, http.StatusOK, h.cancelAgentHTTP(t, ctx, sid))

	close(h.coord.release)

	pickCtx, pickCancel := context.WithTimeout(ctx, 3*time.Second)
	defer pickCancel()

	run1AsstID := fmt.Sprintf("a-%s-%d", sid, run1)
	run2AsstID := fmt.Sprintf("a-%s-%d", sid, run2)
	var followUpEndTurn bool
	got, ok := drainUntil(pickCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		if e.Payload.SessionID != sid || e.Payload.Role != proto.Assistant {
			return false
		}
		r, has := finishReason(e.Payload)
		if !has {
			return false
		}
		if r == proto.FinishReasonEndTurn {
			if e.Payload.ID == run2AsstID || e.Payload.ID != run1AsstID {
				followUpEndTurn = true
			}
			return true
		}
		return e.Payload.ID == run1AsstID && r == proto.FinishReasonCanceled
	})
	require.False(t, followUpEndTurn, "the accepted follow-up must not stream a normal FinishReasonEndTurn after the cancel")
	require.True(t, ok, "the first (active) run must end with FinishReasonCanceled")
	require.Equal(t, run1AsstID, got.Payload.ID, "the canceled message must belong to the first (active) run")
	gotReason, gotHas := finishReason(got.Payload)
	require.True(t, gotHas)
	require.Equal(t, proto.FinishReasonCanceled, gotReason, "the matched run-1 message must be canceled, not a normal end turn")
	require.Equal(t, sid, got.Payload.SessionID)

	endCtx, endCancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer endCancel()
	_, gotEnd := drainUntil(endCtx, evc, func(e pubsub.Event[proto.Message]) bool {
		r, has := finishReason(e.Payload)
		return e.Payload.SessionID == sid && e.Payload.Role == proto.Assistant && has && r == proto.FinishReasonEndTurn
	})
	require.False(t, gotEnd, "the accepted follow-up must not stream model output after the cancel")
}
