package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/prompt"
	"github.com/tigerAgent/tigerAgent/internal/skills"
)

// TestCoderPromptUsesProvidedSkillSnapshot pins the Workspace switch fast path:
// the coordinator hands its already-discovered skills to the prompt instead of
// letting prompt.Build re-walk the skill directories. A stale on-disk skill must
// not leak in when a snapshot is supplied, and the snapshot's skills must render
// in <available_skills>.
func TestCoderPromptUsesProvidedSkillSnapshot(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	cfg := promptTestConfig(t, env.workingDir)

	// Plant a skill on disk that the prompt would discover if it walked the paths.
	diskDir := filepath.Join(env.workingDir, "skills", "disk-skill")
	require.NoError(t, os.MkdirAll(diskDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(diskDir, "SKILL.md"),
		[]byte("---\nname: disk-skill\ndescription: discovered from disk\n---\n\nbody\n"),
		0o644,
	))
	cfg.Config().Options.SkillsPaths = []string{filepath.Join(env.workingDir, "skills")}

	snapshot := []*skills.Skill{{
		Name:          "snapshot-skill",
		Description:   "supplied by the coordinator",
		SkillFilePath: "/virtual/snapshot-skill/SKILL.md",
	}}

	p, err := coderPrompt(
		prompt.WithWorkingDir(filepath.ToSlash(env.workingDir)),
		prompt.WithSkillSnapshot(snapshot),
	)
	require.NoError(t, err)

	out, err := p.Build(context.TODO(), "openai", "test-model", cfg)
	require.NoError(t, err)

	// Scope the assertions to the rendered <available_skills> block: the on-disk
	// skill also shows up in <project_structure> (a file tree, not discovery), and
	// the prose mentions the bare tag name without a newline after it.
	start := strings.Index(out, "<available_skills>\n")
	require.GreaterOrEqual(t, start, 0, "snapshot skills must be rendered")
	end := strings.Index(out[start:], "</available_skills>")
	require.GreaterOrEqual(t, end, 0)
	skillsBlock := out[start : start+end+len("</available_skills>")]

	require.Contains(t, skillsBlock, "snapshot-skill")
	require.NotContains(t, skillsBlock, "disk-skill",
		"a supplied snapshot must replace directory discovery, not merge with it")
}
