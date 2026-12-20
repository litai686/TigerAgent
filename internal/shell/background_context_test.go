package shell

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBackgroundShellManagerOwnerIsolation(t *testing.T) {
	t.Parallel()

	m := newBackgroundShellManager()
	jobA, err := m.StartForOwner(context.Background(), "workspace-a", "session-a", t.TempDir(), nil, "sleep 10", "job a")
	require.NoError(t, err)
	jobB, err := m.StartForOwner(context.Background(), "workspace-b", "session-b", t.TempDir(), nil, "sleep 10", "job b")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = m.Kill(jobA.ID)
		_ = m.Kill(jobB.ID)
	})

	_, ok := m.GetOwned(jobA.ID, "workspace-b")
	require.False(t, ok, "another workspace must not resolve this job by ID")
	killErr := m.KillOwned(jobA.ID, "workspace-b")
	require.Error(t, killErr)
	require.Contains(t, killErr.Error(), "background shell not found")
	got, ok := m.GetOwned(jobA.ID, "workspace-a")
	require.True(t, ok)
	require.Equal(t, jobA.ID, got.ID)
	require.False(t, got.IsDone(), "a foreign workspace's KillOwned must not cancel this job")

	removed := m.KillOwner(t.Context(), "workspace-b")
	require.Equal(t, 1, removed)
	_, ok = m.GetOwned(jobB.ID, "workspace-b")
	require.False(t, ok)
	got, ok = m.GetOwned(jobA.ID, "workspace-a")
	require.True(t, ok, "KillOwner must not touch another workspace's jobs")
	require.False(t, got.IsDone())

	require.NoError(t, m.KillOwned(jobA.ID, "workspace-a"))
	_, ok = m.GetOwned(jobA.ID, "workspace-a")
	require.False(t, ok)
	require.True(t, jobA.IsDone())
}

func TestKillSessionOwnedScopesByOwner(t *testing.T) {
	t.Parallel()

	m := newBackgroundShellManager()
	jobA, err := m.StartForOwner(context.Background(), "workspace-a", "shared-session", t.TempDir(), nil, "sleep 10", "job a")
	require.NoError(t, err)
	jobB, err := m.StartForOwner(context.Background(), "workspace-b", "shared-session", t.TempDir(), nil, "sleep 10", "job b")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = m.Kill(jobA.ID)
		_ = m.Kill(jobB.ID)
	})

	removed := m.KillSessionOwned(t.Context(), "workspace-a", "shared-session")
	require.Equal(t, 1, removed)
	_, ok := m.GetOwned(jobA.ID, "workspace-a")
	require.False(t, ok)
	got, ok := m.GetOwned(jobB.ID, "workspace-b")
	require.True(t, ok, "KillSessionOwned must keep another workspace's same-named session job")
	require.False(t, got.IsDone())
}

func TestBackgroundShellManagerOwnerSharesProcessQuota(t *testing.T) {
	t.Parallel()

	m := newBackgroundShellManager()
	for i := range MaxBackgroundJobs {
		id := fmt.Sprintf("R%03d", i)
		ownerID := "workspace-a"
		if i%2 == 1 {
			ownerID = "workspace-b"
		}
		m.running.Set(id, &BackgroundShell{ID: id, OwnerID: ownerID, SessionID: "s1", done: make(chan struct{})})
	}

	_, err := m.StartForOwner(t.Context(), "workspace-b", "s2", t.TempDir(), nil, "echo hi", "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "maximum number of background jobs")
	require.NotContains(t, err.Error(), "R000", "quota errors must not expose another session's job IDs")
}

func TestOwnerFromContext(t *testing.T) {
	t.Parallel()

	ctx := WithOwner(context.Background(), "workspace-a")
	require.Equal(t, "workspace-a", OwnerFromContext(ctx))
	require.Equal(t, "", OwnerFromContext(context.Background()))
	require.Equal(t, "", OwnerFromContext(nil))
	require.Equal(t, "workspace-a", OwnerFromContext(WithOwner(ctx, "")), "an empty owner must not erase an outer owner")
}
