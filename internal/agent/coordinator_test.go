package agent

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/db"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/undo"
)

// mockSessionAgent is a minimal mock for the SessionAgent interface.
type mockSessionAgent struct {
	model     Model
	runFunc   func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error)
	cancelled []string
	// activeIDs is what ActiveSessionIDs reports (empty = no run in flight).
	activeIDs []string
	// closed counts Close calls (releaseAgent closes replaced sub-agents).
	closed int
}

func (m *mockSessionAgent) Run(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
	return m.runFunc(ctx, call)
}

func (m *mockSessionAgent) BeginAccepted(sessionID string) *AcceptedRun {
	return &AcceptedRun{sessionID: sessionID}
}

func (m *mockSessionAgent) Model() Model                        { return m.model }
func (m *mockSessionAgent) SetModel(model Model)                {}
func (m *mockSessionAgent) SetTools(tools []fantasy.AgentTool)  {}
func (m *mockSessionAgent) SetSystemPrompt(systemPrompt string) {}
func (m *mockSessionAgent) Cancel(sessionID string) {
	m.cancelled = append(m.cancelled, sessionID)
}
func (m *mockSessionAgent) CancelAll()                                  {}
func (m *mockSessionAgent) IsSessionBusy(sessionID string) bool         { return false }
func (m *mockSessionAgent) IsSessionActive(sessionID string) bool       { return false }
func (m *mockSessionAgent) IsBusy() bool                                { return false }
func (m *mockSessionAgent) ActiveSessionIDs() []string                  { return m.activeIDs }
func (m *mockSessionAgent) QueuedPrompts(sessionID string) int          { return 0 }
func (m *mockSessionAgent) QueuedPromptsList(sessionID string) []string { return nil }
func (m *mockSessionAgent) ClearQueue(sessionID string)                 {}
func (m *mockSessionAgent) Summarize(context.Context, string, fantasy.ProviderOptions) error {
	return nil
}
func (m *mockSessionAgent) GenerateTitle(context.Context, string, string) {}
func (m *mockSessionAgent) Close()                                        { m.closed++ }

// newTestCoordinator creates a minimal coordinator for unit testing runSubAgent.
func newTestCoordinator(t *testing.T, env fakeEnv, providerID string, providerCfg config.ProviderConfig) *coordinator {
	cfg, err := config.Init(env.workingDir, "", false)
	require.NoError(t, err)
	cfg.Config().Providers.Set(providerID, providerCfg)
	return &coordinator{
		cfg:      cfg,
		sessions: env.sessions,
		messages: env.messages,
	}
}

// newMockAgent creates a mockSessionAgent with the given provider and run function.
func newMockAgent(providerID string, maxTokens int64, runFunc func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)) *mockSessionAgent {
	return &mockSessionAgent{
		model: Model{
			ModelInfo: config.ModelInfo{
				DefaultMaxTokens: maxTokens,
			},
			ModelCfg: config.SelectedModel{
				Provider: providerID,
			},
		},
		runFunc: runFunc,
	}
}

// agentResultWithText creates a minimal AgentResult with the given text response.
func agentResultWithText(text string) *fantasy.AgentResult {
	return &fantasy.AgentResult{
		Response: fantasy.Response{
			Content: fantasy.ResponseContent{
				fantasy.TextContent{Text: text},
			},
		},
	}
}

func TestEffectiveMaxTokens(t *testing.T) {
	t.Parallel()
	// No window and no threshold: stays 0 so max_tokens is omitted from the request.
	require.Equal(t, int64(0), effectiveMaxTokens(config.ModelInfo{}, 0))
	// Configured value passes through untouched.
	require.Equal(t, int64(4096), effectiveMaxTokens(config.ModelInfo{DefaultMaxTokens: 4096}, 0))
	// Misconfigured value is clamped to the provider's hard ceiling.
	require.Equal(t, int64(65536), effectiveMaxTokens(config.ModelInfo{DefaultMaxTokens: 128000, MaxOutputTokens: 65536}, 0))
	// A ceiling alone does not introduce a limit.
	require.Equal(t, int64(0), effectiveMaxTokens(config.ModelInfo{MaxOutputTokens: 65536}, 0))

	// output_tokens unset: derived from the room the compaction threshold
	// leaves in the window, so prompt (bounded by the threshold) plus output
	// can never exceed the window. 0 keeps the window's own ratio (70%).
	require.Equal(t, int64(28000), effectiveMaxTokens(config.ModelInfo{ContextWindow: 128000}, 100000))
	require.Equal(t, int64(38400), effectiveMaxTokens(config.ModelInfo{ContextWindow: 128000}, 0))
	// The derived value is still clamped by the provider ceiling, and an
	// explicit output_tokens always wins over the derivation.
	require.Equal(t, int64(20000), effectiveMaxTokens(config.ModelInfo{ContextWindow: 128000, MaxOutputTokens: 20000}, 100000))
	require.Equal(t, int64(500), effectiveMaxTokens(config.ModelInfo{ContextWindow: 128000, DefaultMaxTokens: 500}, 100000))
}

func TestRunSubAgent(t *testing.T) {
	const providerID = "test-provider"
	providerCfg := config.ProviderConfig{ID: providerID}

	t.Run("happy path", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent := newMockAgent(providerID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			assert.Equal(t, "do something", call.Prompt)
			assert.Equal(t, int64(4096), call.MaxOutputTokens)
			return agentResultWithText("done"), nil
		})

		resp, err := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "do something",
			SessionTitle:   "Test Session",
		})
		require.NoError(t, err)
		assert.Equal(t, "done", resp.Content)
		assert.False(t, resp.IsError)
	})

	t.Run("propagates parent RunID to sub-agent call", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		var gotRunID string
		agent := newMockAgent(providerID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			gotRunID = call.RunID
			return agentResultWithText("done"), nil
		})

		ctx := WithRunID(t.Context(), "run-123")
		_, err = coord.runSubAgent(ctx, subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "do something",
			SessionTitle:   "Test Session",
		})
		require.NoError(t, err)
		assert.Equal(t, "run-123", gotRunID)
	})

	t.Run("cost update failure preserves output", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		agent := newMockAgent(providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return agentResultWithText("output before cost failure"), nil
		})

		resp, err := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      "missing-parent-session",
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})
		require.NoError(t, err)
		assert.False(t, resp.IsError)
		assert.Equal(t, "output before cost failure", resp.Content)
	})

	t.Run("response with text returns it", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent := newMockAgent(providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return agentResultWithText("the answer"), nil
		})

		resp, err := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})
		require.NoError(t, err)
		assert.False(t, resp.IsError)
		assert.Equal(t, "the answer", resp.Content)
	})

	t.Run("nil result returns error response", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent := newMockAgent(providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return nil, nil
		})

		resp, err := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})
		require.NoError(t, err)
		assert.True(t, resp.IsError)
		assert.Equal(t, "Sub-agent completed but produced no text output.", resp.Content)
	})

	t.Run("empty result returns error response", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent := newMockAgent(providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return &fantasy.AgentResult{}, nil
		})

		resp, err := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})
		require.NoError(t, err)
		assert.True(t, resp.IsError)
		assert.Equal(t, "Sub-agent completed but produced no text output.", resp.Content)
	})

	t.Run("session creation failure with canceled context", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent := newMockAgent(providerID, 4096, nil)

		// Use a canceled context to trigger CreateTaskSession failure.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err = coord.runSubAgent(ctx, subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})
		require.Error(t, err)
	})

	t.Run("provider not configured", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		// Agent references a provider that doesn't exist in config.
		agent := newMockAgent("unknown-provider", 4096, nil)

		_, err = coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "model provider not configured")
	})

	t.Run("agent run error returns error response", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent := newMockAgent(providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return nil, errors.New("provider request failed")
		})

		resp, err := coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})
		// runSubAgent returns (errorResponse, nil) when agent.Run fails — not a Go error.
		require.NoError(t, err)
		assert.True(t, resp.IsError)
		assert.Equal(t, "Failed to generate response: provider request failed", resp.Content)
	})

	t.Run("session setup callback is invoked", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		var setupCalledWith string
		agent := newMockAgent(providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
			return agentResultWithText("ok"), nil
		})

		_, err = coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
			SessionSetup: func(sessionID string) {
				setupCalledWith = sessionID
			},
		})
		require.NoError(t, err)
		assert.NotEmpty(t, setupCalledWith, "SessionSetup should have been called")
	})

	t.Run("cost propagation to parent session", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, providerCfg)

		parentSession, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		agent := newMockAgent(providerID, 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
			// Simulate the agent incurring cost by updating the child session.
			childSession, err := env.sessions.Get(ctx, call.SessionID)
			if err != nil {
				return nil, err
			}
			childSession.Cost = 0.05
			_, err = env.sessions.Save(ctx, childSession)
			if err != nil {
				return nil, err
			}
			return agentResultWithText("ok"), nil
		})

		_, err = coord.runSubAgent(t.Context(), subAgentParams{
			Agent:          agent,
			SessionID:      parentSession.ID,
			AgentMessageID: "msg-1",
			ToolCallID:     "call-1",
			Prompt:         "test",
			SessionTitle:   "Test",
		})
		require.NoError(t, err)

		updated, err := env.sessions.Get(t.Context(), parentSession.ID)
		require.NoError(t, err)
		assert.InDelta(t, 0.05, updated.Cost, 1e-9)
	})
}

func TestUpdateParentSessionCost(t *testing.T) {
	t.Run("accumulates cost correctly", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		child, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child")
		require.NoError(t, err)

		// Set child cost.
		child.Cost = 0.10
		_, err = env.sessions.Save(t.Context(), child)
		require.NoError(t, err)

		err = coord.updateParentSessionCost(t.Context(), child.ID, parent.ID)
		require.NoError(t, err)

		updated, err := env.sessions.Get(t.Context(), parent.ID)
		require.NoError(t, err)
		assert.InDelta(t, 0.10, updated.Cost, 1e-9)
	})

	t.Run("accumulates multiple child costs", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		child1, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child1")
		require.NoError(t, err)
		child1.Cost = 0.05
		_, err = env.sessions.Save(t.Context(), child1)
		require.NoError(t, err)

		child2, err := env.sessions.CreateTaskSession(t.Context(), "tool-2", parent.ID, "Child2")
		require.NoError(t, err)
		child2.Cost = 0.03
		_, err = env.sessions.Save(t.Context(), child2)
		require.NoError(t, err)

		err = coord.updateParentSessionCost(t.Context(), child1.ID, parent.ID)
		require.NoError(t, err)
		err = coord.updateParentSessionCost(t.Context(), child2.ID, parent.ID)
		require.NoError(t, err)

		updated, err := env.sessions.Get(t.Context(), parent.ID)
		require.NoError(t, err)
		assert.InDelta(t, 0.08, updated.Cost, 1e-9)
	})

	t.Run("child session not found", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)

		err = coord.updateParentSessionCost(t.Context(), "non-existent", parent.ID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get child session")
	})

	t.Run("parent session not found", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		child, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child")
		require.NoError(t, err)

		err = coord.updateParentSessionCost(t.Context(), child.ID, "non-existent")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get parent session")
	})

	t.Run("zero cost handled correctly", func(t *testing.T) {
		env := testEnv(t)
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		coord := &coordinator{cfg: cfg, sessions: env.sessions}

		parent, err := env.sessions.Create(t.Context(), "Parent")
		require.NoError(t, err)
		child, err := env.sessions.CreateTaskSession(t.Context(), "tool-1", parent.ID, "Child")
		require.NoError(t, err)

		err = coord.updateParentSessionCost(t.Context(), child.ID, parent.ID)
		require.NoError(t, err)

		updated, err := env.sessions.Get(t.Context(), parent.ID)
		require.NoError(t, err)
		assert.InDelta(t, 0.0, updated.Cost, 1e-9)
	})
}

// NOTE: The provider-specific option-routing tests (anthropic/bedrock/
// openaicompat reasoning_effort) were removed when getProviderOptions was
// simplified to a flat OpenAI-only return (see coordinator.go). Provider
// keys like anthropic.Name no longer exist in this codebase.

// TestUndoConversationOnly covers the case where the user asks a question
// (a chat turn) without the agent changing any files. No git snapshot is
// captured for such a turn, yet ctrl+b must still roll back the conversation
// by deleting the last turn's messages — without needing a git restore.
func TestUndoConversationOnly(t *testing.T) {
	t.Parallel()
	const providerID = "test-provider"
	providerCfg := config.ProviderConfig{ID: providerID}

	env := testEnv(t)
	// A non-git working dir means the snapshotter has no checkpoint, so
	// Undo must fall back to deleting the conversation only.
	coord := newTestCoordinator(t, env, providerID, providerCfg)
	coord.history = env.history
	coord.snapshotter = undo.NewSnapshotter(t.TempDir(), t.TempDir(), env.messages, 0)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "chat")
	require.NoError(t, err)

	// Turn 1: a user question and an assistant answer.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "what is 2+2?"}},
	})
	require.NoError(t, err)
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "4"}},
	})
	require.NoError(t, err)

	// Turn 2: another question and answer — this is the turn we undo.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "what is 3+3?"}},
	})
	require.NoError(t, err)
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "6"}},
	})
	require.NoError(t, err)

	// Undo the last (conversation-only) turn.
	require.NoError(t, coord.Undo(ctx, sess.ID, ""))

	// Only turn 1 should remain.
	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2, "undo should delete the last turn's messages only")
	require.Equal(t, message.User, msgs[0].Role)
	require.Equal(t, message.Assistant, msgs[1].Role)

	users, err := env.messages.ListUserMessages(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, users, 1, "only the first turn's user message should survive")

	// A session with no messages at all has nothing to undo.
	emptySess, err := env.sessions.Create(ctx, "empty")
	require.NoError(t, err)
	require.ErrorIs(t, coord.Undo(ctx, emptySess.ID, ""), ErrNothingToUndo)
}

// TestUndoRefusedWhileRunInFlight verifies undo refuses to run while any
// session in the same working directory still has a run in flight. The
// restore is whole-worktree (git reset --hard + checkout-index + clean), so
// running it meanwhile would revert a sibling session's files and commits.
func TestUndoRefusedWhileRunInFlight(t *testing.T) {
	t.Parallel()
	const providerID = "test-provider"
	providerCfg := config.ProviderConfig{ID: providerID}

	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, providerCfg)
	coord.history = env.history
	coord.snapshotter = undo.NewSnapshotter(t.TempDir(), t.TempDir(), env.messages, 0)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "chat")
	require.NoError(t, err)

	agent := newMockAgent(providerID, 4096, nil)
	// A sibling session is running in the same directory.
	agent.activeIDs = []string{"sibling-session"}
	coord.currentAgent = agent
	require.ErrorIs(t, coord.Undo(ctx, sess.ID, ""), ErrUndoConcurrentSession)

	// And nothing is rolled back while the guard holds.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "what is 2+2?"}},
	})
	require.NoError(t, err)
	require.ErrorIs(t, coord.Undo(ctx, sess.ID, ""), ErrUndoConcurrentSession)
	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 1, "a refused undo must not delete messages")

	// Once every run finished the guard lets the undo through (this session has
	// no checkpoint and a user message, so the rollback itself proceeds).
	agent.activeIDs = nil
	require.NoError(t, coord.Undo(ctx, sess.ID, ""))
	msgs, err = env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Empty(t, msgs, "undo should delete the turn's messages once unblocked")
}

// TestUndoPurgesNestedSessionAndReadFiles verifies that undoing a
// conversation-only turn (e.g. one that ran a nested sub-agent such as
// agentic_fetch) also removes the orphaned rows it leaves behind: the nested
// tool sub-agent session (which lives under its own session ID and is not
// part of the main message list) and the "recently read files" tracker for
// the main session.
func TestUndoPurgesNestedSessionAndReadFiles(t *testing.T) {
	t.Parallel()
	const providerID = "test-provider"
	providerCfg := config.ProviderConfig{ID: providerID}

	env := testEnv(t)
	coord := newTestCoordinator(t, env, providerID, providerCfg)
	coord.history = env.history
	coord.snapshotter = undo.NewSnapshotter(t.TempDir(), t.TempDir(), env.messages, 0)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "chat")
	require.NoError(t, err)

	// Turn 1: a plain question and answer that must survive the undo.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "what is 2+2?"}},
	})
	require.NoError(t, err)
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "4"}},
	})
	require.NoError(t, err)

	// Turn 2: the user prompt (the undo anchor) plus an assistant message
	// that carries a tool call. agentic_fetch and other tool sub-agents
	// spawn a nested session keyed by "<messageID>$$<toolCallID>".
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "fetch the weather"}},
	})
	require.NoError(t, err)
	const toolCallID = "call-fetch-1"
	assistantMsg, err := env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: "fetching..."},
			message.ToolCall{ID: toolCallID, Name: "agentic_fetch", Finished: true},
		},
	})
	require.NoError(t, err)

	// The nested sub-agent session the tool call would have created.
	nestedID := env.sessions.CreateAgentToolSessionID(assistantMsg.ID, toolCallID)
	_, err = env.sessions.CreateTaskSession(ctx, nestedID, sess.ID, "agentic_fetch analysis")
	require.NoError(t, err)
	// Give the nested session its own message so we can prove the cascade
	// deletes it too.
	_, err = env.messages.Create(ctx, nestedID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "analysis result"}},
	})
	require.NoError(t, err)

	// Read-files tracker rows: one for the main session, one for the nested
	// session (to prove the session.Delete cascade clears its read_files too).
	require.NoError(t, env.queries.RecordFileRead(ctx, db.RecordFileReadParams{
		SessionID: sess.ID, Path: "/project/main.go", PathKey: "/project/main.go",
	}))
	require.NoError(t, env.queries.RecordFileRead(ctx, db.RecordFileReadParams{
		SessionID: nestedID, Path: "/tmp/fetched-page.html", PathKey: "/tmp/fetched-page.html",
	}))

	// Sanity: both sessions and both read_files rows exist before undo.
	require.NotEmpty(t, mustListReadFiles(t, ctx, env, sess.ID), "main read_files should exist pre-undo")
	_, err = env.sessions.Get(ctx, nestedID)
	require.NoError(t, err, "nested session should exist pre-undo")

	// Undo the last (conversation-only) turn.
	require.NoError(t, coord.Undo(ctx, sess.ID, ""))

	// Only turn 1 should remain in the main session.
	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2, "undo should delete the last turn's messages only")
	require.Equal(t, message.User, msgs[0].Role)
	require.Equal(t, message.Assistant, msgs[1].Role)

	// The nested tool sub-agent session must be gone.
	_, err = env.sessions.Get(ctx, nestedID)
	require.ErrorIs(t, err, sql.ErrNoRows, "nested session should be purged by undo")

	// The main session's read_files rows written by the undone turn must be
	// cleared (reads from earlier turns, if any, survive).
	require.Empty(t, mustListReadFiles(t, ctx, env, sess.ID),
		"main session read_files should be cleared after undo")

	// The nested session's read_files must also be gone (session.Delete cascade).
	require.Empty(t, mustListReadFiles(t, ctx, env, nestedID),
		"nested session read_files should be cleared after undo")
}

func mustListReadFiles(t *testing.T, ctx context.Context, env fakeEnv, sessionID string) []db.ReadFile {
	t.Helper()
	rows, err := env.queries.ListSessionReadFiles(ctx, sessionID)
	require.NoError(t, err)
	return rows
}
