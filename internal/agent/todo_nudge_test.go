package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/notify"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/session"
)

func TestStopWithIncompleteTodosEndsTurn(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), "generate a short title") {
			requests.Add(1)
			if strings.Contains(string(raw), "Reminder #") {
				t.Errorf("unexpected synthetic todo reminder in request")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := map[string]any{
			"choices": []map[string]any{{
				"delta": map[string]any{
					"role":    "assistant",
					"content": "FINAL_STATUS: remaining items are not implemented yet.",
				},
				"finish_reason": "stop",
			}},
		}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	client := llm.New(srv.URL, "")
	env := testEnv(t)
	sa := testSessionAgent(env, client, client, "system", tools.NewTodosTool(env.sessions))

	sess, err := env.sessions.Create(context.Background(), "session")
	require.NoError(t, err)
	sess.Todos = []session.Todo{
		{Content: "Finish gateway API", Status: session.TodoStatusInProgress},
		{Content: "Add regression tests", Status: session.TodoStatusPending},
	}
	sess, err = env.sessions.Save(context.Background(), sess)
	require.NoError(t, err)

	var complete notify.RunComplete
	result, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID:  sess.ID,
		Prompt:     "continue implementing the gateway feature",
		OnComplete: func(rc notify.RunComplete) { complete = rc },
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, int32(1), requests.Load(),
		"a prose stop with incomplete todos must end the turn without another model call")

	var sb strings.Builder
	for _, part := range result.Response.Content {
		if tc, ok := fantasy.AsMessagePart[fantasy.TextContent](part); ok {
			sb.WriteString(tc.Text)
		}
	}
	require.Contains(t, sb.String(), "FINAL_STATUS")

	got, err := env.sessions.Get(context.Background(), sess.ID)
	require.NoError(t, err)
	require.Len(t, got.Todos, 2)
	require.Equal(t, 2, session.CountIncompleteTodos(got.Todos),
		"incomplete todos must remain intact on the session")
	require.Equal(t, 2, complete.IncompleteTodos,
		"the first observation of an unfinished list must be reported")
}

func TestIncompleteTodosDeduplicatedByListState(t *testing.T) {
	env := testEnv(t)
	model := &todoWritebackModel{steps: []func(llm.Handlers) error{
		func(h llm.Handlers) error {
			return finishWithText(h, "FINAL_STATUS: remaining items are not implemented yet.")
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "FINAL_STATUS: unrelated answer.")
		},
		func(h llm.Handlers) error {
			return finishWithToolCalls(h, todoWritebackCall{
				id:   "call-todos-1",
				name: tools.TodosToolName,
				input: `{"todos":[{"content":"Finish gateway API","status":"completed"},` +
					`{"content":"Add regression tests","status":"pending"}]}`,
			})
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "FINAL_STATUS: one item remains.")
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "DONE")
		},
		func(h llm.Handlers) error {
			return finishWithToolCalls(h, todoWritebackCall{
				id:   "call-todos-2",
				name: tools.TodosToolName,
				input: `{"todos":[{"content":"Add regression tests","status":"pending"},` +
					`{"content":"Finish gateway API","status":"completed"}]}`,
			})
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "FINAL_STATUS: unrelated answer.")
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "DONE")
		},
		func(h llm.Handlers) error {
			return finishWithToolCalls(h, todoWritebackCall{
				id:   "call-todos-3",
				name: tools.TodosToolName,
				input: `{"todos":[{"content":"Finish gateway API","status":"completed"},` +
					`{"content":"Add regression tests","status":"completed"}]}`,
			})
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "FINAL_STATUS: all done.")
		},
	}}
	sa := testSessionAgent(env, model, model, "system", tools.NewTodosTool(env.sessions))

	sess, err := env.sessions.Create(context.Background(), "session")
	require.NoError(t, err)
	sess.Todos = []session.Todo{
		{Content: "Finish gateway API", Status: session.TodoStatusInProgress},
		{Content: "Add regression tests", Status: session.TodoStatusPending},
	}
	sess, err = env.sessions.Save(context.Background(), sess)
	require.NoError(t, err)

	var complete notify.RunComplete
	run := func(prompt string) notify.RunComplete {
		t.Helper()
		var rc notify.RunComplete
		_, runErr := sa.Run(context.Background(), SessionAgentCall{
			SessionID:  sess.ID,
			Prompt:     prompt,
			OnComplete: func(c notify.RunComplete) { rc = c },
		})
		require.NoError(t, runErr)
		return rc
	}

	complete = run("continue the gateway feature")
	require.Equal(t, 2, complete.IncompleteTodos,
		"the first successful turn leaving an unfinished list must report it")
	require.Len(t, model.recordedRequests(), 1)

	complete = run("answer an unrelated question")
	require.Equal(t, 0, complete.IncompleteTodos,
		"the same unfinished list state must not be reported again")
	require.Len(t, model.recordedRequests(), 2)

	complete = run("continue the gateway feature")
	require.Equal(t, 1, complete.IncompleteTodos,
		"a new list state that is still unfinished must be reported")
	require.Len(t, model.recordedRequests(), 5)

	complete = run("answer an unrelated question")
	require.Equal(t, 0, complete.IncompleteTodos,
		"reordering unchanged items must not count as a new list state")
	require.Len(t, model.recordedRequests(), 8)

	complete = run("finish the task")
	require.Equal(t, 0, complete.IncompleteTodos)
	require.Len(t, model.recordedRequests(), 10)

	got, err := env.sessions.Get(context.Background(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, 0, session.CountIncompleteTodos(got.Todos))
}

// The mid-run reminder must report the live counts and name the current item:
// the point is to tell a model that has silently stopped writing the list back
// exactly where the panel stands. Field runs left it at 0/N for 80+ steps
// (tigerAgent.log 2026-11-09 19:40) because nothing re-surfaced the state.
func TestTodoProgressReminder_ReportsLiveCounts(t *testing.T) {
	t.Parallel()
	msgs := todoProgressReminder([]session.Todo{
		{Content: "Read the module", Status: session.TodoStatusCompleted},
		{Content: "Read the tests", Status: session.TodoStatusCompleted},
		{Content: "Apply the change", Status: session.TodoStatusInProgress, ActiveForm: "Applying the change"},
		{Content: "Run the tests", Status: session.TodoStatusPending},
	})
	if len(msgs) != 1 {
		t.Fatalf("expected exactly one reminder message, got %d", len(msgs))
	}
	text := msgs[0].RawText
	for _, want := range []string{"2/4 completed", "1 in progress", "1 pending", "Apply the change", "`todos`", "do NOT batch"} {
		if !strings.Contains(text, want) {
			t.Fatalf("reminder must contain %q, got:\n%s", want, text)
		}
	}
}

func TestTodoProgressReminder_PointsAtNextPending(t *testing.T) {
	t.Parallel()
	msgs := todoProgressReminder([]session.Todo{
		{Content: "Run the tests", Status: session.TodoStatusPending},
	})
	if len(msgs) != 1 {
		t.Fatalf("expected one reminder, got %d", len(msgs))
	}
	if text := msgs[0].RawText; !strings.Contains(text, "in_progress") || !strings.Contains(text, "Run the tests") {
		t.Fatalf("reminder must name the next pending item and in_progress, got:\n%s", text)
	}
}

func TestTodoProgressReminder_SilentWhenNothingToDo(t *testing.T) {
	t.Parallel()
	if msgs := todoProgressReminder(nil); len(msgs) != 0 {
		t.Fatalf("empty list must not produce a reminder, got %q", msgs[0].RawText)
	}
	done := []session.Todo{
		{Content: "A", Status: session.TodoStatusCompleted},
		{Content: "B", Status: session.TodoStatusCompleted},
	}
	if msgs := todoProgressReminder(done); len(msgs) != 0 {
		t.Fatalf("all-completed list must not produce a reminder, got %q", msgs[0].RawText)
	}
}

func TestTodoStateReminder_ConditionalWording(t *testing.T) {
	t.Parallel()
	msgs := todoStateReminder([]session.Todo{
		{Content: "A", Status: session.TodoStatusCompleted},
		{Content: "B", Status: session.TodoStatusInProgress},
	})
	if len(msgs) != 1 {
		t.Fatalf("expected one reminder, got %d", len(msgs))
	}
	text := msgs[0].RawText
	for _, want := range []string{"1/2 completed", "Current item: B", "if the current request continues that task", "otherwise ignore this reminder", "`todos`"} {
		if !strings.Contains(text, want) {
			t.Fatalf("turn-start reminder must contain %q, got:\n%s", want, text)
		}
	}
	if msgs := todoStateReminder(nil); len(msgs) != 0 {
		t.Fatalf("empty list must not produce a turn-start reminder, got %q", msgs[0].RawText)
	}
}

func TestIsMutatingToolName(t *testing.T) {
	t.Parallel()
	mutating := []string{
		tools.EditToolName, tools.MultiEditToolName, tools.WriteToolName,
		tools.BashToolName, tools.DownloadToolName,
	}
	for _, name := range mutating {
		if !isMutatingToolName(name) {
			t.Fatalf("isMutatingToolName(%q) = false, want true", name)
		}
	}
	readOnly := []string{
		tools.GrepToolName, tools.ViewToolName, tools.LSToolName,
		tools.GlobToolName, tools.TodosToolName,
	}
	for _, name := range readOnly {
		if isMutatingToolName(name) {
			t.Fatalf("isMutatingToolName(%q) = true, want false", name)
		}
	}
}

type todoWritebackCall struct {
	id    string
	name  string
	input string
}

func finishWithToolCalls(h llm.Handlers, calls ...todoWritebackCall) error {
	if h.ToolCall != nil {
		for _, c := range calls {
			if err := h.ToolCall(llm.ToolCallContent{
				ToolCallID: c.id,
				ToolName:   c.name,
				Input:      json.RawMessage(c.input),
			}); err != nil {
				return err
			}
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

type todoWritebackModel struct {
	mu       sync.Mutex
	steps    []func(llm.Handlers) error
	requests []llm.Request
}

func (m *todoWritebackModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	m.mu.Lock()
	m.requests = append(m.requests, *req)
	n := len(m.requests) - 1
	m.mu.Unlock()
	if n >= len(m.steps) {
		return finishWithText(h, "unexpected extra agent step")
	}
	return m.steps[n](h)
}

func (m *todoWritebackModel) recordedRequests() []llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]llm.Request(nil), m.requests...)
}

func TestStopWithIncompleteTodosRequestsOneWriteback(t *testing.T) {
	env := testEnv(t)
	model := &todoWritebackModel{steps: []func(llm.Handlers) error{
		func(h llm.Handlers) error {
			return finishWithToolCalls(h, todoWritebackCall{
				id:   "call-todos-1",
				name: tools.TodosToolName,
				input: `{"todos":[{"content":"Finish gateway API","status":"completed"},` +
					`{"content":"Add regression tests","status":"in_progress"}]}`,
			})
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "FINAL_STATUS: gateway API done.")
		},
		func(h llm.Handlers) error {
			return finishWithToolCalls(h, todoWritebackCall{
				id:   "call-todos-2",
				name: tools.TodosToolName,
				input: `{"todos":[{"content":"Finish gateway API","status":"completed"},` +
					`{"content":"Add regression tests","status":"completed"}]}`,
			})
		},
	}}
	sa := testSessionAgent(env, model, model, "system", tools.NewTodosTool(env.sessions))

	sess, err := env.sessions.Create(context.Background(), "session")
	require.NoError(t, err)

	var complete notify.RunComplete
	_, err = sa.Run(context.Background(), SessionAgentCall{
		SessionID:  sess.ID,
		Prompt:     "finish the gateway feature",
		OnComplete: func(rc notify.RunComplete) { complete = rc },
	})
	require.NoError(t, err)

	requests := model.recordedRequests()
	require.Len(t, requests, 3,
		"the supplement must add exactly one model step and end the turn right after the todos write-back")
	require.True(t, requestHasText(&requests[2], "final answer, but the todo list is still unfinished"),
		"the supplement request must carry the write-back-only nudge")
	require.True(t, requestHasText(&requests[2], "1/2 completed"),
		"the nudge must show the live todo counts")
	require.True(t, requestHasText(&requests[2], "do NOT call any tool other than `todos`"),
		"the nudge must forbid every tool other than todos")

	got, err := env.sessions.Get(context.Background(), sess.ID)
	require.NoError(t, err)
	require.Len(t, got.Todos, 2)
	require.Equal(t, 0, session.CountIncompleteTodos(got.Todos),
		"the supplement write-back must persist the completed list")

	require.Equal(t, 0, complete.IncompleteTodos,
		"run_complete must report the post-write-back count")
	require.Contains(t, complete.Text, "FINAL_STATUS",
		"RunComplete.Text must remain the original final answer, not the supplement step's message")
}

func TestStopWithIncompleteTodosWritebackWithoutTodosEndsTurn(t *testing.T) {
	env := testEnv(t)
	model := &todoWritebackModel{steps: []func(llm.Handlers) error{
		func(h llm.Handlers) error {
			return finishWithToolCalls(h, todoWritebackCall{
				id:    "call-todos-1",
				name:  tools.TodosToolName,
				input: `{"todos":[{"content":"Finish gateway API","status":"in_progress"}]}`,
			})
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "FINAL_STATUS: still working on it.")
		},
		func(h llm.Handlers) error {
			return finishWithText(h, "DONE")
		},
	}}
	sa := testSessionAgent(env, model, model, "system", tools.NewTodosTool(env.sessions))

	sess, err := env.sessions.Create(context.Background(), "session")
	require.NoError(t, err)

	var complete notify.RunComplete
	_, err = sa.Run(context.Background(), SessionAgentCall{
		SessionID:  sess.ID,
		Prompt:     "finish the gateway feature",
		OnComplete: func(rc notify.RunComplete) { complete = rc },
	})
	require.NoError(t, err)

	require.Len(t, model.recordedRequests(), 3,
		"a supplement that answers without calling `todos` must end the turn instead of retrying it")
	got, err := env.sessions.Get(context.Background(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, 1, session.CountIncompleteTodos(got.Todos),
		"the unfinished list must stay intact for run_complete/UI reporting")
	require.Equal(t, 1, complete.IncompleteTodos)
	require.Contains(t, complete.Text, "FINAL_STATUS",
		"the supplement's prose must not replace the original final answer in RunComplete")
}

func TestTodoWritebackSupplementDropsOtherToolCalls(t *testing.T) {
	env := testEnv(t)
	var bashRuns atomic.Int32
	bashTool := fantasy.NewAgentTool(
		tools.BashToolName,
		"test bash",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			bashRuns.Add(1)
			return fantasy.NewTextResponse("ran"), nil
		},
	)
	model := &todoWritebackModel{steps: []func(llm.Handlers) error{
		func(h llm.Handlers) error {
			return finishWithToolCalls(h, todoWritebackCall{
				id:    "call-todos-1",
				name:  tools.TodosToolName,
				input: `{"todos":[{"content":"A","status":"completed"},{"content":"B","status":"in_progress"}]}`,
			})
		},
		func(h llm.Handlers) error { return finishWithText(h, "FINAL_STATUS: done.") },
		func(h llm.Handlers) error {
			return finishWithToolCalls(h,
				todoWritebackCall{
					id:    "call-bash-2",
					name:  tools.BashToolName,
					input: `{"description":"x","command":"echo hi"}`,
				},
				todoWritebackCall{
					id:    "call-todos-2",
					name:  tools.TodosToolName,
					input: `{"todos":[{"content":"A","status":"completed"},{"content":"B","status":"completed"}]}`,
				},
			)
		},
	}}
	sa := testSessionAgent(env, model, model, "system",
		tools.NewTodosTool(env.sessions), bashTool)

	sess, err := env.sessions.Create(context.Background(), "session")
	require.NoError(t, err)

	var complete notify.RunComplete
	_, err = sa.Run(context.Background(), SessionAgentCall{
		SessionID:  sess.ID,
		Prompt:     "finish the task",
		OnComplete: func(rc notify.RunComplete) { complete = rc },
	})
	require.NoError(t, err)

	require.Len(t, model.recordedRequests(), 3)
	require.Zero(t, bashRuns.Load(),
		"non-todos calls in the supplement step must be dropped, not executed")
	got, err := env.sessions.Get(context.Background(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, 0, session.CountIncompleteTodos(got.Todos),
		"the kept todos call must still run and persist the write-back")
	require.Equal(t, 0, complete.IncompleteTodos)
}

func TestTodoWritebackNudge_Wording(t *testing.T) {
	t.Parallel()
	msgs := todoWritebackNudge([]session.Todo{
		{Content: "Read the module", Status: session.TodoStatusCompleted},
		{Content: "Apply the change", Status: session.TodoStatusInProgress, ActiveForm: "Applying the change"},
	})
	if len(msgs) != 1 {
		t.Fatalf("expected exactly one nudge, got %d", len(msgs))
	}
	text := msgs[0].RawText
	for _, want := range []string{
		"1/2 completed", "Current item: Apply the change",
		"final answer", "still unfinished",
		"Do NOT continue the work", "any tool other than `todos`",
		"FULL list", "reply with DONE only", "Do not mention this reminder",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("writeback nudge must contain %q, got:\n%s", want, text)
		}
	}
	if msgs := todoWritebackNudge(nil); len(msgs) != 0 {
		t.Fatalf("empty list must not produce a nudge, got %q", msgs[0].RawText)
	}
	done := []session.Todo{{Content: "A", Status: session.TodoStatusCompleted}}
	if msgs := todoWritebackNudge(done); len(msgs) != 0 {
		t.Fatalf("all-completed list must not produce a nudge, got %q", msgs[0].RawText)
	}
}
