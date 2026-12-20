package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSetCompactMode_SkipsNoOpWrite pins the fast path added for workspace
// switches: the desktop re-asserts "compact mode on" every time a workspace is
// activated, and a matching value must not rewrite the config file nor publish
// a new config snapshot (which would invalidate revision-keyed caches such as
// the agent's task sub-agent).
func TestSetCompactMode_SkipsNoOpWrite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", dir)
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dir)

	store, err := Load(dir, dir, false)
	require.NoError(t, err)

	require.NoError(t, store.SetCompactMode(ScopeGlobal, true))
	rev := store.Revision()
	require.NotZero(t, rev, "a real change must publish a new config snapshot")

	require.NoError(t, store.SetCompactMode(ScopeGlobal, true))
	require.Equal(t, rev, store.Revision(), "same value must not publish a new snapshot")

	require.NoError(t, store.SetCompactMode(ScopeGlobal, false))
	require.Greater(t, store.Revision(), rev, "a changed value must bump the revision")
}

// TestRevisionBumpsOnReload makes sure the change detector used by cached
// derived work (tool catalogue / task sub-agent) notices out-of-band config
// changes, while an unchanged reload no longer publishes a new snapshot.
func TestRevisionBumpsOnReload(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", dir)
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dir)

	store, err := Load(dir, dir, false)
	require.NoError(t, err)
	before := store.Revision()

	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, before, store.Revision(), "unchanged sources must skip the rebuild")

	require.NoError(t, os.WriteFile(filepath.Join(dir, appName+".json"), []byte(`{"options":{"debug":true}}`), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Greater(t, store.Revision(), before, "a changed config file must publish a new snapshot")
}
