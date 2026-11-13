package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/prompt"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/skills"
)

// prefixTestCatalogue assembles the REAL coder tool catalogue through the
// production builder (coordinator.buildTools) and the REAL system prompt
// through the production prompt builder, for a default config. Nothing is
// hand-maintained here on purpose: a test that lists tools itself goes stale
// the moment a tool is added, which is exactly the drift the budget guards.
func prefixTestCatalogue(t *testing.T) (sysPrompt string, coderCfg config.Agent, coord *coordinator) {
	t.Helper()

	env := testEnv(t)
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
	cfg.Config().LSP = nil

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

	p, err := coderPrompt(prompt.WithWorkingDir(env.workingDir))
	require.NoError(t, err)
	sysPrompt, err = p.Build(context.Background(), providerID, modelID, cfg)
	require.NoError(t, err)

	return sysPrompt, cfg.Config().Agents[config.AgentCoder], coord
}

// TestPrefixBudget is the deterministic guard against silent prefix growth.
//
// Every wire request carries the system prompt plus the whole tool catalogue,
// whether or not a single tool is used: the cost is charged on every step of
// every turn and is deducted from the context budget before any conversation
// history fits. That text has drifted up before (the bash description once
// carried a 5.2k-char commit/PR playbook that now lives in the git-commit
// skill), and nothing in a normal test run notices a few hundred wasted
// characters per tool. This test measures the shipped catalogue and prompt,
// so a re-added playbook fails here instead of shrinking the work window on a
// user's machine.
func TestPrefixBudget(t *testing.T) {
	sysPrompt, coderCfg, coord := prefixTestCatalogue(t)

	agentTools, err := coord.buildTools(context.Background(), coderCfg, false)
	require.NoError(t, err)
	// The delegated tools build their sub-agents asynchronously; wait so the
	// temp trees are done with before the test cleans up.
	require.NoError(t, coord.readyWg.Wait())
	t.Cleanup(coord.Close)

	llmTools := buildLLMTools(agentTools)
	sysTokens := approxTokenCount(sysPrompt)
	toolTokens := toolSchemaTokens(llmTools)

	t.Logf("prefix: sys=%d tool=%d total=%d over %d tools", sysTokens, toolTokens,
		sysTokens+toolTokens, len(llmTools))

	require.LessOrEqual(t, sysTokens+toolTokens, int64(prefixBudgetTokens),
		"fixed prefix (system prompt + tool schemas) over budget: move workflows into skills instead of into descriptions")
	require.LessOrEqual(t, len(llmTools), maxToolCatalogueSize,
		"tool catalogue grew past the budget's assumptions")

	for _, tool := range llmTools {
		toolTokens := approxTokenCount(tool.Description + string(tool.InputSchema))
		require.LessOrEqual(t, toolTokens, int64(maxToolPrefixTokens),
			"tool %q costs %d tokens; a description that big is a playbook - move it into a skill", tool.Name, toolTokens)
	}
}
