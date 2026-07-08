package dialog

import (
	"testing"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/ui/common"
	"github.com/charmbracelet/crush/internal/ui/styles"
	"github.com/charmbracelet/crush/internal/workspace"
	"github.com/stretchr/testify/require"
)

// testWorkspace is a minimal [workspace.Workspace] stub for reproduction.
type testWorkspace struct {
	workspace.Workspace
	cfg *config.Config
}

func (w *testWorkspace) Config() *config.Config { return w.cfg }

func newReproCommon(cfg *config.Config) *common.Common {
	return &common.Common{
		Workspace: &testWorkspace{cfg: cfg},
		Styles:    &styles.Styles{},
	}
}

// TestReproCommandsDialog_RealLoadedConfig reproduces the fresh-launch scenario
// by loading a real default config from an empty working directory.
func TestReproCommandsDialog_RealLoadedConfig(t *testing.T) {
	dir := t.TempDir()
	store, err := config.Load(dir, dir, false)
	require.NoError(t, err)
	cfg := store.Config()
	require.NotNil(t, cfg)

	t.Logf("Agents[coder]=%#v", cfg.Agents[config.AgentCoder])
	t.Logf("Models=%#v", cfg.Models)
	t.Logf("Options.TUI=%#v", cfg.Options.TUI)

	com := newReproCommon(cfg)
	require.NotPanics(t, func() {
		c, err := NewCommands(com, "", false, false, false, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, c)
	})
}
