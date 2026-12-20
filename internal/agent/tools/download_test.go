package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
)

func newDownloadToolForTest(workingDir string, client *http.Client) fantasy.AgentTool {
	perms := &mockPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	return NewDownloadTool(perms, workingDir, client)
}

func runDownloadTool(t *testing.T, tool fantasy.AgentTool, ctx context.Context, params DownloadParams) (fantasy.ToolResponse, error) {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	return tool.Run(ctx, fantasy.ToolCall{ID: "call-1", Name: DownloadToolName, Input: string(raw)})
}

func TestDownloadTimeoutBudget(t *testing.T) {
	t.Parallel()

	require.Equal(t, 300*time.Second, downloadTimeout(0), "unset means default 5 minutes")
	require.Equal(t, 300*time.Second, downloadTimeout(-5), "negative means default")
	require.Equal(t, 30*time.Second, downloadTimeout(30))
	require.Equal(t, 600*time.Second, downloadTimeout(600), "explicit 600s must not be capped at 300s")
	require.Equal(t, 600*time.Second, downloadTimeout(9999), "above the cap is clamped to 600s")
}

func TestDownloadHTTPClientHasNoOverallTimeout(t *testing.T) {
	t.Parallel()

	client := downloadHTTPClient(nil)
	require.NotNil(t, client)
	require.Zero(t, client.Timeout, "timeout must be enforced by request context, not http.Client.Timeout")
}

func TestDownloadSuccessWritesTargetAndRemovesTemp(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("hello world"))
	}))
	defer srv.Close()

	workingDir := t.TempDir()
	target := filepath.Join(workingDir, "out.bin")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))

	tool := newDownloadToolForTest(workingDir, srv.Client())
	ctx := WithSessionID(t.Context(), "test-session")
	resp, err := runDownloadTool(t, tool, ctx, DownloadParams{
		URL:      srv.URL + "/file",
		FilePath: "out.bin",
	})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Successfully downloaded 11 bytes")

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "hello world", string(got))

	entries, err := os.ReadDir(workingDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temporary .part file may remain after success")
	require.Equal(t, "out.bin", entries[0].Name())
}

func TestDownloadTimeoutLeavesNoPartialFile(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	workingDir := t.TempDir()
	tool := newDownloadToolForTest(workingDir, srv.Client())
	ctx := WithSessionID(t.Context(), "test-session")
	start := time.Now()
	_, err := runDownloadTool(t, tool, ctx, DownloadParams{
		URL:      srv.URL + "/slow",
		FilePath: "slow.bin",
		Timeout:  1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "download timed out after 1s")
	require.Less(t, time.Since(start), 10*time.Second)

	_, statErr := os.Stat(filepath.Join(workingDir, "slow.bin"))
	require.True(t, os.IsNotExist(statErr), "a timed-out download must not create the target file")
	entries, err := os.ReadDir(workingDir)
	require.NoError(t, err)
	require.Empty(t, entries, "a timed-out download must not leave a .part file")
}

func TestDownloadTruncatedBodyPreservesExistingTarget(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("short"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer srv.Close()

	workingDir := t.TempDir()
	target := filepath.Join(workingDir, "out.bin")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))

	tool := newDownloadToolForTest(workingDir, srv.Client())
	ctx := WithSessionID(t.Context(), "test-session")
	_, err := runDownloadTool(t, tool, ctx, DownloadParams{
		URL:      srv.URL + "/broken",
		FilePath: "out.bin",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "download")

	got, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	require.Equal(t, "old", string(got), "failed download must not clobber the existing target file")
	entries, entriesErr := os.ReadDir(workingDir)
	require.NoError(t, entriesErr)
	require.Len(t, entries, 1, "failed download must not leave a .part file")
	require.Equal(t, "out.bin", entries[0].Name())
}
