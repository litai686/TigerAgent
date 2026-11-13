package agent

import (
	"strings"
	"testing"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/session"
)

// The nudge text must name the todos tool explicitly: a field run showed a
// weak model reading the generic tool list ("read, edit, write, bash, grep")
// as "keep re-verifying with bash", never writing the list back, so the turn
// ended with the UI still showing 0/N.
func TestIncompleteTodosNudge_NamesTodosTool(t *testing.T) {
	t.Parallel()
	text := incompleteTodosNudge([]string{"- [pending] A"}, 1)[0].RawText
	for _, want := range []string{"`todos`", "- [pending] A"} {
		if !strings.Contains(text, want) {
			t.Fatalf("nudge text must contain %q, got:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Reminder #") {
		t.Fatalf("the first nudge must stay a gentle reminder, got:\n%s", text)
	}
}

// From todoNudgeEscalateAfter on the wording must escalate to an explicit
// either/or, otherwise the model keeps answering in prose and burns the
// remaining nudge budget (field run: 10 identical nudges, zero todos calls).
func TestIncompleteTodosNudge_Escalates(t *testing.T) {
	t.Parallel()
	text := incompleteTodosNudge([]string{"- [in_progress] A"}, todoNudgeEscalateAfter)[0].RawText
	for _, want := range []string{"Reminder #3", "STILL not finished", "`todos`", "Do NOT answer in prose"} {
		if !strings.Contains(text, want) {
			t.Fatalf("escalated nudge must contain %q, got:\n%s", want, text)
		}
	}
}

// Snapshot items completed since the nudge count as progress.
func TestTodosProgressedSince_SnapshotItemCompleted(t *testing.T) {
	t.Parallel()
	snapshot := []session.Todo{
		{Content: "A", Status: session.TodoStatusPending},
		{Content: "B", Status: session.TodoStatusInProgress},
	}
	current := []session.Todo{
		{Content: "A", Status: session.TodoStatusCompleted},
		{Content: "B", Status: session.TodoStatusInProgress},
	}
	if !todosProgressedSince(snapshot, current) {
		t.Fatal("completing a snapshotted todo must count as progress")
	}
}

// Status churn without any completion is not progress.
func TestTodosProgressedSince_NoCompletionNoProgress(t *testing.T) {
	t.Parallel()
	snapshot := []session.Todo{
		{Content: "A", Status: session.TodoStatusPending},
		{Content: "B", Status: session.TodoStatusPending},
	}
	current := []session.Todo{
		{Content: "A", Status: session.TodoStatusInProgress},
		{Content: "B", Status: session.TodoStatusPending},
	}
	if todosProgressedSince(snapshot, current) {
		t.Fatal("pending->in_progress churn must not count as progress")
	}
}

// Reworded todos: the incomplete set shrinking is accepted as progress even
// when no snapshot item matches by content.
func TestTodosProgressedSince_ShrinkingIncompleteSet(t *testing.T) {
	t.Parallel()
	snapshot := []session.Todo{
		{Content: "old wording A", Status: session.TodoStatusPending},
		{Content: "old wording B", Status: session.TodoStatusPending},
	}
	current := []session.Todo{
		{Content: "new wording", Status: session.TodoStatusPending},
	}
	if !todosProgressedSince(snapshot, current) {
		t.Fatal("a shrinking incomplete set must count as progress")
	}
}

// An empty snapshot (no prior nudge) can never report progress.
func TestTodosProgressedSince_EmptySnapshot(t *testing.T) {
	t.Parallel()
	current := []session.Todo{{Content: "A", Status: session.TodoStatusCompleted}}
	if todosProgressedSince(nil, current) {
		t.Fatal("empty snapshot must not report progress")
	}
}

// Adding new todos while completing a snapshotted one is still progress even
// though the incomplete count did not shrink.
func TestTodosProgressedSince_CompletedButGrewList(t *testing.T) {
	t.Parallel()
	snapshot := []session.Todo{
		{Content: "A", Status: session.TodoStatusPending},
	}
	current := []session.Todo{
		{Content: "A", Status: session.TodoStatusCompleted},
		{Content: "B", Status: session.TodoStatusPending},
		{Content: "C", Status: session.TodoStatusPending},
	}
	if !todosProgressedSince(snapshot, current) {
		t.Fatal("completing a snapshotted todo must count even when new todos appear")
	}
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
		tools.BashToolName, tools.ReplaceSymbolToolName, tools.RenameToolName,
		tools.DownloadToolName,
	}
	for _, name := range mutating {
		if !isMutatingToolName(name) {
			t.Fatalf("isMutatingToolName(%q) = false, want true", name)
		}
	}
	readOnly := []string{
		tools.GrepToolName, tools.ViewToolName, tools.LSToolName,
		tools.GlobToolName, tools.TodosToolName, "lsp_diagnostics",
	}
	for _, name := range readOnly {
		if isMutatingToolName(name) {
			t.Fatalf("isMutatingToolName(%q) = true, want false", name)
		}
	}
}
