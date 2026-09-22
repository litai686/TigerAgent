package agent

import (
	"testing"

	"github.com/admAgent/admAgent/internal/agent/tools"
	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
	"github.com/stretchr/testify/require"
)

// aliasCatalogue builds a tool catalogue holding just the given names, so the
// alias rules can be exercised without wiring real tools.
func aliasCatalogue(names ...string) []fantasy.AgentTool {
	out := make([]fantasy.AgentTool, 0, len(names))
	for _, name := range names {
		out = append(out, &fakeTool{name: name})
	}
	return out
}

func TestResolveToolAlias(t *testing.T) {
	t.Parallel()

	t.Run("hallucinated read_file resolves to view", func(t *testing.T) {
		t.Parallel()

		tool, canonical := resolveToolAlias(aliasCatalogue(tools.ViewToolName, tools.BashToolName), "read_file")
		require.NotNil(t, tool)
		require.Equal(t, tools.ViewToolName, canonical)
		require.Equal(t, tools.ViewToolName, tool.Info().Name)
	})

	t.Run("spelling variants fold to the same entry", func(t *testing.T) {
		t.Parallel()

		catalogue := aliasCatalogue(tools.ViewToolName)
		for _, name := range []string{"read", "Read", "ReadFile", "read-file", "read_files", "open_file"} {
			tool, canonical := resolveToolAlias(catalogue, name)
			require.NotNil(t, tool, "expected %q to resolve", name)
			require.Equal(t, tools.ViewToolName, canonical)
		}
	})

	t.Run("shell resolves to bash", func(t *testing.T) {
		t.Parallel()

		tool, canonical := resolveToolAlias(aliasCatalogue(tools.BashToolName), "shell")
		require.NotNil(t, tool)
		require.Equal(t, tools.BashToolName, canonical)
	})

	t.Run("alias keeps the mutating classification of its target", func(t *testing.T) {
		t.Parallel()

		// The loop classifies work by the tool that actually ran, so a model
		// saying "shell" must still count as having mutated the workspace.
		_, canonical := resolveToolAlias(aliasCatalogue(tools.BashToolName), "shell")
		require.True(t, isMutatingToolName(canonical))
	})

	t.Run("real tool names are never shadowed", func(t *testing.T) {
		t.Parallel()

		tool, canonical := resolveToolAlias(aliasCatalogue(tools.ViewToolName, "read"), "read")
		require.Nil(t, tool)
		require.Empty(t, canonical)
	})

	t.Run("no alias when the target is not in the catalogue", func(t *testing.T) {
		t.Parallel()

		// A restricted catalogue (plan mode) drops the mutating tools; an alias
		// must not become a way back in, and an unknown name stays unknown.
		tool, canonical := resolveToolAlias(aliasCatalogue(tools.TodosToolName), "read_file")
		require.Nil(t, tool)
		require.Empty(t, canonical)
	})

	t.Run("unmapped hallucination stays unmapped", func(t *testing.T) {
		t.Parallel()

		tool, canonical := resolveToolAlias(aliasCatalogue(tools.ViewToolName), "ask_user")
		require.Nil(t, tool)
		require.Empty(t, canonical)
	})
}

func TestNormalizeToolAliasKey(t *testing.T) {
	t.Parallel()

	for input, want := range map[string]string{
		"read_file":  "readfile",
		"Read-File":  "readfile",
		" read file": "readfile",
		"READ":       "read",
	} {
		require.Equal(t, want, normalizeToolAliasKey(input), "input %q", input)
	}
}

func TestNormalizeAliasedInput(t *testing.T) {
	t.Parallel()

	t.Run("stringified numbers become numbers", func(t *testing.T) {
		t.Parallel()

		got := normalizeAliasedInput(`{"file_path":"a.go","offset":"117","limit":"26"}`)
		require.JSONEq(t, `{"file_path":"a.go","offset":117,"limit":26}`, got)
	})

	t.Run("paths that look numeric stay strings", func(t *testing.T) {
		t.Parallel()

		const input = `{"file_path":"123","limit":40}`
		require.Equal(t, input, normalizeAliasedInput(input))
	})

	t.Run("input without numeric strings is untouched", func(t *testing.T) {
		t.Parallel()

		const input = `{"file_path":"F:/trae/adm/main.go"}`
		require.Equal(t, input, normalizeAliasedInput(input))
	})

	t.Run("invalid json is returned as-is", func(t *testing.T) {
		t.Parallel()

		const input = `{"file_path":`
		require.Equal(t, input, normalizeAliasedInput(input))
	})
}
