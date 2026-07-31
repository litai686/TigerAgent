package config

import (
	"slices"
	"testing"
)

// Plan mode must exclude every mutating tool AND todos: the plan is delivered
// as plain text, todo tracking belongs to execute mode.
func TestResolvePlanModeTools_ExcludesMutatingAndTodos(t *testing.T) {
	t.Parallel()
	all := []string{
		"agent", "bash", "edit", "multiedit", "write", "download",
		"fetch", "glob", "grep", "ls", "lsp_restart", "sourcegraph",
		"todos", "view", "web_search",
	}
	got := ResolvePlanModeTools(all)
	for _, banned := range []string{"edit", "multiedit", "write", "download", "lsp_restart", "todos"} {
		if slices.Contains(got, banned) {
			t.Fatalf("plan mode tools must not contain %q, got %v", banned, got)
		}
	}
	for _, kept := range []string{"agent", "bash", "fetch", "glob", "grep", "ls", "sourcegraph", "view", "web_search"} {
		if !slices.Contains(got, kept) {
			t.Fatalf("plan mode tools must keep %q, got %v", kept, got)
		}
	}
}
