package tools

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	browserpkg "github.com/tigerAgent/tigerAgent/internal/browser"
	"github.com/tigerAgent/tigerAgent/internal/config"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

type fakeBrowserManager struct {
	existing    *browserpkg.Browser
	getErr      error
	getCalls    int
	closedCalls int
}

func (f *fakeBrowserManager) Get(context.Context, *config.ConfigStore, string) (*browserpkg.Browser, error) {
	f.getCalls++
	return nil, f.getErr
}

func (f *fakeBrowserManager) Existing(*config.ConfigStore, string) (*browserpkg.Browser, bool) {
	return f.existing, f.existing != nil
}

func (f *fakeBrowserManager) CloseSession(string) { f.closedCalls++ }

func TestBrowserToolLazyStarts(t *testing.T) {
	store, err := config.Init(t.TempDir(), "", false)
	require.NoError(t, err)
	store.Config().Browser = &config.BrowserConfig{Enabled: true}

	fake := &fakeBrowserManager{getErr: errors.New("test launch failure")}
	tool := newBrowserTool(fake, store, nil, t.TempDir(), false, nil)
	ctx := WithSessionID(context.Background(), "test-session")

	// status must not launch a browser; it reports the stale session instead.
	response, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"action":"status"}`})
	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Contains(t, response.Content, "browser_error: not_started")
	require.Zero(t, fake.getCalls)

	// Every other action relaunches the process-local browser on demand.
	response, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"action":"snapshot"}`})
	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Equal(t, 1, fake.getCalls)
	require.NotContains(t, response.Content, "not_started")
	require.Contains(t, response.Content, "test launch failure")
}

func TestBrowserToolRejectsBeforeLaunching(t *testing.T) {
	store, err := config.Init(t.TempDir(), "", false)
	require.NoError(t, err)
	store.Config().Browser = &config.BrowserConfig{Enabled: true}

	fake := &fakeBrowserManager{getErr: errors.New("must not launch")}
	tool := newBrowserTool(fake, store, nil, t.TempDir(), false, nil)
	ctx := WithSessionID(context.Background(), "test-session")

	// An unknown action must be rejected without spawning a browser.
	response, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"action":"not-an-action"}`})
	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Contains(t, response.Content, "browser_error: invalid_action")
	require.Zero(t, fake.getCalls)

	// A navigation target outside browser.allowed_hosts must be rejected
	// before the lazy start, not after a browser process already exists.
	response, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"action":"navigate","url":"https://example.com"}`})
	require.NoError(t, err)
	require.True(t, response.IsError)
	require.Contains(t, response.Content, "browser_error: host_not_allowed")
	require.Zero(t, fake.getCalls)
}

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
