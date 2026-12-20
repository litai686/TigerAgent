package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/session"
)

// A prose stop with incomplete todos is a final answer: the server must end the
// turn immediately instead of injecting an incomplete-todos nudge and asking
// the model again. Field run 2026-12-16: 11 prose stops in one turn were each
// followed by another answer, repeating the final-answer card 10 times until
// the old lifetime nudge cap ended the turn.
func TestStopWithIncompleteTodosEndsTurn(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		// Title generation runs concurrently on the same model client; count
		// only main-loop requests.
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

	result, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "continue implementing the gateway feature",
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
		"incomplete todos must remain intact for run_complete/UI reporting")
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

// A list with no in_progress item must point at the next pending item, because
// the model otherwise starts work without ever flipping an item to in_progress.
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

// Nothing to report: an empty list (no todos tool use at all) and a fully
// completed list must both stay silent, otherwise the reminder nags models that
// correctly skipped the list and contradicts the "all done" answer.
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

// The turn-start reminder must stay conditional: the list may belong to a task
// the new prompt has nothing to do with, and only the model can judge that. A
// prompt-keyword gate cannot (the server heuristic knows no CJK action words).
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
