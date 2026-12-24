package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/skills"
)

func isolateDefaultConfig(t *testing.T, workingDir string) {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"config", "data", "skills", "logs", "cache"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, name), 0o755))
	}
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", filepath.Join(root, "config"))
	t.Setenv("TIGERAGENT_GLOBAL_DATA", filepath.Join(root, "data"))
	t.Setenv("TIGERAGENT_SKILLS_DIR", filepath.Join(root, "skills"))
	t.Setenv("TIGERAGENT_CACHE_DIR", filepath.Join(root, "cache"))
	parent, err := filepath.Abs(filepath.Dir(workingDir))
	require.NoError(t, err)
	t.Setenv("GIT_CEILING_DIRECTORIES", parent)
}

// prefixTestCatalogue assembles the REAL coder tool catalogue through the
// production builder (coordinator.buildTools) and the REAL system prompt
// through the production prompt builder, for a default config. Nothing is
// hand-maintained here on purpose: a test that lists tools itself goes stale
// the moment a tool is added, which is exactly the drift the budget guards.
func prefixBaselineCatalogue(t *testing.T) (sysPrompt string, coderCfg config.Agent, coord *coordinator) {
	t.Helper()

	env := testEnv(t)
	isolateDefaultConfig(t, env.workingDir)
	cfg, err := config.Init(env.workingDir, "", false)
	require.NoError(t, err)

	// A provider/model must resolve so the delegated tools (`agent`,
	// `agentic_fetch`) can be constructed; nothing is ever called.
	const (
		providerID = "test-openai-compat"
		modelID    = "test-model"
	)
	cfg.Config().Providers.Set(providerID, config.ProviderConfig{
		ID:       providerID,
		Name:     "Test",
		Protocol: config.Protocol("openaicompat"),
		BaseURL:  "http://127.0.0.1:0/v1",
		APIKey:   "test",
		Models:   []config.ModelInfo{{ID: modelID, DefaultMaxTokens: 4096}},
	})
	cfg.OverridePreferredModel(config.SelectedModel{Provider: providerID, Model: modelID})
	cfg.SetupAgents()
	// Keep the prompt free of machine-specific text so the measured size is
	// the shipped one.
	cfg.Config().Options.SkillsPaths = nil
	cfg.Config().Options.ContextPaths = nil
	cfg.Config().Options.GlobalContextPaths = nil

	allSkills, activeSkills := discoverSkills(cfg)
	coord = &coordinator{
		cfg:          cfg,
		sessions:     env.sessions,
		messages:     env.messages,
		permissions:  env.permissions,
		history:      env.history,
		filetracker:  *env.filetracker,
		agents:       map[string]SessionAgent{},
		allSkills:    allSkills,
		activeSkills: activeSkills,
		skillTracker: skills.NewTracker(activeSkills),
	}

	p, err := coderPrompt()
	require.NoError(t, err)
	sysPrompt, err = p.BuildBaseline()
	require.NoError(t, err)

	return sysPrompt, cfg.Config().Agents[config.AgentCoder], coord
}

func TestPrefixBudget(t *testing.T) {
	sysPrompt, coderCfg, coord := prefixBaselineCatalogue(t)

	agentTools, err := coord.buildTools(context.Background(), coderCfg, false)
	require.NoError(t, err)
	require.NoError(t, coord.readyWg.Wait())
	t.Cleanup(coord.Close)

	llmTools := buildLLMTools(agentTools)
	sysTokens := approxTokenCount(sysPrompt)
	toolTokens := toolSchemaTokens(llmTools)

	t.Logf("prefix baseline: sys=%d tool=%d total=%d over %d tools", sysTokens, toolTokens,
		sysTokens+toolTokens, len(llmTools))

	require.LessOrEqual(t, sysTokens+toolTokens, int64(prefixBudgetTokens),
		"shipped default prefix (template + builtin skills + default tool catalogue) over budget: move workflows into skills instead of into descriptions")
	require.LessOrEqual(t, len(llmTools), maxToolCatalogueSize,
		"default tool catalogue grew past the budget's assumptions")

	for _, tool := range llmTools {
		toolTokens := approxTokenCount(tool.Description + string(tool.InputSchema))
		require.LessOrEqual(t, toolTokens, int64(maxToolPrefixTokens),
			"default tool %q costs %d tokens; a description that big is a playbook - move it into a skill", tool.Name, toolTokens)
	}
}
