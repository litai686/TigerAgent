package backend

import (
	"context"
	"errors"
	"fmt"
	admlog "github.com/tigerAgent/tigerAgent/internal/log"
	"log/slog"
	"os"
	"runtime/debug"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/agent"
	"github.com/tigerAgent/tigerAgent/internal/agent/notify"
	"github.com/tigerAgent/tigerAgent/internal/proto"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
	"github.com/tigerAgent/tigerAgent/internal/shell"
)

// SendMessage validates and accepts a prompt for the workspace's agent,
// then dispatches the run on a goroutine bound to the workspace context
// and returns immediately. It does not wait for the LLM turn to
// complete: the run's lifetime is owned by the workspace, not by the
// caller. Errors from the dispatched run reach observers through the
// agent event channels (a notify.TypeAgentError notification), not
// through this return value.
//
// SendMessage returns synchronously when the request cannot be accepted:
// ErrWorkspaceNotFound if the workspace is missing, ErrAgentNotInitialized
// if its coordinator is nil, the structural validation errors from
// agent.ValidateCall (ErrEmptyPrompt, ErrSessionMissing) when the prompt
// or session is missing, and ErrWorkspaceClosing if the workspace is
// being torn down.
func (b *Backend) SendMessage(workspaceID string, msg proto.AgentMessage) error {
	return b.SendMessageContext(context.Background(), workspaceID, msg)
}

func (b *Backend) SendMessageContext(ctx context.Context, workspaceID string, msg proto.AgentMessage) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	if ws.AgentCoordinator == nil {
		return ErrAgentNotInitialized
	}

	if err := agent.ValidateCall(agent.SessionAgentCall{
		SessionID:   msg.SessionID,
		Prompt:      msg.Prompt,
		Attachments: proto.AttachmentsToMessage(msg.Attachments),
		Decision:    msg.Decision.ToSpec(),
	}); err != nil {
		return err
	}

	accept := ws.AgentCoordinator.BeginAccepted(msg.SessionID)

	ws.runMu.Lock()
	if ws.closing {
		ws.runMu.Unlock()
		accept.Close()
		return ErrWorkspaceClosing
	}
	ws.runWG.Add(1)
	ws.runMu.Unlock()

	go b.runAgent(ws, msg, accept, admlog.TraceFromContext(ctx))
	return nil
}

// runAgent executes an accepted agent run for the workspace. It owns the
// accept reservation (releasing it on return) and the runWG ticket added
// by SendMessage. The run is bound to the workspace context so its
// lifetime is independent of any client's HTTP request.
//
// On a non-cancel error it surfaces the failure to observers via a
// notify.TypeAgentError notification (lossy, best-effort). That alone is
// not a reliable terminal signal: the agent-event fan-in uses lossy
// subscribers, so a non-interactive caller blocking on its RunID could hang
// if the event is dropped. To guarantee termination, when msg.RunID is
// non-empty and the coordinator did not already publish the run's
// authoritative terminal RunComplete (e.g. the error was returned before
// sessionAgent.Run executed, such as a readyWg or UpdateModels failure),
// runAgent emits an errored RunComplete on the must-deliver
// runCompletions broker so the waiter observes a deterministic terminal
// event. context.Canceled is expected (sessionAgent.Run already
// publishes the cancelled terminal marker) and produces no error
// terminal event.
//
// When msg.RunID is non-empty it is attached to the context via
// agent.WithRunID so the coordinator can stamp the terminal
// notify.RunComplete event with that correlator. A run-complete marker
// is also attached so the coordinator can report whether it published
// the terminal event, letting runAgent avoid a duplicate fallback.
func (b *Backend) runAgent(ws *Workspace, msg proto.AgentMessage, accept *agent.AcceptedRun, tr admlog.Trace) {
	defer ws.runWG.Done()
	defer accept.Close()

	ctx := admlog.WithTrace(ws.ctx, tr)
	if tr.Turn == "" {
		tr.Turn = admlog.NewTurn()
		ctx = admlog.WithTrace(ctx, tr)
	}
	tr.WS = ws.ID
	tr.Session = msg.SessionID
	tr.Run = msg.RunID
	ctx = admlog.WithTrace(ctx, tr)
	if msg.RunID != "" {
		ctx = agent.WithRunID(ctx, msg.RunID)
	}
	ctx = agent.WithRunCompleteMarker(ctx)
	// 决策轮规格随 context 下传（decision_ctx.go），coordinator 在构造
	// SessionAgentCall 时读取；nil 时普通轮行为完全不变。
	ctx = agent.WithDecisionSpec(ctx, msg.Decision.ToSpec())

	// This goroutine is detached from the HTTP handler that accepted the
	// prompt, so net/http's recoverHandler cannot see it: an unrecovered
	// panic would take down the whole server process (the desktop surfaces
	// that as "service exited unexpectedly, restarting" and the running turn
	// simply disappears). Mirror the queued-turn guard in agent.go: log the
	// stack, dump it to the dedicated panic file, and give subscribers a
	// deterministic failed terminal state. Fatal runtime throws that recover
	// cannot catch are covered by log.installCrashOutput.
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		stack := debug.Stack()
		slog.Error("Agent run panicked",
			"session", msg.SessionID, "run_id", msg.RunID,
			"panic", rec, "stack", string(stack))
		admlog.WritePanic("agent.run", rec, stack)
		admlog.NewTurnFinalizer(tr).EndTurn("error", "unknown", map[string]any{"err": admlog.E("panic", "agent run panicked")})
		b.publishRunFailure(ctx, ws, msg, fmt.Errorf("agent run panicked: %v", rec))
	}()

	_, err := ws.AgentCoordinator.RunAccepted(ctx, accept, msg.SessionID, msg.Prompt, proto.AttachmentsToMessage(msg.Attachments)...)
	if err == nil || errors.Is(err, context.Canceled) || agent.IsSessionGoneErr(err) {
		// IsSessionGoneErr: the session was deleted while the run was still
		// active (its own RunComplete was already published as cancelled by
		// sessionAgent.Run), so there is nothing left to report to clients.
		return
	}

	b.publishRunFailure(ctx, ws, msg, err)
}

// publishRunFailure reports a non-cancel run error to interactive observers and
// guarantees a terminal RunComplete for RunID waiters when the coordinator did
// not already publish one.
func (b *Backend) publishRunFailure(ctx context.Context, ws *Workspace, msg proto.AgentMessage, err error) {
	tr := admlog.TraceFromContext(ctx)
	admlog.Emit(slog.LevelError, "agent.run", "agent.run.publish_failure", "Agent run failure published", map[string]any{"err": admlog.E("unknown", err.Error())}, tr)
	admlog.NewTurnFinalizer(tr).EndTurn("error", "provider_error", map[string]any{"err": admlog.E("unknown", err.Error())})
	ws.AgentNotifications().Publish(pubsub.CreatedEvent, notify.Notification{
		SessionID: msg.SessionID,
		RunID:     msg.RunID,
		Type:      notify.TypeAgentError,
		Message:   err.Error(),
	})

	// Reliable terminal fallback. Only needed when a RunID waiter
	// exists and the coordinator has not already emitted the run's
	// terminal RunComplete; otherwise this would be a duplicate.
	if msg.RunID == "" || agent.RunCompletePublished(ctx) {
		return
	}
	if rc := ws.RunCompletions(); rc != nil {
		rc.PublishMustDeliver(ctx, pubsub.UpdatedEvent, notify.RunComplete{
			SessionID: msg.SessionID,
			RunID:     msg.RunID,
			Error:     err.Error(),
		})
	}
}

// GetAgentInfo returns the agent's model and busy status.
func (b *Backend) GetAgentInfo(workspaceID string) (proto.AgentInfo, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return proto.AgentInfo{}, err
	}

	var agentInfo proto.AgentInfo
	if ws.AgentCoordinator != nil {
		m := ws.AgentCoordinator.Model()
		agentInfo = proto.AgentInfo{
			Model:    m.ModelInfo,
			ModelCfg: m.ModelCfg,
			IsBusy:   ws.AgentCoordinator.IsBusy(),
			IsReady:  true,
		}
	}
	return agentInfo, nil
}

// InitAgent initializes the coder agent for the workspace.
//
// It is idempotent: when a coordinator is already present this is a no-op.
// Workspace creation defers agent construction (app.WithDeferredAgentInit), so
// the first call does the real build; later calls (page remounts, send retries)
// only confirm it exists instead of rebuilding a second coordinator, its task
// sub-agent and their rail3.db handles.
func (b *Backend) InitAgent(ctx context.Context, workspaceID string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	ws.agentInitMu.Lock()
	defer ws.agentInitMu.Unlock()

	if ws.AgentCoordinator != nil {
		slog.Debug("InitAgent: coordinator already present; skipping rebuild", "workspace", workspaceID)
		return nil
	}

	start := time.Now()
	err = ws.InitCoderAgent(ctx)
	slog.Info("InitAgent done", "workspace", workspaceID, "elapsed", time.Since(start), "error", err)
	return err
}

// UpdateAgent reloads the agent model configuration.
func (b *Backend) UpdateAgent(ctx context.Context, workspaceID string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	return ws.UpdateAgentModel(ctx)
}

// CancelSession cancels an ongoing agent operation for the given
// session.
func (b *Backend) CancelSession(workspaceID, sessionID string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	if ws.AgentCoordinator != nil {
		ws.AgentCoordinator.Cancel(sessionID)
	}
	return nil
}

// SummarizeSession triggers a session summarization.
func (b *Backend) SummarizeSession(ctx context.Context, workspaceID, sessionID string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	if ws.AgentCoordinator == nil {
		return ErrAgentNotInitialized
	}

	return ws.AgentCoordinator.Summarize(ctx, sessionID)
}

// UndoSession rolls back an agent turn for the session: it restores the working
// tree to that turn's pre-turn state and deletes the turn's messages and
// file-history versions. An empty anchor rolls back the most recent turn; a
// non-empty anchor rolls back that turn and every turn after it.
func (b *Backend) UndoSession(ctx context.Context, workspaceID, sessionID, anchor string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	if ws.AgentCoordinator == nil {
		return ErrAgentNotInitialized
	}

	return ws.AgentCoordinator.Undo(ctx, sessionID, anchor)
}

// QueuedPrompts returns the number of queued prompts for the session.
func (b *Backend) QueuedPrompts(workspaceID, sessionID string) (int, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return 0, err
	}

	if ws.AgentCoordinator == nil {
		return 0, nil
	}

	return ws.AgentCoordinator.QueuedPrompts(sessionID), nil
}

// ClearQueue clears the prompt queue for the session.
func (b *Backend) ClearQueue(workspaceID, sessionID string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	if ws.AgentCoordinator != nil {
		ws.AgentCoordinator.ClearQueue(sessionID)
	}
	return nil
}

// QueuedPromptsList returns the list of queued prompt strings for a
// session.
func (b *Backend) QueuedPromptsList(workspaceID, sessionID string) ([]string, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}

	if ws.AgentCoordinator == nil {
		return nil, nil
	}

	return ws.AgentCoordinator.QueuedPromptsList(sessionID), nil
}

// RunShellCommand runs a shell command in the workspace directory and
// persists the command + output as a user message in the session.
func (b *Backend) RunShellCommand(ctx context.Context, workspaceID string, req proto.ShellCommandRequest) (proto.ShellCommandResponse, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return proto.ShellCommandResponse{}, err
	}

	var persist shell.PersistFunc
	if req.SessionID != "" {
		persist = func(cmd, output string, exitCode int) error {
			return shell.PersistOutput(ctx, ws.Messages, req.SessionID, cmd, output, exitCode)
		}
	}

	result, err := shell.RunAndPersist(ctx, shell.RunOptions{
		Command:   req.Command,
		Cwd:       ws.Path,
		Env:       append(os.Environ(), ws.Env...),
		TermWidth: req.TermWidth,
	}, persist)
	if err != nil {
		return proto.ShellCommandResponse{}, err
	}

	return proto.ShellCommandResponse{
		Output:   result.Output,
		ExitCode: result.ExitCode,
	}, nil
}
