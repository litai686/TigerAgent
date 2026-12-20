package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/shell"
)

func TestJobToolsUseOwnerScope(t *testing.T) {
	t.Parallel()

	m := shell.GetBackgroundShellManager()
	ownerA := t.Name() + "-workspace-a"
	ownerB := t.Name() + "-workspace-b"
	bgShell, err := m.StartForOwner(context.Background(), ownerA, "test-session", t.TempDir(), nil, "sleep 10", "scoped job")
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Kill(bgShell.ID) })

	ctxA := shell.WithOwner(t.Context(), ownerA)
	ctxB := shell.WithOwner(t.Context(), ownerB)

	resp := runTool(t, NewJobOutputTool(), ctxA, JobOutputToolName, JobOutputParams{ShellID: bgShell.ID})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Status: running")

	resp = runTool(t, NewJobOutputTool(), ctxB, JobOutputToolName, JobOutputParams{ShellID: bgShell.ID})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "background shell not found")

	resp = runTool(t, NewJobKillTool(), ctxB, JobKillToolName, JobKillParams{ShellID: bgShell.ID})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "background shell not found")

	_, ok := m.GetOwned(bgShell.ID, ownerA)
	require.True(t, ok, "a foreign owner's job_kill must not remove this job")

	resp = runTool(t, NewJobKillTool(), ctxA, JobKillToolName, JobKillParams{ShellID: bgShell.ID})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "terminated successfully")
	_, ok = m.GetOwned(bgShell.ID, ownerA)
	require.False(t, ok)
}

func TestBashToolRegistersJobUnderContextOwner(t *testing.T) {
	t.Parallel()

	m := shell.GetBackgroundShellManager()
	owner := t.Name() + "-workspace"
	tool := newBashToolForTest(t.TempDir())
	ctx := shell.WithOwner(WithSessionID(t.Context(), "test-session"), owner)

	resp := runBashTool(t, tool, ctx, BashParams{
		Description:     "background job under workspace owner",
		Command:         "sleep 10",
		RunInBackground: true,
	})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Background shell started with ID:")

	var meta BashResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.Background)
	require.NotEmpty(t, meta.ShellID)
	t.Cleanup(func() { _ = m.Kill(meta.ShellID) })

	_, ok := m.GetOwned(meta.ShellID, owner)
	require.True(t, ok, "bash must register the job under the owner carried by ctx")
	_, ok = m.GetOwned(meta.ShellID, "")
	require.False(t, ok, "the job must not fall into the legacy ownerless scope")
}
