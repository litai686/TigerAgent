package model

import (
	"os"
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/admAgent/admAgent/internal/config"
	"github.com/admAgent/admAgent/internal/ui/common"
	"github.com/admAgent/admAgent/internal/ui/dialog"
	"github.com/admAgent/admAgent/internal/workspace"
	"github.com/stretchr/testify/require"
)

// reproWorkspace is a minimal Workspace implementation for driving the UI in
// tests. It embeds the interface and overrides only the methods the UI
// actually calls during Update / handleKeyPressMsg.
type reproWorkspace struct {
	workspace.Workspace
	cfg      *config.Config
	planMode bool
}

func (w *reproWorkspace) Config() *config.Config { return w.cfg }
func (w *reproWorkspace) PermissionSkipRequests() bool { return false }
func (w *reproWorkspace) PermissionSetSkipRequests(bool)    {}
func (w *reproWorkspace) AgentPlanMode() bool         { return w.planMode }
func (w *reproWorkspace) AgentSetPlanMode(plan bool)  { w.planMode = plan }
func (w *reproWorkspace) ProjectNeedsInitialization() (bool, error) {
	return false, nil
}
func (w *reproWorkspace) AgentIsReady() bool { return true }
func (w *reproWorkspace) AgentIsBusy() bool  { return false }

func newReproUI(cfg *config.Config) *UI {
	com := common.DefaultCommon(&reproWorkspace{cfg: cfg})
	return New(com, "", false)
}

// TestCommandsPaletteOpensWithRealConfig is a regression test for the bug
// where a keyless local (openai-compat) provider was dropped during config
// load. With no providers, IsConfigured() is false and the app starts in
// uiOnboarding, where handleKeyPressMsg returns immediately for every key —
// so the command palette (ctrl+p / "/") could never open. The real project
// admAgent.json uses exactly such a provider, so this test loads it and asserts
// that ctrl+p now opens the commands dialog.
func TestCommandsPaletteOpensWithRealConfig(t *testing.T) {
	src := filepath.Join("..", "..", "..", "admAgent.json")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Skipf("no admAgent.json at %s: %v", src, err)
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "admAgent.json"), data, 0o644))

	store, err := config.Load(dir, dir, false)
	require.NoError(t, err)
	cfg := store.Config()

	require.True(t, cfg.IsConfigured(),
		"keyless local provider must be loaded so the app is not stuck in onboarding")
	require.Greater(t, len(cfg.EnabledProviders()), 0,
		"at least one provider must be enabled")

	m := newReproUI(cfg)
	require.NotPanics(t, func() {
		m.Update(tea.KeyPressMsg{Mod: tea.ModCtrl, Code: 'p'})
	})
	require.True(t, m.dialog.ContainsDialog(dialog.CommandsID),
		"ctrl+p must open the commands dialog")
}
