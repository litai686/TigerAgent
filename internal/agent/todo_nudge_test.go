package agent

import (
	"testing"

	"github.com/admAgent/admAgent/internal/agent/tools"
	"github.com/admAgent/admAgent/internal/session"
)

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
