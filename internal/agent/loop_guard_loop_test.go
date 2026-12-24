package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// repeatedStepModel replays the same assistant output and the same tool call on
// every step, which is the verbatim self-repetition shape seen in the
// 2026-12-09 field log. It stops on its own after maxSteps so a broken guard
// fails the assertion instead of running to the step cap.
type repeatedStepModel struct {
	mu        sync.Mutex
	steps     int
	maxSteps  int
	varyInput bool
	silent    bool
	// nudgeMarker, when set, records the step indexes whose wire request
	// contained the marker (nudges are wire-only, so this is the only place
	// they can be observed from a test).
	nudgeMarker string
	nudgeSteps  []int
	// answerOnNudge ends the run with text instead of repeating when the
	// marker is seen, so a resumed turn can prove the correction arrived.
	answerOnNudge bool
	answered      bool
}

func (m *repeatedStepModel) nudgeSeen() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.nudgeSteps...)
}

func (m *repeatedStepModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	m.mu.Lock()
	n := m.steps
	m.steps++
	m.mu.Unlock()
	if m.nudgeMarker != "" && requestHasText(req, m.nudgeMarker) {
		m.mu.Lock()
		m.nudgeSteps = append(m.nudgeSteps, n)
		m.mu.Unlock()
		if m.answerOnNudge {
			m.mu.Lock()
			m.answered = true
			m.mu.Unlock()
			if h.ToolCall != nil {
				if err := h.ToolCall(llm.ToolCallContent{
					ToolCallID: fmt.Sprintf("call-%d-changed", n+1),
					ToolName:   tools.ViewToolName,
					Input:      json.RawMessage(`{"file_path":"changed.txt"}`),
				}); err != nil {
					return err
				}
			}
			if h.StepFinish != nil {
				return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
			}
			return nil
		}
	}
	m.mu.Lock()
	answered := m.answered
	m.mu.Unlock()
	if answered {
		return finishWithText(h, "changed approach")
	}
	if n >= m.maxSteps {
		return finishWithText(h, "stop")
	}
	if !m.silent && h.ReasoningDelta != nil {
		if err := h.ReasoningDelta("", strings.Repeat("I need to read the same file again. ", 16)); err != nil {
			return err
		}
	}
	if !m.silent && h.TextDelta != nil {
		if err := h.TextDelta("", strings.Repeat("Reading the same file again. ", 16)); err != nil {
			return err
		}
	}
	if h.ToolCall != nil {
		input := json.RawMessage(`{"file_path":"x.txt"}`)
		if m.varyInput {
			input = json.RawMessage(fmt.Sprintf(`{"file_path":"x.txt","offset":%d}`, n))
		}
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: fmt.Sprintf("call-%d", n+1),
			ToolName:   tools.ViewToolName,
			Input:      input,
		}); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

func newRepeatedStepAgent(t *testing.T, env fakeEnv, executions *atomic.Int32, maxSteps int, varyInput, silent bool) *sessionAgent {
	t.Helper()
	model := &repeatedStepModel{maxSteps: maxSteps, varyInput: varyInput, silent: silent}
	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			executions.Add(1)
			return fantasy.NewTextResponse("file content"), nil
		},
	)
	return testSessionAgent(env, model, model, "system", view).(*sessionAgent)
}

func TestLoopGuardStopsRepeatedAssistantOutput(t *testing.T) {
	env := testEnv(t)
	var executions atomic.Int32
	sa := newRepeatedStepAgent(t, env, &executions, 8, true, false)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "read x.txt",
		MaxOutputTokens: 1000,
	})
	require.Error(t, err, "the repeated output must end the turn with a degradation error")
	require.Contains(t, err.Error(), "output degradation")
	require.Equal(t, int32(1), executions.Load(),
		"the repeated step must be discarded before its tools run")
}

func TestLoopGuardStopsRepeatedToolInput(t *testing.T) {
	env := testEnv(t)
	var executions atomic.Int32
	sa := newRepeatedStepAgent(t, env, &executions, 8, false, true)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "read x.txt",
		MaxOutputTokens: 1000,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "repetition_guard")
	require.Equal(t, int32(loopGuardRepeatLimit), executions.Load(),
		"an identical tool call must end the turn on the third consecutive step")
}

func TestLoopGuardNudgesBeforeRepeatedToolInputStop(t *testing.T) {
	env := testEnv(t)
	var executions atomic.Int32
	model := &repeatedStepModel{
		maxSteps:    8,
		silent:      true,
		nudgeMarker: "You have called the same tool with the same arguments",
	}
	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			executions.Add(1)
			return fantasy.NewTextResponse("file content"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", view).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "read x.txt",
		MaxOutputTokens: 1000,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "repetition_guard")
	require.Equal(t, int32(loopGuardRepeatLimit), executions.Load())
	require.Equal(t, []int{loopGuardRepeatNudgeAt}, model.nudgeSeen(),
		"the warning must reach the step after the second identical call")
}

func TestLoopGuardExplainsRepetitionStopOnResume(t *testing.T) {
	env := testEnv(t)
	var executions atomic.Int32
	model := &repeatedStepModel{
		maxSteps:      8,
		silent:        true,
		nudgeMarker:   "The previous turn ended because you called the same tool",
		answerOnNudge: true,
	}
	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			executions.Add(1)
			return fantasy.NewTextResponse("file content"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", view).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "read x.txt",
		MaxOutputTokens: 1000,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "repetition_guard")
	executions.Store(0)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "continue",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), executions.Load(),
		"the resumed turn must change the tool input instead of repeating the call")
	require.Equal(t, []int{loopGuardRepeatLimit}, model.nudgeSeen(),
		"the first request of the resumed turn must carry the explanation")
}

func TestLoopGuardPersistsAcrossTurns(t *testing.T) {
	env := testEnv(t)
	var executions atomic.Int32
	sa := newRepeatedStepAgent(t, env, &executions, 20, true, false)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "read x.txt",
		MaxOutputTokens: 1000,
	})
	require.Error(t, err)
	require.Equal(t, int32(1), executions.Load(),
		"only the first step's tools may run before the duplicate is discarded")

	executions.Store(0)
	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "continue",
		MaxOutputTokens: 1000,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "output degradation")
	require.Equal(t, int32(0), executions.Load(),
		"the persisted window must catch the repeat before any tool runs in the new turn")
}

type noWriteSpinModel struct {
	mu       sync.Mutex
	steps    int
	maxSteps int
}

func (m *noWriteSpinModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	m.mu.Lock()
	n := m.steps
	m.steps++
	m.mu.Unlock()
	if n >= m.maxSteps {
		return finishWithText(h, "stop")
	}
	if h.ToolCall != nil {
		name := tools.ViewToolName
		input := json.RawMessage(fmt.Sprintf(`{"file_path":"x.txt","offset":%d}`, n))
		if n == 0 {
			name = tools.WriteToolName
			input = json.RawMessage(`{"file_path":"x.txt","content":"a"}`)
		}
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: fmt.Sprintf("call-%d", n+1),
			ToolName:   name,
			Input:      input,
		}); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

func TestNoWriteProgressGuardStopsReadOnlySpin(t *testing.T) {
	env := testEnv(t)
	var views, writes atomic.Int32
	model := &noWriteSpinModel{maxSteps: defaultNoWriteHardStopAfter + 5}
	writeTool := fantasy.NewAgentTool(
		tools.WriteToolName,
		"test write",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			writes.Add(1)
			return fantasy.NewTextResponse("written"), nil
		},
	)
	viewTool := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			views.Add(1)
			return fantasy.NewTextResponse("file content"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", writeTool, viewTool).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "edit then verify",
		MaxOutputTokens: 1000,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no_progress_guard")
	require.Equal(t, int32(1), writes.Load(), "the run must have written exactly once")
	require.Equal(t, int32(defaultNoWriteHardStopAfter+1), views.Load(),
		"the gate must stop the run after the configured number of read-only steps")
}

type recoveringStepModel struct {
	mu    sync.Mutex
	steps int
}

func (m *recoveringStepModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	m.mu.Lock()
	n := m.steps
	m.steps++
	m.mu.Unlock()
	if n >= 3 {
		return finishWithText(h, "done")
	}
	if h.TextDelta != nil {
		text := strings.Repeat("Reading the same file again. ", 16)
		if n == 2 {
			text = strings.Repeat("The file is already understood; acting now. ", 16)
		}
		if err := h.TextDelta("", text); err != nil {
			return err
		}
	}
	if h.ToolCall != nil {
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: fmt.Sprintf("call-%d", n+1),
			ToolName:   tools.ViewToolName,
			Input:      json.RawMessage(fmt.Sprintf(`{"file_path":"x.txt","offset":%d}`, n)),
		}); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

type todoReadOnlyModel struct {
	mu       sync.Mutex
	steps    int
	maxSteps int
}

func (m *todoReadOnlyModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	m.mu.Lock()
	n := m.steps
	m.steps++
	m.mu.Unlock()
	if n >= m.maxSteps {
		return finishWithText(h, "investigation complete")
	}
	name := tools.ViewToolName
	input := json.RawMessage(fmt.Sprintf(`{"file_path":"x.txt","offset":%d}`, n))
	if n == 0 {
		name = tools.TodosToolName
		input = json.RawMessage(`{"todos":[{"content":"investigate the logs","status":"pending"}]}`)
	}
	if h.ToolCall != nil {
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: fmt.Sprintf("call-%d", n+1),
			ToolName:   name,
			Input:      input,
		}); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

func TestNoWriteGuardIgnoresIncompleteTodosOnReadOnlyTask(t *testing.T) {
	env := testEnv(t)
	var views atomic.Int32
	const maxSteps = defaultNoWriteHardStopAfter - 5
	model := &todoReadOnlyModel{maxSteps: maxSteps}
	viewTool := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			views.Add(1)
			return fantasy.NewTextResponse("file content"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", tools.NewTodosTool(env.sessions), viewTool).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "investigate the logs",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err, "a read-only task with an unfinished todo list must not trip the no-write gate")
	require.Equal(t, int32(maxSteps-1), views.Load())
	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, updated.Todos, 1, "the todo list must still exist and stay unfinished")
}

type bashAfterWriteModel struct {
	mu             sync.Mutex
	steps          int
	maxSteps       int
	delay          time.Duration
	finalNudgeSeen bool
}

func (m *bashAfterWriteModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	if requestHasText(req, "verification budget is exhausted") {
		m.mu.Lock()
		m.finalNudgeSeen = true
		m.mu.Unlock()
	}
	if m.delay > 0 {
		time.Sleep(m.delay)
	}
	m.mu.Lock()
	n := m.steps
	m.steps++
	m.mu.Unlock()
	if n >= m.maxSteps {
		return finishWithText(h, "done")
	}
	name := tools.BashToolName
	input := json.RawMessage(fmt.Sprintf(`{"description":"verify","command":"echo step-%d"}`, n))
	if n == 0 {
		name = tools.WriteToolName
		input = json.RawMessage(`{"file_path":"x.txt","content":"a"}`)
	}
	if h.ToolCall != nil {
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: fmt.Sprintf("call-%d", n+1),
			ToolName:   name,
			Input:      input,
		}); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

func TestNoWriteGuardResetsWhenBashChangesWorkspace(t *testing.T) {
	env := testEnv(t)
	var bashes atomic.Int32
	model := &bashAfterWriteModel{maxSteps: 25}
	writeTool := fantasy.NewAgentTool(
		tools.WriteToolName,
		"test write",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("written"), nil
		},
	)
	bashTool := fantasy.NewAgentTool(
		tools.BashToolName,
		"test bash",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			bashes.Add(1)
			return fantasy.NewTextResponse("ok"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", writeTool, bashTool).(*sessionAgent)
	var fingerprintCalls atomic.Int32
	sa.fingerprintWorkspace = func(context.Context, string) (string, bool) {
		n := fingerprintCalls.Add(1)
		switch {
		case n >= 11:
			return "fp-a", true
		case n >= 6:
			return "fp-b", true
		default:
			return "fp-a", true
		}
	}

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "fix and verify",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err, "bash steps that change the workspace must count as progress")
	require.Equal(t, int32(24), bashes.Load(), "every bash step must run; the guard must not stop the run")
}

func TestNoWriteGuardTimeBudgetExcludesModelGeneration(t *testing.T) {
	env := testEnv(t)
	var bashes atomic.Int32
	model := &bashAfterWriteModel{maxSteps: 3, delay: 80 * time.Millisecond}
	writeTool := fantasy.NewAgentTool(
		tools.WriteToolName,
		"test write",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("written"), nil
		},
	)
	bashTool := fantasy.NewAgentTool(
		tools.BashToolName,
		"test bash",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			bashes.Add(1)
			return fantasy.NewTextResponse("ok"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", writeTool, bashTool).(*sessionAgent)
	sa.noWriteTimeBudget = 30 * time.Millisecond

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "fix and verify",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err, "model generation time must not consume the no-write time budget")
	require.Equal(t, int32(2), bashes.Load(), "both verification steps must run")
	model.mu.Lock()
	finalNudgeSeen := model.finalNudgeSeen
	model.mu.Unlock()
	require.False(t, finalNudgeSeen, "slow thinking alone must not trigger the final-summary nudge")
}

func TestNoWriteGuardTimeBudgetStopsIdleGaps(t *testing.T) {
	env := testEnv(t)
	var bashes atomic.Int32
	model := &bashAfterWriteModel{maxSteps: 100}
	writeTool := fantasy.NewAgentTool(
		tools.WriteToolName,
		"test write",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("written"), nil
		},
	)
	bashTool := fantasy.NewAgentTool(
		tools.BashToolName,
		"test bash",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			bashes.Add(1)
			return fantasy.NewTextResponse("ok"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", writeTool, bashTool).(*sessionAgent)
	sa.noWriteTimeBudget = 20 * time.Millisecond
	sa.fingerprintWorkspace = func(context.Context, string) (string, bool) {
		time.Sleep(40 * time.Millisecond)
		return "", false
	}

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "fix and verify",
		MaxOutputTokens: 1000,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no_progress_guard")
	require.LessOrEqual(t, bashes.Load(), int32(10),
		"the idle time budget must stop the spin long before the 30-step hard stop")
}

func TestNoWriteGuardTimeBudgetExcludesToolExecution(t *testing.T) {
	env := testEnv(t)
	var bashes atomic.Int32
	model := &bashAfterWriteModel{maxSteps: 2}
	writeTool := fantasy.NewAgentTool(
		tools.WriteToolName,
		"test write",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("written"), nil
		},
	)
	bashTool := fantasy.NewAgentTool(
		tools.BashToolName,
		"test bash",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			bashes.Add(1)
			time.Sleep(1 * time.Second)
			return fantasy.NewTextResponse("ok"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", writeTool, bashTool).(*sessionAgent)
	sa.noWriteTimeBudget = 200 * time.Millisecond

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "fix and verify",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), bashes.Load())
	model.mu.Lock()
	finalNudgeSeen := model.finalNudgeSeen
	model.mu.Unlock()
	require.False(t, finalNudgeSeen, "time spent inside a long tool must not count as idle spin")
}

type jobWaitThenReadModel struct {
	mu             sync.Mutex
	steps          int
	polls          int
	finalNudgeSeen bool
}

func (m *jobWaitThenReadModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	if requestHasText(req, "verification budget is exhausted") {
		m.mu.Lock()
		m.finalNudgeSeen = true
		m.mu.Unlock()
	}
	m.mu.Lock()
	n := m.steps
	m.steps++
	m.mu.Unlock()

	var name string
	var input json.RawMessage
	switch {
	case n == 0:
		name = tools.WriteToolName
		input = json.RawMessage(`{"file_path":"x.txt","content":"a"}`)
	case n <= m.polls:
		name = tools.JobOutputToolName
		input = json.RawMessage(fmt.Sprintf(`{"shell_id":"sh-1","wait":true,"timeout_seconds":%d}`, n))
	case n == m.polls+1:
		name = tools.ViewToolName
		input = json.RawMessage(`{"file_path":"x.txt"}`)
	default:
		return finishWithText(h, "done")
	}
	if h.ToolCall != nil {
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: fmt.Sprintf("call-%d", n+1),
			ToolName:   name,
			Input:      input,
		}); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

func TestNoWriteGuardTimeBudgetExcludesPendingJobWaits(t *testing.T) {
	env := testEnv(t)
	var polls, views atomic.Int32
	model := &jobWaitThenReadModel{polls: 3}
	writeTool := fantasy.NewAgentTool(
		tools.WriteToolName,
		"test write",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("written"), nil
		},
	)
	jobTool := fantasy.NewAgentTool(
		tools.JobOutputToolName,
		"test job output",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			polls.Add(1)
			time.Sleep(100 * time.Millisecond)
			return fantasy.NewTextResponse("Status: running\nshell_id=sh-1"), nil
		},
	)
	viewTool := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			views.Add(1)
			return fantasy.NewTextResponse("file content"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", writeTool, jobTool, viewTool).(*sessionAgent)
	sa.noWriteTimeBudget = 200 * time.Millisecond

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "fix then wait for the build",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)
	require.Equal(t, int32(3), polls.Load())
	require.Equal(t, int32(1), views.Load(), "the read-only step after the wait must still run")
	model.mu.Lock()
	finalNudgeSeen := model.finalNudgeSeen
	model.mu.Unlock()
	require.False(t, finalNudgeSeen, "a background-job wait must not consume the no-write time budget")
}

func TestLoopGuardCorrectionRecovers(t *testing.T) {
	env := testEnv(t)
	var executions atomic.Int32
	model := &recoveringStepModel{}
	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			executions.Add(1)
			return fantasy.NewTextResponse("file content"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", view).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "read x.txt",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err, "a model that changes its output after the correction must continue")
	require.Equal(t, int32(2), executions.Load(),
		"the duplicate step's tools must be skipped, the first and recovered steps must run")
}
