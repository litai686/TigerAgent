package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/decision"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	admlog "github.com/tigerAgent/tigerAgent/internal/log"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// decisionScriptModel drives runDecisionTurn with scripted step texts. Only
// decision requests (identified by the contract in the system prompt) are
// recorded/scripted; side requests such as title generation get a fixed reply
// so the assertions stay deterministic.
type decisionScriptModel struct {
	outputs []string

	mu       sync.Mutex
	calls    int
	requests []*llm.Request
}

func (m *decisionScriptModel) Stream(ctx context.Context, req *llm.Request, h llm.Handlers) error {
	if !hasDecisionContract(req) {
		if h.TextDelta != nil {
			return h.TextDelta("", "session title")
		}
		return nil
	}

	m.mu.Lock()
	out := ""
	if m.calls < len(m.outputs) {
		out = m.outputs[m.calls]
	}
	m.calls++
	m.requests = append(m.requests, req)
	m.mu.Unlock()

	if h.TextDelta != nil {
		if err := h.TextDelta("", out); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonStop})
	}
	return nil
}

func (m *decisionScriptModel) captured() []*llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*llm.Request(nil), m.requests...)
}

func hasDecisionContract(req *llm.Request) bool {
	for _, msg := range req.Messages {
		if msg.Role == llm.RoleSystem && strings.Contains(msg.RawText, "[tigerAgent Decision Output Contract]") {
			return true
		}
	}
	return false
}

func systemText(req *llm.Request) string {
	var parts []string
	for _, msg := range req.Messages {
		if msg.Role == llm.RoleSystem {
			parts = append(parts, msg.RawText)
		}
	}
	return strings.Join(parts, "\n")
}

func newDecisionTestAgent(t *testing.T, outputs ...string) (*sessionAgent, fakeEnv, *decisionScriptModel, string) {
	t.Helper()
	env := testEnv(t)
	model := &decisionScriptModel{outputs: outputs}
	sa := testSessionAgent(env, model, model, "base system prompt").(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "decision session")
	require.NoError(t, err)
	return sa, env, model, sess.ID
}

func boolResult(value bool) string {
	if value {
		return `<agent_decision_result>{"type":"bool","value":true,"reason":"ok"}</agent_decision_result>`
	}
	return `<agent_decision_result>{"type":"bool","value":false,"reason":"ok"}</agent_decision_result>`
}

func assistantTexts(t *testing.T, env fakeEnv, sessionID string) []string {
	t.Helper()
	var out []string
	for _, m := range assistantMessages(t, env, sessionID) {
		out = append(out, m.Content().Text)
	}
	return out
}

func assistantMessages(t *testing.T, env fakeEnv, sessionID string) []message.Message {
	t.Helper()
	msgs, err := env.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	var out []message.Message
	for _, m := range msgs {
		if m.Role == message.Assistant {
			out = append(out, m)
		}
	}
	return out
}

// A valid first answer must end the turn after exactly one upstream request:
// no nudge, no retry, no second message.
func TestDecisionTurn_ValidFirstAttemptEndsTurn(t *testing.T) {
	t.Parallel()

	sa, env, model, sid := newDecisionTestAgent(t, boolResult(true))

	res, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sid,
		Prompt:    "是机器人吗",
		Decision:  &decision.Spec{Mode: decision.ModeBool},
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 1, len(res.Steps), "decision turn must run a single step")

	reqs := model.captured()
	require.Len(t, reqs, 1, "a valid answer must not be retried")
	require.Empty(t, reqs[0].Tools, "decision turns must not offer tools")
	require.Contains(t, systemText(reqs[0]), "[tigerAgent Decision Output Contract]")
	require.Contains(t, systemText(reqs[0]), "base system prompt")
	require.NotNil(t, reqs[0].ResponseFormat, "structured_output=auto must request a response schema")
	require.Equal(t, "json_schema", reqs[0].ResponseFormat.Type)
	require.Equal(t, "agent_decision_result", reqs[0].ResponseFormat.JSONSchema.Name)

	// P2: the result is stored as a decision part, and the assistant text no
	// longer carries the raw JSON block.
	msgs := assistantMessages(t, env, sid)
	require.Len(t, msgs, 1)
	part, ok := msgs[0].DecisionContent()
	require.True(t, ok, "assistant message must carry a decision part")
	require.Equal(t, decision.KindBool, part.Kind)
	require.NotNil(t, part.Value)
	require.True(t, *part.Value)
	require.Contains(t, part.Raw, `"type":"bool"`)
	require.Equal(t, "", msgs[0].Content().Text, "result JSON must not stay in the assistant text")
	require.True(t, msgs[0].IsFinished())
}

// structured_output=off must not send a response_format, and a bare JSON answer
// (no result tag) is still accepted.
func TestDecisionTurn_StructuredOutputOffAndBareJSON(t *testing.T) {
	t.Parallel()

	sa, env, model, sid := newDecisionTestAgent(t, `{"type":"score","score":9,"min":0,"max":10,"level":"high"}`)

	_, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sid,
		Prompt:    "打个分",
		Decision:  &decision.Spec{Mode: decision.ModeScore, StructuredOutput: decision.StructuredOutputOff},
	})
	require.NoError(t, err)

	reqs := model.captured()
	require.Len(t, reqs, 1)
	require.Nil(t, reqs[0].ResponseFormat, "structured_output=off must not request a schema")

	msgs := assistantMessages(t, env, sid)
	require.Len(t, msgs, 1)
	part, ok := msgs[0].DecisionContent()
	require.True(t, ok)
	require.Equal(t, decision.KindScore, part.Kind)
	require.NotNil(t, part.Score)
	require.Equal(t, 9.0, *part.Score)
	require.Equal(t, "high", part.Level)
}

// The contract must stay out of ordinary turns: with no decision spec the main
// loop runs and the system prompt is unchanged.
func TestDecisionTurn_OrdinaryTurnHasNoContract(t *testing.T) {
	t.Parallel()

	sa, _, model, sid := newDecisionTestAgent(t, "plain answer")

	_, err := sa.Run(context.Background(), SessionAgentCall{SessionID: sid, Prompt: "普通问题"})
	require.NoError(t, err)

	reqs := model.captured()
	require.Empty(t, reqs, "ordinary turns are not decision requests")
}

// A contract violation earns exactly one corrective retry, and the retry request
// carries both the rejected answer and the concrete violation.
func TestDecisionTurn_InvalidThenValidRetriesOnce(t *testing.T) {
	t.Parallel()

	sa, env, model, sid := newDecisionTestAgent(t, "这只是一个普通回答。", boolResult(false))

	_, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sid,
		Prompt:    "是机器人吗",
		Decision:  &decision.Spec{Mode: decision.ModeBool},
	})
	require.NoError(t, err)

	reqs := model.captured()
	require.Len(t, reqs, 2, "exactly one corrective retry is allowed")

	retryMessages := reqs[1].Messages
	var sawRejected, sawCorrection bool
	for _, msg := range retryMessages {
		if msg.Role == llm.RoleAssistant && strings.Contains(msg.RawText, "这只是一个普通回答。") {
			sawRejected = true
		}
		if msg.Role == llm.RoleUser && strings.Contains(msg.RawText, "did not satisfy the decision output contract") {
			sawCorrection = true
		}
	}
	require.True(t, sawRejected, "retry must show the model its rejected answer")
	require.True(t, sawCorrection, "retry must name the contract violation")

	msgs := assistantMessages(t, env, sid)
	require.Len(t, msgs, 2)
	// The rejected attempt keeps its raw text (diagnostics); the accepted one
	// carries the decision part instead.
	_, firstHasPart := msgs[0].DecisionContent()
	require.False(t, firstHasPart)
	part, ok := msgs[1].DecisionContent()
	require.True(t, ok)
	require.Equal(t, decision.KindBool, part.Kind)
}

// When both attempts violate the contract the turn fails loudly instead of
// ending silently: the caller's error path turns this into run_complete.error.
func TestDecisionTurn_PersistentViolationFails(t *testing.T) {
	t.Parallel()

	sa, _, model, sid := newDecisionTestAgent(t, "no block at all", "still no block")

	_, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sid,
		Prompt:    "是机器人吗",
		Decision:  &decision.Spec{Mode: decision.ModeBool},
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "invalid decision output")
	require.Len(t, model.captured(), decisionMaxAttempts)
}

// An unknown mode is rejected before any provider traffic (the HTTP boundary
// turns this into a 400).
func TestDecisionTurn_InvalidSpecRejectedBeforeRequest(t *testing.T) {
	t.Parallel()

	sa, _, model, sid := newDecisionTestAgent(t, boolResult(true))

	_, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sid,
		Prompt:    "是机器人吗",
		Decision:  &decision.Spec{Mode: "noul"},
	})
	require.ErrorContains(t, err, "invalid decision mode")
	require.Empty(t, model.captured(), "no request may be sent for an invalid spec")
}

// decisionStructuredRejectModel refuses the structured-output request the way a
// gateway that dislikes response_format does — with a 400 that never names the
// parameter — and answers normally once the parameter is gone.
type decisionStructuredRejectModel struct {
	output string

	mu       sync.Mutex
	requests []*llm.Request
}

func (m *decisionStructuredRejectModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if !hasDecisionContract(req) {
		if h.TextDelta != nil {
			return h.TextDelta("", "session title")
		}
		return nil
	}
	m.mu.Lock()
	m.requests = append(m.requests, req)
	m.mu.Unlock()
	if req.ResponseFormat != nil {
		return &llm.Error{StatusCode: 400, Message: `"json_schema" is not supported by this provider`}
	}
	if h.TextDelta != nil {
		if err := h.TextDelta("", m.output); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonStop})
	}
	return nil
}

func (m *decisionStructuredRejectModel) captured() []*llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*llm.Request(nil), m.requests...)
}

// A provider that rejects the structured-output request without naming
// response_format must not kill the turn: the parameter is dropped, the same
// prompt is retried once, and the rejected placeholder is not left behind.
func TestDecisionTurn_RetriesWithoutResponseFormatOnRejection(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	model := &decisionStructuredRejectModel{output: boolResult(true)}
	sa := testSessionAgent(env, model, model, "base system prompt").(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "decision session")
	require.NoError(t, err)

	res, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "是机器人吗",
		Decision:  &decision.Spec{Mode: decision.ModeBool},
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	reqs := model.captured()
	require.Len(t, reqs, 2, "the rejection earns exactly one retry")
	require.NotNil(t, reqs[0].ResponseFormat)
	require.Nil(t, reqs[1].ResponseFormat, "the retry must drop response_format")

	msgs := assistantMessages(t, env, sess.ID)
	require.Len(t, msgs, 1, "the rejected placeholder must not stay in the session")
	part, ok := msgs[0].DecisionContent()
	require.True(t, ok, "the retry must produce a real decision result")
	require.Equal(t, decision.KindBool, part.Kind)
}

// A decision turn must never reason: the server pins reasoning_effort=none on
// every request, whatever the app-wide model configuration says. That
// configuration is not the right owner — the TUI clients never touch it
// and a user can flip the desktop toggle mid-session.
func TestDecisionTurn_AlwaysDisablesReasoning(t *testing.T) {
	t.Parallel()

	sa, _, model, sid := newDecisionTestAgent(t, boolResult(true))

	_, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sid,
		Prompt:    "是机器人吗",
		Decision:  &decision.Spec{Mode: decision.ModeBool},
	})
	require.NoError(t, err)

	reqs := model.captured()
	require.Len(t, reqs, 1)
	require.Equal(t, "none", reqs[0].ReasoningEffort, "decision turns must disable reasoning server-side")
	require.Nil(t, reqs[0].Thinking, "a thinking object must not re-enable reasoning")
}

// decisionThinkingRejectModel refuses every thinking spelling, the way a
// provider rejects reasoning_effort and thinking.disabled outright.
type decisionThinkingRejectModel struct {
	output string

	mu       sync.Mutex
	requests []*llm.Request
}

func (m *decisionThinkingRejectModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if !hasDecisionContract(req) {
		if h.TextDelta != nil {
			return h.TextDelta("", "session title")
		}
		return nil
	}
	m.mu.Lock()
	// The degradation retry mutates req in place, so record a snapshot per call.
	snapshot := *req
	m.requests = append(m.requests, &snapshot)
	m.mu.Unlock()
	if req.ReasoningEffort == "none" || (req.Thinking != nil && req.Thinking.Type == "disabled") {
		return &llm.Error{
			StatusCode: 400,
			Title:      "thinking mode unsupported",
			Message:    "reasoning_effort is not supported by this provider",
		}
	}
	if h.TextDelta != nil {
		if err := h.TextDelta("", m.output); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonStop})
	}
	return nil
}

func (m *decisionThinkingRejectModel) captured() []*llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*llm.Request(nil), m.requests...)
}

// A provider that rejects every thinking spelling must not fail the turn: the
// request is retried without the parameter and the answer is validated as
// usual, because the output contract — not the request field — is what keeps a
// decision answer to a single block.
func TestDecisionTurn_DegradesWhenThinkingUnsupported(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	model := &decisionThinkingRejectModel{output: boolResult(true)}
	sa := testSessionAgent(env, model, model, "base system prompt").(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "decision session")
	require.NoError(t, err)

	res, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "是机器人吗",
		Decision:  &decision.Spec{Mode: decision.ModeBool},
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	reqs := model.captured()
	require.Len(t, reqs, 2, "only the degradation retry is allowed")
	require.Equal(t, "none", reqs[0].ReasoningEffort)
	require.Empty(t, reqs[1].ReasoningEffort, "the retry must drop the parameter")
	require.Nil(t, reqs[1].Thinking)

	msgs := assistantMessages(t, env, sess.ID)
	require.Len(t, msgs, 1, "the degradation must reuse the same assistant message")
	part, ok := msgs[0].DecisionContent()
	require.True(t, ok)
	require.Equal(t, decision.KindBool, part.Kind)
}

// turn.end stats for a decision turn must count the raw streamed answer: the
// decision payload is stripped from the persisted assistant text, so measuring
// Content().Text reported text_bytes=0 on every successful decision turn.
func TestDecisionTurn_ReportsRawTextBytesInTurnStats(t *testing.T) {
	t.Parallel()

	sa, env, _, sid := newDecisionTestAgent(t, boolResult(true))
	currentSession, err := env.sessions.Get(t.Context(), sid)
	require.NoError(t, err)
	call := SessionAgentCall{
		SessionID: sid,
		Prompt:    "是机器人吗",
		Decision:  &decision.Spec{Mode: decision.ModeBool},
		Trace:     admlog.Trace{Turn: admlog.NewTurn()},
	}
	var currentAssistant *message.Message
	res, shouldSummarize, err := sa.runDecisionTurn(t.Context(), call, sa.model.Get(), "base system prompt", "", nil, nil, &currentAssistant, &currentSession)
	require.NoError(t, err)
	require.False(t, shouldSummarize)
	require.NotNil(t, res)

	steps, textBytes, toolCalls, ok := takeTurnLoopStats(call.Trace)
	require.True(t, ok, "decision turn must record loop stats")
	require.Equal(t, len(res.Steps), steps)
	require.Equal(t, len(boolResult(true)), textBytes, "text_bytes must count the raw model output")
	require.Equal(t, 0, toolCalls)
}
