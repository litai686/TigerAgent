package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/prompt"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

// TestCoderPromptContainsProjectTree verifies that the repomap (a
// depth-limited snapshot of the project's file tree) is injected into the
// coder system prompt. Knowing the real file layout lets the model stop
// guessing non-existent paths.
//
// The snapshot is a fixed per-request cost, so the default depth is 2: the
// shallow levels are listed and deeper files are left to ls / glob / grep.
// options.project_tree_depth raises the bound when a project needs it.
func TestCoderPromptContainsProjectTree(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "main.go"), []byte("package main\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(env.workingDir, "internal", "x"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "internal", "x", "foo.go"), []byte("package x\n"), 0o644))

	newCfg := func() *config.ConfigStore {
		cfg, err := config.Init(env.workingDir, "", false)
		require.NoError(t, err)
		cfg.Config().Options.SkillsPaths = nil
		cfg.Config().Options.ContextPaths = nil
		cfg.Config().Options.GlobalContextPaths = nil
		return cfg
	}

	p, err := coderPrompt(prompt.WithWorkingDir(filepath.ToSlash(env.workingDir)))
	require.NoError(t, err)

	t.Run("default depth keeps the snapshot shallow", func(t *testing.T) {
		out, err := p.Build(context.TODO(), "openai", "test-model", newCfg())
		require.NoError(t, err)

		require.Contains(t, out, "<project_structure>")
		require.Contains(t, out, "main.go")
		require.Contains(t, out, "internal/")
		require.NotContains(t, out, "foo.go",
			"files below the default depth must be omitted: ls/glob/grep are the fallback")
	})

	t.Run("project_tree_depth raises the bound", func(t *testing.T) {
		cfg := newCfg()
		cfg.Config().Options.ProjectTreeDepth = 4

		out, err := p.Build(context.TODO(), "openai", "test-model", cfg)
		require.NoError(t, err)

		require.Contains(t, out, "foo.go")
	})
}
