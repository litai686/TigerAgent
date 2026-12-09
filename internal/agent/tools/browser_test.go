package tools

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

func TestBrowserToolInfoAndSessionGuard(t *testing.T) {
	store, err := config.Init(t.TempDir(), "", false)
	require.NoError(t, err)
	store.Config().Browser = &config.BrowserConfig{Enabled: true}

	tool := NewBrowserTool(store, nil, t.TempDir(), false, nil)
	info := tool.Info()
	require.Equal(t, BrowserToolName, info.Name)
	require.NotEmpty(t, info.Description)
	require.Contains(t, info.Parameters, "action")

	response, err := tool.Run(context.Background(), fantasy.ToolCall{Input: `{"action":"status"}`})
	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Contains(t, response.Content, "session ID")

	ctx := WithSessionID(context.Background(), "test-session")
	response, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"action":"status"}`})
	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Contains(t, response.Content, "browser_error: not_started")

	response, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"action":"close"}`})
	require.NoError(t, err)
	require.False(t, response.IsError)
	require.Contains(t, response.Content, "browser closed")
}
