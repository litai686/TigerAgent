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
	ctx = agent.WithDecisionSpec(ctx, msg.Decision.ToSpec())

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
		return
	}

	b.publishRunFailure(ctx, ws, msg, err)
}

func (b *Backend) publishRunFailure(ctx context.Context, ws *Workspace, msg proto.AgentMessage, err error) {
	tr := admlog.TraceFromContext(ctx)
	reason, errEntry := agent.ClassifyTurnError(err)
	admlog.Emit(slog.LevelError, "agent.run", "agent.run.publish_failure", "Agent run failure published", map[string]any{"err": errEntry}, tr)
	admlog.NewTurnFinalizer(tr).EndTurn("error", reason, map[string]any{"err": errEntry})
	ws.AgentNotifications().Publish(pubsub.CreatedEvent, notify.Notification{
		SessionID: msg.SessionID,
		RunID:     msg.RunID,
		Type:      notify.TypeAgentError,
		Message:   err.Error(),
	})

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

func (b *Backend) UpdateAgent(ctx context.Context, workspaceID string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	return ws.UpdateAgentModel(ctx)
}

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
