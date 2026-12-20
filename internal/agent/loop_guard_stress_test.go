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

// stressStep is one replayed model step: the assistant output plus the tool
// batch the degraded model kept emitting in the 2026-12-09 field logs.
type stressStep struct {
	reasoning string
	text      string
	calls     []llm.ToolCallContent
}

type stressScript struct {
	maxSteps int
	step     func(n int) stressStep
}

// stressModel replays a stressScript and records what the loop actually sent
// to the provider, so the test can report prompt growth and nudge injection.
type stressModel struct {
	mu                sync.Mutex
	script            stressScript
	steps             int
	toolRequests      int
	summarizeRequests int
	promptBytes       []int
	nudgeHits         int
	nudgeMarker       string
}

func (m *stressModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		m.mu.Lock()
		m.summarizeRequests++
		m.mu.Unlock()
		return finishWithText(h, "analysis summary")
	}
	m.mu.Lock()
	n := m.steps
	m.steps++
	m.toolRequests++
	m.promptBytes = append(m.promptBytes, promptApproxBytes(req))
	if m.nudgeMarker != "" && requestHasText(req, m.nudgeMarker) {
		m.nudgeHits++
	}
	m.mu.Unlock()
	if n >= m.script.maxSteps {
		return finishWithText(h, "done")
	}
	s := m.script.step(n)
	if h.ReasoningDelta != nil && s.reasoning != "" {
		if err := h.ReasoningDelta("", s.reasoning); err != nil {
			return err
		}
	}
	if h.TextDelta != nil && s.text != "" {
		if err := h.TextDelta("", s.text); err != nil {
			return err
		}
	}
	for _, c := range s.calls {
		if h.ToolCall != nil {
			if err := h.ToolCall(c); err != nil {
				return err
			}
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

func stressParagraph(tag string, sections int) string {
	var b strings.Builder
	for i := 0; i < sections; i++ {
		fmt.Fprintf(&b, "Section %s %d examines module %d, records decision %d and checks component %d before the next action; ", tag, i, (i*37)%1009, (i*71)%1013, (i*91)%1019)
	}
	return b.String()
}

func promptApproxBytes(req *llm.Request) int {
	n := 0
	for _, msg := range req.Messages {
		n += len(msg.RawText) + len(msg.Reasoning)
		for _, p := range msg.Content {
			n += len(p.Text)
		}
		for _, tc := range msg.ToolCalls {
			n += len(tc.Name) + len(tc.Input)
		}
	}
	return n
}

func requestHasText(req *llm.Request, marker string) bool {
	for _, msg := range req.Messages {
		if strings.Contains(msg.RawText, marker) || strings.Contains(msg.Reasoning, marker) {
			return true
		}
		for _, p := range msg.Content {
			if strings.Contains(p.Text, marker) {
				return true
			}
		}
	}
	return false
}

type stressCounters struct {
	views  atomic.Int32
	bash   atomic.Int32
	recall atomic.Int32
	writes atomic.Int32
}

func (c *stressCounters) total() int32 {
	return c.views.Load() + c.bash.Load() + c.recall.Load() + c.writes.Load()
}

func stressTool(name string, c *stressCounters, result string) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		name,
		"stress fake",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			switch name {
			case tools.ViewToolName:
				c.views.Add(1)
			case tools.BashToolName:
				c.bash.Add(1)
			case RecallToolName:
				c.recall.Add(1)
			case tools.WriteToolName:
				c.writes.Add(1)
			}
			return fantasy.NewTextResponse(result), nil
		},
	)
}

func newStressAgent(t *testing.T, model *stressModel, c *stressCounters) (*sessionAgent, string) {
	t.Helper()
	env := testEnv(t)
	sa := testSessionAgent(env, model, model, "system",
		stressTool(tools.ViewToolName, c, strings.Repeat("file line\n", 40)),
		stressTool(tools.BashToolName, c, "build ok\n"),
		stressTool(RecallToolName, c, strings.Repeat("archived recall result line\n", 40)),
		stressTool(tools.WriteToolName, c, "written"),
	).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "stress-session")
	require.NoError(t, err)
	return sa, sess.ID
}

func runStressTurn(t *testing.T, sa *sessionAgent, sessionID, prompt string) error {
	t.Helper()
	start := time.Now()
	_, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sessionID,
		Prompt:          prompt,
		MaxOutputTokens: 1000,
	})
	t.Logf("turn finished in %s err=%v", time.Since(start).Round(time.Millisecond), err)
	return err
}

func maxInt(xs []int) int {
	m := 0
	for _, x := range xs {
		if x > m {
			m = x
		}
	}
	return m
}

// TestStressStep5Replay replays ab9ece64: identical 6.4 KB reasoning and a
// 5-call batch (bash + view×4) whose view offsets change every step, so the
// old tool+input+output hash never repeated. The new guard must discard the
// second step before its tools run and stop within the recovery ladder.
func TestStressStep5Replay(t *testing.T) {
	const stepsInField = 16
	reasoning := stressParagraph("step5-reasoning", 80)
	text := stressParagraph("step5-summary", 40)
	model := &stressModel{
		script: stressScript{
			maxSteps: stepsInField,
			step: func(n int) stressStep {
				calls := []llm.ToolCallContent{{
					ToolCallID: fmt.Sprintf("bash-%d", n+1),
					ToolName:   tools.BashToolName,
					Input:      json.RawMessage(`{"command":"go build ./... && git status --short"}`),
				}}
				for i := 0; i < 4; i++ {
					calls = append(calls, llm.ToolCallContent{
						ToolCallID: fmt.Sprintf("view-%d-%d", n+1, i),
						ToolName:   tools.ViewToolName,
						Input:      json.RawMessage(fmt.Sprintf(`{"file_path":"src/app.go","offset":%d}`, n*200+i*20)),
					})
				}
				return stressStep{reasoning: reasoning, text: text, calls: calls}
			},
		},
		nudgeMarker: "repeated the exact same reasoning/output",
	}
	var c stressCounters
	sa, sid := newStressAgent(t, model, &c)

	err := runStressTurn(t, sa, sid, "fix the build")

	require.Error(t, err)
	require.Contains(t, err.Error(), "output degradation")
	require.Equal(t, int32(5), c.total(), "only the first step's five tools may execute")
	require.Equal(t, int32(1), c.bash.Load())
	require.Equal(t, int32(4), c.views.Load())
	require.GreaterOrEqual(t, model.nudgeHits, 1, "the corrective nudge must reach the model")
	t.Logf("STRESS step-5 replay: model_steps=%d (field %d), tools_executed=%d (field ~%d), nudge_requests=%d, max_prompt_bytes=%d, summarize_calls=%d",
		model.steps, stepsInField, c.total(), stepsInField*5, model.nudgeHits, maxInt(model.promptBytes), model.summarizeRequests)
}

// TestStressRecallLoop replays e8bb932e: byte-identical text/reasoning plus a
// recall call with the same 17 B input and a constant 1.2k-token result.
func TestStressRecallLoop(t *testing.T) {
	reasoning := stressParagraph("recall-reasoning", 20)
	text := stressParagraph("recall-summary", 50)
	model := &stressModel{
		script: stressScript{
			maxSteps: 12,
			step: func(_ int) stressStep {
				return stressStep{
					reasoning: reasoning,
					text:      text,
					calls: []llm.ToolCallContent{{
						ToolCallID: "recall-1",
						ToolName:   RecallToolName,
						Input:      json.RawMessage(`{"query":"same"}`),
					}},
				}
			},
		},
		nudgeMarker: "repeated the exact same reasoning/output",
	}
	var c stressCounters
	sa, sid := newStressAgent(t, model, &c)

	err := runStressTurn(t, sa, sid, "continue")

	require.Error(t, err)
	require.Contains(t, err.Error(), "output degradation")
	require.Equal(t, int32(1), c.recall.Load(), "the duplicate recall must never reach the tool")
	t.Logf("STRESS recall loop: model_steps=%d (field 12), recall_executed=%d, nudge_requests=%d, max_prompt_bytes=%d",
		model.steps, c.recall.Load(), model.nudgeHits, maxInt(model.promptBytes))
}

// TestStressCrossTurnReplay checks that the repetition window survives a turn
// boundary: the second turn must be stopped without executing its tool batch.
func TestStressCrossTurnReplay(t *testing.T) {
	reasoning := stressParagraph("cross-turn-reasoning", 80)
	text := stressParagraph("cross-turn-summary", 80)
	script := stressScript{
		maxSteps: 20,
		step: func(n int) stressStep {
			return stressStep{
				reasoning: reasoning,
				text:      text,
				calls: []llm.ToolCallContent{{
					ToolCallID: fmt.Sprintf("call-%d", n),
					ToolName:   tools.ViewToolName,
					Input:      json.RawMessage(fmt.Sprintf(`{"file_path":"x.txt","offset":%d}`, n)),
				}},
			}
		},
	}
	var c stressCounters
	sa, sid := newStressAgent(t, &stressModel{script: script}, &c)

	require.Error(t, runStressTurn(t, sa, sid, "first"))
	firstTools := c.total()
	require.Equal(t, int32(1), firstTools)

	c.views.Store(0)
	// Reuse the same session agent: the signature window is per session and
	// must not reset between turns.
	err := runStressTurn(t, sa, sid, "continue")
	require.Error(t, err)
	require.Contains(t, err.Error(), "output degradation")
	require.Equal(t, int32(0), c.views.Load(), "the persisted window must discard the repeat before any tool runs")
	t.Logf("STRESS cross-turn: turn1_tools=%d turn2_tools=%d", firstTools, c.views.Load())
}

// TestStressNoFalsePositive alternates two distinct outputs (A-B-A-B) and
// near-duplicate boilerplate. Neither is verbatim self-repetition, so the
// guard must not end the turn.
func TestStressNoFalsePositive(t *testing.T) {
	prefix := stressParagraph("boilerplate", 25)
	model := &stressModel{
		script: stressScript{
			maxSteps: 12,
			step: func(n int) stressStep {
				text := prefix + fmt.Sprintf("Step-specific tail %d.", n)
				return stressStep{
					text: text,
					calls: []llm.ToolCallContent{{
						ToolCallID: fmt.Sprintf("view-%d", n),
						ToolName:   tools.ViewToolName,
						Input:      json.RawMessage(fmt.Sprintf(`{"file_path":"f%d.txt"}`, n)),
					}},
				}
			},
		},
	}
	var c stressCounters
	sa, sid := newStressAgent(t, model, &c)

	err := runStressTurn(t, sa, sid, "work")

	require.NoError(t, err, "alternating/near-duplicate outputs must not be treated as a loop")
	require.Equal(t, int32(12), c.views.Load(), "every step must still execute its tool")
	t.Logf("STRESS false-positive: model_steps=%d tools_executed=%d nudge_requests=%d", model.steps, c.views.Load(), model.nudgeHits)
}

// TestStressNoWriteSpin replays the read-only spin shape: one write followed by
// many distinct reads. Only the no-write gate can catch it.
func TestStressNoWriteSpin(t *testing.T) {
	model := &stressModel{
		script: stressScript{
			maxSteps: defaultNoWriteHardStopAfter + 5,
			step: func(n int) stressStep {
				name := tools.ViewToolName
				input := json.RawMessage(fmt.Sprintf(`{"file_path":"x.txt","offset":%d}`, n*40))
				if n == 0 {
					name = tools.WriteToolName
					input = json.RawMessage(`{"file_path":"x.txt","content":"a"}`)
				}
				return stressStep{
					text: fmt.Sprintf("range %d; %s", n, stressParagraph("check", 3)),
					calls: []llm.ToolCallContent{{
						ToolCallID: fmt.Sprintf("call-%d", n),
						ToolName:   name,
						Input:      input,
					}},
				}
			},
		},
		nudgeMarker: "consecutive steps without changing any file",
	}
	var c stressCounters
	sa, sid := newStressAgent(t, model, &c)

	err := runStressTurn(t, sa, sid, "edit then verify")

	require.Error(t, err)
	require.Contains(t, err.Error(), "no_progress_guard")
	require.Equal(t, int32(1), c.writes.Load(), "the run must have written exactly once")
	// The final-summary nudge buys exactly one more tool step before the stop.
	require.Equal(t, int32(defaultNoWriteHardStopAfter+1), c.views.Load())
	require.Equal(t, 1, model.nudgeHits, "the no-write nudge must be injected exactly once")
	t.Logf("STRESS no-write spin: model_steps=%d writes=%d reads=%d nudge_requests=%d",
		model.steps, c.writes.Load(), c.views.Load(), model.nudgeHits)
}

// TestStressReadOnlyTaskNoFalsePositive ensures a legitimate read-only task
// (no write ever) never trips the no-write gate.
func TestStressReadOnlyTaskNoFalsePositive(t *testing.T) {
	model := &stressModel{
		script: stressScript{
			maxSteps: 15,
			step: func(n int) stressStep {
				return stressStep{
					text: fmt.Sprintf("file %d; %s", n, stressParagraph("inspect", 5)),
					calls: []llm.ToolCallContent{{
						ToolCallID: fmt.Sprintf("view-%d", n),
						ToolName:   tools.ViewToolName,
						Input:      json.RawMessage(fmt.Sprintf(`{"file_path":"f%d.txt"}`, n)),
					}},
				}
			},
		},
		nudgeMarker: "consecutive steps without changing any file",
	}
	var c stressCounters
	sa, sid := newStressAgent(t, model, &c)

	err := runStressTurn(t, sa, sid, "inspect only")

	require.NoError(t, err, "a pure read-only task must not be stopped as a spin")
	require.Equal(t, int32(15), c.views.Load())
	require.Equal(t, 0, model.nudgeHits)
	t.Logf("STRESS read-only: model_steps=%d reads=%d nudge_requests=%d", model.steps, c.views.Load(), model.nudgeHits)
}
