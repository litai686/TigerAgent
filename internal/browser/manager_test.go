package browser

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

func TestManagerGetReusesLiveSession(t *testing.T) {
	store, err := config.Init(t.TempDir(), "", false)
	require.NoError(t, err)
	store.Config().Browser = &config.BrowserConfig{Enabled: true}

	m := NewManager()
	key := sessionKey(store.WorkingDir(), "s1")
	live := &Browser{}
	m.sessions[key] = live
	m.lastUsed[key] = time.Now().Add(-time.Hour)

	got, err := m.Get(context.Background(), store, "s1")
	require.NoError(t, err)
	require.Same(t, live, got)
}

func TestManagerGetRequiresEnabledBrowser(t *testing.T) {
	store, err := config.Init(t.TempDir(), "", false)
	require.NoError(t, err)
	store.Config().Browser = &config.BrowserConfig{Enabled: false}

	_, err = NewManager().Get(context.Background(), store, "s1")
	require.Error(t, err)
	browserErr, ok := AsError(err)
	require.True(t, ok)
	require.Equal(t, ErrNotStarted, browserErr.Kind)
}

func TestManagerCleanupStaleProfiles(t *testing.T) {
	dataDir := t.TempDir()
	base := filepath.Join(dataDir, "browser", "profiles")
	require.NoError(t, os.MkdirAll(base, 0o700))

	oldDir := filepath.Join(base, "old")
	freshDir := filepath.Join(base, "fresh")
	activeDir := filepath.Join(base, "active")
	for _, dir := range []string{oldDir, freshDir, activeDir} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	oldTime := time.Now().Add(-staleProfileAge - time.Hour)
	require.NoError(t, os.Chtimes(oldDir, oldTime, oldTime))

	m := NewManager()
	m.sessions[sessionKey("/w", "s1")] = &Browser{profileDir: activeDir}
	m.cleanupStaleProfiles(dataDir)

	_, err := os.Stat(oldDir)
	require.True(t, os.IsNotExist(err), "old profile should be removed")
	_, err = os.Stat(freshDir)
	require.NoError(t, err)
	_, err = os.Stat(activeDir)
	require.NoError(t, err)
}

func TestManagerReapsIdleSession(t *testing.T) {
	m := NewManager()
	key := sessionKey("/work", "s1")
	m.sessions[key] = &Browser{idleTimeout: time.Second}
	m.lastUsed[key] = time.Now().Add(-2 * time.Second)

	m.Reap(time.Now())

	require.Empty(t, m.sessions)
}

func TestManagerCloseSession(t *testing.T) {
	m := NewManager()
	key := sessionKey("/work", "s1")
	m.sessions[key] = &Browser{}
	m.lastUsed[key] = time.Now()

	m.CloseSession("s1")

	require.Empty(t, m.sessions)
	require.Empty(t, m.lastUsed)
}

func TestManagerEvictsOldest(t *testing.T) {
	m := NewManager()
	now := time.Now()
	m.sessions[sessionKey("/w", "old")] = &Browser{}
	m.lastUsed[sessionKey("/w", "old")] = now.Add(-time.Hour)
	m.sessions[sessionKey("/w", "new")] = &Browser{}
	m.lastUsed[sessionKey("/w", "new")] = now

	m.evictLRULocked(2)

	_, oldExists := m.sessions[sessionKey("/w", "old")]
	_, newExists := m.sessions[sessionKey("/w", "new")]
	require.False(t, oldExists)
	require.True(t, newExists)
}

func TestSessionKeyIsolation(t *testing.T) {
	require.NotEqual(t, sessionKey("/w", "a"), sessionKey("/w", "b"))
	require.NotEqual(t, sessionKey("/w1", "a"), sessionKey("/w2", "a"))
}

// TestProfileDirForIsolatesSessions guards the Chromium single-instance
// handoff: a shared persistent profile root must still yield one directory per
// session, otherwise the second concurrent browser exits without a debug port.
func TestProfileDirForIsolatesSessions(t *testing.T) {
	dir := t.TempDir()
	store, err := config.Init(dir, filepath.Join(dir, ".tigerAgent"), false)
	require.NoError(t, err)

	cfg := &config.BrowserConfig{ProfileDir: filepath.Join(dir, "profiles")}
	first, ephemeral, err := profileDirFor(store, "session-a", cfg)
	require.NoError(t, err)
	require.False(t, ephemeral, "explicit profile_dir is persistent")

	second, _, err := profileDirFor(store, "session-b", cfg)
	require.NoError(t, err)

	require.NotEqual(t, first, second, "each session must get its own profile directory")
	require.Equal(t, cfg.ProfileDir, filepath.Dir(first))
	require.DirExists(t, first)
}
