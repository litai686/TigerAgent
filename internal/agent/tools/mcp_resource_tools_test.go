package tools

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

// TestListMCPResourcesWithoutServers pins the empty case: a config whose only
// servers are disabled yields a plain sentence, not a failed lookup with a name
// the model had to invent.
func TestListMCPResourcesWithoutServers(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{
		"blender": {Disabled: true},
		"rea":     {Disabled: true},
	}})
	tool := NewListMCPResourcesTool(cfg, nil)

	resp := runTool(t, tool, context.Background(), ListMCPResourcesToolName, ListMCPResourcesParams{})
	require.False(t, resp.IsError)
	require.Equal(t, "No MCP servers are enabled", resp.Content)
}

func TestListMCPResourcesRejectsPlaceholderName(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"rea": {}}})
	tool := NewListMCPResourcesTool(cfg, nil)

	for _, placeholder := range []string{"none", "NONE", " null ", "unknown"} {
		resp := runTool(t, tool, context.Background(), ListMCPResourcesToolName, ListMCPResourcesParams{MCPName: placeholder})
		require.True(t, resp.IsError, "placeholder %q must be rejected before the MCP layer", placeholder)
		require.Contains(t, resp.Content, "real MCP server name")
	}
}

func TestReadMCPResourceRejectsPlaceholderName(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"rea": {}}})
	tool := NewReadMCPResourceTool(cfg, nil)

	resp := runTool(t, tool, context.Background(), ReadMCPResourceToolName, ReadMCPResourceParams{
		MCPName: "none",
		URI:     "file:///tmp/x",
	})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "real MCP server name")
}
