package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/crush/internal/agent/prompt"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

// TestCoderPromptContainsProjectTree verifies that the repomap (a
// depth-limited snapshot of the project's file tree) is injected into the
// coder system prompt. Knowing the real file layout lets the model stop
// guessing non-existent paths.
func TestCoderPromptContainsProjectTree(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "main.go"), []byte("package main\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(env.workingDir, "internal", "x"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "internal", "x", "foo.go"), []byte("package x\n"), 0o644))

	cfg, err := config.Init(env.workingDir, "", false)
	require.NoError(t, err)
	cfg.Config().Options.SkillsPaths = nil
	cfg.Config().Options.ContextPaths = nil
	cfg.Config().Options.GlobalContextPaths = nil

	p, err := coderPrompt(prompt.WithWorkingDir(filepath.ToSlash(env.workingDir)))
	require.NoError(t, err)

	out, err := p.Build(context.TODO(), "openai", "test-model", cfg)
	require.NoError(t, err)

	require.Contains(t, out, "<project_structure>")
	require.Contains(t, out, "main.go")
	require.Contains(t, out, "foo.go")
}
