package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/prompt"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

// promptTestConfig builds a config whose prompt-visible state is owned by the
// test: no user skills or context paths leak in from the machine running the
// suite.
func promptTestConfig(t *testing.T, workingDir string) *config.ConfigStore {
	t.Helper()

	cfg, err := config.Init(workingDir, "", false)
	require.NoError(t, err)
	cfg.Config().Options.SkillsPaths = nil
	cfg.Config().Options.ContextPaths = nil
	cfg.Config().Options.GlobalContextPaths = nil
	return cfg
}

// TestCoderPromptDateIsISO guards the date layout: "1/2/2006" renders a date
// whose day and month order the model has to guess.
func TestCoderPromptDateIsISO(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	fixed := time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)
	p, err := coderPrompt(
		prompt.WithTimeFunc(func() time.Time { return fixed }),
		prompt.WithWorkingDir(filepath.ToSlash(env.workingDir)),
	)
	require.NoError(t, err)

	out, err := p.Build(context.TODO(), "openai", "test-model", promptTestConfig(t, env.workingDir))
	require.NoError(t, err)

	require.Contains(t, out, "Today's date: 2025-12-31")
}

// TestCoderPromptDetectsGitInSubdirectory covers the workspace layout the old
// os.Stat(".git") probe got wrong: opening a subdirectory of a repository used
// to report "Is directory a git repo: no" and silently drop the git snapshot.
func TestCoderPromptDetectsGitInSubdirectory(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))

	init := exec.Command("git", "init", "-q")
	init.Dir = root
	require.NoError(t, init.Run(), "git init")

	p, err := coderPrompt(prompt.WithWorkingDir(filepath.ToSlash(sub)))
	require.NoError(t, err)

	out, err := p.Build(context.TODO(), "openai", "test-model", promptTestConfig(t, sub))
	require.NoError(t, err)

	require.Contains(t, out, "Is directory a git repo: yes")
	require.Contains(t, out, "Status: clean")
}
