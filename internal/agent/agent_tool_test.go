package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

func TestRenderAgentToolDescriptionUsesAllowedTools(t *testing.T) {
	t.Parallel()

	desc := renderAgentToolDescription([]string{"glob", "lsp_symbols", "sourcegraph"})
	require.Contains(t, desc, "glob, lsp_symbols, sourcegraph")
	require.NotContains(t, desc, "edit", "description must not advertise tools the Task agent cannot call")
}

func TestRenderAgentToolDescriptionCoversTaskAgentConfig(t *testing.T) {
	t.Parallel()

	cfg := config.Config{Options: &config.Options{}}
	cfg.SetupAgents()
	task, ok := cfg.Agents[config.AgentTask]
	require.True(t, ok)

	desc := renderAgentToolDescription(task.AllowedTools)
	for _, tool := range task.AllowedTools {
		require.Contains(t, desc, tool, "description must name every configured Task agent tool")
	}
	require.NotContains(t, desc, "bash", "Task agent has no bash tool")
}
