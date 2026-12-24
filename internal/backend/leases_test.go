package backend

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAcquireLeaseValidationAndClamp(t *testing.T) {
	var shutdowns atomic.Int32
	b := New(t.Context(), nil, func() { shutdowns.Add(1) })
	b.SetAutoExitOnIdle(true)
	cid := newClientID(t)

	_, err := b.AcquireLease("not-a-uuid", time.Second)
	require.ErrorIs(t, err, ErrInvalidClientID)

	justExpires, err := b.AcquireLease(cid, 0)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(DefaultLeaseTTL), justExpires, 2*time.Second)

	expires, err := b.AcquireLease(cid, 10*time.Minute)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(MaxLeaseTTL), expires, 2*time.Second)
	require.Equal(t, 1, b.LeaseCount())

	require.NoError(t, b.ReleaseLease(cid))
	require.Equal(t, 0, b.LeaseCount())
	require.Equal(t, int32(1), shutdowns.Load())
}

func TestLeaseKeepsServerAliveAfterLastWorkspaceLeaves(t *testing.T) {
	var shutdowns atomic.Int32
	b := New(t.Context(), nil, func() { shutdowns.Add(1) })
	b.SetAutoExitOnIdle(true)
	b.SetDetachGrace(0)

	cid := newClientID(t)
	_, err := b.AcquireLease(cid, time.Minute)
	require.NoError(t, err)

	ws, wsShutdowns := insertTestWorkspace(t, b, "/tmp/lease-ws")
	require.NoError(t, b.AttachClient(ws.ID, cid))
	b.DetachClient(ws.ID, cid)
	require.Equal(t, int32(1), wsShutdowns.Load(), "workspace must be torn down")
	require.Zero(t, b.workspaces.Len())

	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(0), shutdowns.Load())

	require.NoError(t, b.ReleaseLease(cid))
	require.Equal(t, int32(1), shutdowns.Load())
}

func TestLeaseExpiryShutsDownIdleServer(t *testing.T) {
	var shutdowns atomic.Int32
	b := New(t.Context(), nil, func() { shutdowns.Add(1) })
	b.SetAutoExitOnIdle(true)
	cid := newClientID(t)
	_, err := b.AcquireLease(cid, 30*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, 1, b.LeaseCount())

	require.Eventually(t, func() bool { return shutdowns.Load() == 1 },
		5*time.Second, 20*time.Millisecond, "expired lease must let the idle server shut down")
	require.Equal(t, 0, b.LeaseCount())
}

func TestShutdownIfIdleIgnoresLeases(t *testing.T) {
	var shutdowns atomic.Int32
	b := New(t.Context(), nil, func() { shutdowns.Add(1) })
	cid := newClientID(t)
	_, err := b.AcquireLease(cid, time.Minute)
	require.NoError(t, err)

	require.True(t, b.ShutdownIfIdle())
	require.Equal(t, int32(1), shutdowns.Load())

	_, err = b.AcquireLease(newClientID(t), time.Minute)
	require.ErrorIs(t, err, ErrServerShuttingDown)
}

func TestRetireClientReleasesLease(t *testing.T) {
	var shutdowns atomic.Int32
	b := New(t.Context(), nil, func() { shutdowns.Add(1) })
	b.SetAutoExitOnIdle(true)
	cid := newClientID(t)
	_, err := b.AcquireLease(cid, time.Minute)
	require.NoError(t, err)
	require.Equal(t, 1, b.LeaseCount())

	require.NoError(t, b.RetireClient(cid))
	require.Equal(t, 0, b.LeaseCount())
	require.Equal(t, int32(1), shutdowns.Load())
}
