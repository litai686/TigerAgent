package model

import (
	"github.com/admAgent/admAgent/internal/config"
	"github.com/admAgent/admAgent/internal/workspace"
)

// testWorkspace is a minimal [workspace.Workspace] stub for unit tests.
type testWorkspace struct {
	workspace.Workspace
	cfg *config.Config
}

func (w *testWorkspace) Config() *config.Config {
	return w.cfg
}
