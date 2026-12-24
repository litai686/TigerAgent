package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

type updateModelsCoordinator struct {
	agent.Coordinator
	updates atomic.Int32
	err     error
}

func (c *updateModelsCoordinator) UpdateModels(context.Context) error {
	c.updates.Add(1)
	return c.err
}

func newSettingsApplyBackend(t *testing.T) *Backend {
	t.Helper()
	xdgIsolated(t)
	globalDir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", globalDir)
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", t.TempDir())
	initial := `{
  "providers": {"deepseek": {"type": "openai-compat", "base_url": "https://api.deepseek.com/v1", "api_key": "x", "models": [{"id": "deepseek-chat"}]}},
  "model": {"provider": "deepseek", "model": "deepseek-chat"}
}`
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "tigerAgent.json"), []byte(initial), 0o600))
	workDir := t.TempDir()
	store, err := config.Load(workDir, filepath.Join(workDir, ".tigerAgent"), false)
	require.NoError(t, err)
	return New(t.Context(), store, func() {})
}

func TestApplyPreferredModelRefreshesLiveCoordinator(t *testing.T) {
	b := newSettingsApplyBackend(t)
	coord := &updateModelsCoordinator{}
	insertRunCompleteWorkspace(t, b, context.Background(), coord)

	next := config.SelectedModel{Provider: "deepseek", Model: "deepseek-chat", ReasoningEffort: "high"}
	changed, reloadErrors, err := b.ApplyPreferredModel(context.Background(), next)
	require.NoError(t, err)
	require.True(t, changed)
	require.Empty(t, reloadErrors)
	require.Equal(t, int32(1), coord.updates.Load())

	changed, reloadErrors, err = b.ApplyPreferredModel(context.Background(), next)
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, reloadErrors)
	require.Equal(t, int32(1), coord.updates.Load())
}

func TestApplyPreferredModelReportsCoordinatorErrors(t *testing.T) {
	b := newSettingsApplyBackend(t)
	coord := &updateModelsCoordinator{err: errors.New("busy")}
	ws := insertRunCompleteWorkspace(t, b, context.Background(), coord)

	changed, reloadErrors, err := b.ApplyPreferredModel(context.Background(), config.SelectedModel{
		Provider: "deepseek", Model: "deepseek-chat", ReasoningEffort: "high",
	})
	require.NoError(t, err)
	require.True(t, changed)
	require.Len(t, reloadErrors, 1)
	require.Contains(t, reloadErrors[0], ws.ID+": busy")
}
