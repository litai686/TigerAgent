package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// newSettingsStore builds a ConfigStore backed by a temp global data dir with
// the given initial tigerAgent.json contents ("" means no file yet).
func newSettingsStore(t *testing.T, initial string) (*ConfigStore, string) {
	t.Helper()
	dataDir := t.TempDir()
	configDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dataDir)
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", configDir)
	path := filepath.Join(dataDir, "tigerAgent.json")
	if initial != "" {
		require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	}
	store, err := Load(workDir, filepath.Join(workDir, ".tigerAgent"), false)
	require.NoError(t, err)
	return store, path
}

func requireAdminError(t *testing.T, err error, status int, code string) {
	t.Helper()
	require.Error(t, err)
	var ae *AdminError
	require.True(t, errors.As(err, &ae), "expected AdminError, got %T: %v", err, err)
	require.Equal(t, status, ae.Status, "status for %v", err)
	require.Equal(t, code, ae.Code, "code for %v", err)
	require.True(t, strings.HasPrefix(err.Error(), "["+code+"] "), "message format: %v", err)
}

func mustParsePatch(t *testing.T, body string) SettingsPatch {
	t.Helper()
	p, err := ParseSettingsPatch([]byte(body))
	require.NoError(t, err)
	return p
}

func readRawFile(t *testing.T, path string) gjson.Result {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, json.Valid(data), "config file must stay valid JSON: %s", string(data))
	return gjson.ParseBytes(data)
}

func TestSettingsViewDefaults(t *testing.T) {
	store, path := newSettingsStore(t, "")
	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.Equal(t, []DesktopWorkdir{{Path: home, IsDefault: true}}, view.Workdirs)
	require.Equal(t, SettingsLaunchParams{
		CtxSize:   128000,
		Port:      5678,
		Host:      "127.0.0.1",
		SplitMode: "layer",
		Reasoning: "auto",
	}, view.LaunchParams)
	require.Equal(t, SettingsUI{
		Theme:         "vscode",
		Language:      "zh",
		StatsSort:     "tokens",
		DecisionModes: map[string]string{},
		Skills:        map[string]DesktopSkillMeta{},
	}, view.UI)
	require.False(t, view.Debug.Logging)
	require.Nil(t, view.Agent.Model)
	require.Equal(t, "tigerAgent/auto-model", view.Agent.VisionModel)
	require.Equal(t, AgentProxyConfig{}, view.Agent.Proxy)
	require.False(t, view.Agent.AllowAllTools)
	require.False(t, view.Agent.LSPEnabled)
	require.True(t, view.Agent.ProjectMemorySync)
	require.False(t, view.Agent.BrowserEnabled)
	require.True(t, view.Agent.BrowserHeadless)
	require.Zero(t, view.Agent.MaxSummarizeTokens)

	_, statErr := os.Stat(path)
	require.True(t, os.IsNotExist(statErr), "GET must not write tigerAgent.json")
}

func TestSettingsViewExposesMaxSummarizeTokens(t *testing.T) {
	store, _ := newSettingsStore(t, `{"options": {"max_summarize_tokens": 50000}}`)
	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, int64(50000), view.Agent.MaxSummarizeTokens)
}

func TestSettingsPatchRoundTripAndNoOp(t *testing.T) {
	global := `{
  "custom_top": {"keep": true},
  "desktop": {"custom_desktop": 42},
  "providers": {"local": {"type": "openai-compat", "base_url": "http://127.0.0.1:5678/v1", "api_key": "x", "models": [{"id": "localModel"}]}}
}`
	store, path := newSettingsStore(t, global)
	before, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)

	body := `{
      "launch_params": {"ctx_size": 32768, "multi_gpu": true, "split_mode": "row", "tensor_split": "3,1", "main_gpu": 1, "device": "CUDA0", "host": "0.0.0.0", "port": 6000, "exclude_integrated": true, "reasoning": "on", "temperature": 0.7},
      "ui": {"theme": "dracula", "language": "en", "live_reasoning": true, "stats_sort": "rounds", "decision_modes": {"s1": "auto", "s2": "score"}, "skills": {"my-skill": {"sources": ["global", "project"], "store_name": "orig"}}},
      "debug": {"logging": true},
      "agent": {"vision_model": "tigerAgent/adm-models", "proxy": {"enabled": true, "url": "http://127.0.0.1:7890"}, "allow_all_tools": true, "lsp_enabled": true, "project_memory_sync": false, "browser_enabled": true, "browser_headless": false}
    }`
	patch := mustParsePatch(t, body)
	update, err := store.ValidateSettingsPatch(patch)
	require.NoError(t, err)
	require.Nil(t, update)
	changed, err := store.ApplySettingsPatch(patch)
	require.NoError(t, err)
	require.True(t, changed)

	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Greater(t, view.Revision, before.Revision)
	require.Equal(t, 32768, view.LaunchParams.CtxSize)
	require.Equal(t, 6000, view.LaunchParams.Port)
	require.Equal(t, "0.0.0.0", view.LaunchParams.Host)
	require.True(t, view.LaunchParams.MultiGPU)
	require.Equal(t, "row", view.LaunchParams.SplitMode)
	require.Equal(t, "3,1", view.LaunchParams.TensorSplit)
	require.Equal(t, 1, view.LaunchParams.MainGPU)
	require.Equal(t, "CUDA0", view.LaunchParams.Device)
	require.True(t, view.LaunchParams.ExcludeIntegrated)
	require.Equal(t, "on", view.LaunchParams.Reasoning)
	require.NotNil(t, view.LaunchParams.Temperature)
	require.InDelta(t, 0.7, *view.LaunchParams.Temperature, 1e-9)

	require.Equal(t, "dracula", view.UI.Theme)
	require.Equal(t, "en", view.UI.Language)
	require.True(t, view.UI.LiveReasoning)
	require.Equal(t, "rounds", view.UI.StatsSort)
	require.Equal(t, map[string]string{"s1": "auto", "s2": "score"}, view.UI.DecisionModes)
	require.Equal(t, map[string]DesktopSkillMeta{
		"my-skill": {Sources: []string{"global", "project"}, StoreName: "orig"},
	}, view.UI.Skills)

	require.True(t, view.Debug.Logging)
	require.Equal(t, "tigerAgent/auto-model", view.Agent.VisionModel)
	require.Equal(t, AgentProxyConfig{Enabled: true, URL: "http://127.0.0.1:7890"}, view.Agent.Proxy)
	require.True(t, view.Agent.AllowAllTools)
	require.True(t, view.Agent.LSPEnabled)
	require.False(t, view.Agent.ProjectMemorySync)
	require.True(t, view.Agent.BrowserEnabled)
	require.False(t, view.Agent.BrowserHeadless)

	raw, err := store.GlobalRaw()
	require.NoError(t, err)
	require.Contains(t, raw, "custom_top")
	desktop, ok := raw["desktop"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, desktop, "custom_desktop")

	dc, err := store.ReadDesktopConfig()
	require.NoError(t, err)
	require.True(t, dc.Options.AutoLSP)
	require.True(t, dc.Options.BashAllowAll)
	require.False(t, dc.Options.ProjectMemorySync)
	require.Equal(t, AgentProxyConfig{Enabled: true, URL: "http://127.0.0.1:7890"}, dc.AgentProxy)
	require.FileExists(t, path+".bak")

	rev := view.Revision
	changed, err = store.ApplySettingsPatch(patch)
	require.NoError(t, err)
	require.False(t, changed)
	view2, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, rev, view2.Revision)
}

func TestSettingsPatchValidationErrors(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"unknown top level", `{"nope": 1}`, 400, "settings:invalid_field"},
		{"workdirs via patch", `{"workdirs": []}`, 400, "settings:workdirs_endpoint"},
		{"unknown nested", `{"ui": {"foo": 1}}`, 400, "settings:invalid_field"},
		{"unknown launch key", `{"launch_params": {"foo": 1}}`, 400, "settings:invalid_field"},
		{"unknown agent key", `{"agent": {"foo": true}}`, 400, "settings:invalid_field"},
		{"wrong type", `{"launch_params": {"ctx_size": "abc"}}`, 400, "settings:invalid_field"},
		{"not object", `[1,2]`, 400, "settings:invalid_field"},
		{"invalid language", `{"ui": {"language": "fr"}}`, 400, "settings:invalid_language"},
		{"invalid theme empty", `{"ui": {"theme": ""}}`, 400, "settings:invalid_theme"},
		{"invalid theme too long", `{"ui": {"theme": "` + strings.Repeat("a", 33) + `"}}`, 400, "settings:invalid_theme"},
		{"invalid stats sort", `{"ui": {"stats_sort": "bad"}}`, 400, "settings:invalid_stats_sort"},
		{"invalid decision mode", `{"ui": {"decision_modes": {"s": "bad"}}}`, 400, "settings:invalid_decision_modes"},
		{"decision mode wrong type", `{"ui": {"decision_modes": {"s": 1}}}`, 400, "settings:invalid_field"},
		{"skills wrong type", `{"ui": {"skills": {"s": "bad"}}}`, 400, "settings:invalid_field"},
		{"ctx too small", `{"launch_params": {"ctx_size": 0}}`, 400, "settings:invalid_launch_params"},
		{"ctx too large", `{"launch_params": {"ctx_size": 1048577}}`, 400, "settings:invalid_launch_params"},
		{"port too large", `{"launch_params": {"port": 70000}}`, 400, "settings:invalid_launch_params"},
		{"host empty", `{"launch_params": {"host": "  "}}`, 400, "settings:invalid_launch_params"},
		{"bad split mode", `{"launch_params": {"split_mode": "bad"}}`, 400, "settings:invalid_launch_params"},
		{"bad tensor split", `{"launch_params": {"tensor_split": "1,,2"}}`, 400, "settings:invalid_launch_params"},
		{"negative tensor split", `{"launch_params": {"tensor_split": "-1,2"}}`, 400, "settings:invalid_launch_params"},
		{"bad main gpu", `{"launch_params": {"main_gpu": -1}}`, 400, "settings:invalid_launch_params"},
		{"bad reasoning", `{"launch_params": {"reasoning": "maybe"}}`, 400, "settings:invalid_launch_params"},
		{"temperature out of range", `{"launch_params": {"temperature": 3}}`, 400, "settings:invalid_launch_params"},
		{"vision empty provider", `{"agent": {"vision_model": {"provider": "", "model": "x"}}}`, 400, "config:invalid_vision_model"},
		{"vision bad string", `{"agent": {"vision_model": "noslash"}}`, 400, "config:invalid_vision_model"},
		{"vision wrong type", `{"agent": {"vision_model": 12}}`, 400, "config:invalid_vision_model"},
		{"proxy bad scheme", `{"agent": {"proxy": {"enabled": true, "url": "ftp://127.0.0.1:21"}}}`, 400, "config:invalid_proxy"},
		{"proxy unknown key", `{"agent": {"proxy": {"enabled": false, "url": "", "x": 1}}}`, 400, "settings:invalid_field"},
		{"model bad effort", `{"agent": {"model": {"provider": "p", "model": "m", "reasoning_effort": "ultra"}}}`, 400, "config:invalid_model"},
		{"model bad thinking", `{"agent": {"model": {"provider": "p", "model": "m", "thinking": {"type": "maybe"}}}}`, 400, "config:invalid_model"},
		{"model bad temperature", `{"agent": {"model": {"provider": "p", "model": "m", "temperature": 2}}}`, 400, "config:invalid_model"},
		{"model unknown key", `{"agent": {"model": {"provider": "p", "model": "m", "bogus": 1}}}`, 400, "settings:invalid_field"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseSettingsPatch([]byte(tc.body))
			requireAdminError(t, err, tc.status, tc.code)
		})
	}
}

func TestSettingsPatchInvalidModelAgainstStore(t *testing.T) {
	store, _ := newSettingsStore(t, "")
	patch := mustParsePatch(t, `{"agent": {"model": {}}}`)
	_, err := store.ValidateSettingsPatch(patch)
	requireAdminError(t, err, 400, "config:invalid_model")

	patch = mustParsePatch(t, `{"agent": {"model": {"provider": "p"}}}`)
	_, err = store.ValidateSettingsPatch(patch)
	requireAdminError(t, err, 400, "config:invalid_model")

	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Nil(t, view.Agent.Model)
	_, statErr := os.Stat(store.globalDataPath)
	require.True(t, os.IsNotExist(statErr))
}

func TestSettingsNullResets(t *testing.T) {
	initial := `{
  "desktop": {
    "launch_params": {"ctx_size": 1000, "host": "0.0.0.0"},
    "ui": {"theme": "dracula", "language": "en", "live_reasoning": true, "stats_sort": "rounds", "decision_modes": {"a": "auto"}, "skills": {"s": {"sources": ["global"], "store_name": "x"}}},
    "debug_logging": true
  },
  "agent_vision_model": {"provider": "tigerAgent", "model": "adm-models"},
  "agent_proxy": {"enabled": true, "url": "http://127.0.0.1:7890"},
  "options": {"bash_allow_all": true, "auto_lsp": false, "project_memory_sync": false},
  "browser": {"enabled": true, "headless": false},
  "model": {"provider": "local", "model": "localModel"},
  "providers": {"local": {"type": "openai-compat", "base_url": "http://127.0.0.1:5678/v1", "api_key": "x", "models": [{"id": "localModel"}]}}
}`
	store, path := newSettingsStore(t, initial)

	changed, err := store.ApplySettingsPatch(mustParsePatch(t, `{"launch_params": {"ctx_size": null}}`))
	require.NoError(t, err)
	require.True(t, changed)
	raw := readRawFile(t, path)
	require.False(t, raw.Get("desktop.launch_params.ctx_size").Exists())
	require.Equal(t, "0.0.0.0", raw.Get("desktop.launch_params.host").String())

	changed, err = store.ApplySettingsPatch(mustParsePatch(t, `{
      "launch_params": null,
      "ui": null,
      "debug": null,
      "agent": {"vision_model": null, "proxy": null, "allow_all_tools": null, "lsp_enabled": null, "project_memory_sync": null, "browser_enabled": null, "browser_headless": null}
    }`))
	require.NoError(t, err)
	require.True(t, changed)

	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, defaultSettingsLaunchParams(), view.LaunchParams)
	require.Equal(t, defaultSettingsUI(), view.UI)
	require.False(t, view.Debug.Logging)
	require.Equal(t, "tigerAgent/auto-model", view.Agent.VisionModel)
	require.Equal(t, AgentProxyConfig{}, view.Agent.Proxy)
	require.False(t, view.Agent.AllowAllTools)
	require.False(t, view.Agent.LSPEnabled)
	require.True(t, view.Agent.ProjectMemorySync)
	require.False(t, view.Agent.BrowserEnabled)
	require.True(t, view.Agent.BrowserHeadless)
	// The model is untouched by ApplySettingsPatch (handled by the backend).
	require.NotNil(t, view.Agent.Model)
	require.Equal(t, "local", view.Agent.Model.Provider)

	raw = readRawFile(t, path)
	require.False(t, raw.Get("desktop.ui").Exists())
	require.False(t, raw.Get("desktop.launch_params").Exists())
	require.False(t, raw.Get("desktop.debug_logging").Exists())
	require.False(t, raw.Get("agent_vision_model").Exists())
	require.False(t, raw.Get("agent_proxy").Exists())
	require.False(t, raw.Get("options.bash_allow_all").Exists())
	require.False(t, raw.Get("options.auto_lsp").Exists())
	require.False(t, raw.Get("options.project_memory_sync").Exists())
	require.False(t, raw.Get("browser.enabled").Exists())
	require.False(t, raw.Get("browser.headless").Exists())

	changed, err = store.ResetGlobalModel()
	require.NoError(t, err)
	require.True(t, changed)
	view, err = store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Nil(t, view.Agent.Model)
	changed, err = store.ResetGlobalModel()
	require.NoError(t, err)
	require.False(t, changed)
}

func TestSettingsDecisionModesAndSkillsMerge(t *testing.T) {
	store, path := newSettingsStore(t, `{}`)

	changed, err := store.ApplySettingsPatch(mustParsePatch(t, `{
      "ui": {
        "decision_modes": {"s1": "auto", "s2": "score"},
        "skills": {"skill-a": {"sources": ["global"], "store_name": "a"}}
      }
    }`))
	require.NoError(t, err)
	require.True(t, changed)

	changed, err = store.ApplySettingsPatch(mustParsePatch(t, `{"ui": {"decision_modes": {"s1": "bool", "s3": "text"}}}`))
	require.NoError(t, err)
	require.True(t, changed)
	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"s1": "bool", "s2": "score", "s3": "text"}, view.UI.DecisionModes)

	changed, err = store.ApplySettingsPatch(mustParsePatch(t, `{"ui": {"decision_modes": {"s2": null}, "skills": {"skill-b": {"store_name": "b"}}}}`))
	require.NoError(t, err)
	require.True(t, changed)
	view, err = store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"s1": "bool", "s3": "text"}, view.UI.DecisionModes)
	require.Contains(t, view.UI.Skills, "skill-a")
	require.Contains(t, view.UI.Skills, "skill-b")

	changed, err = store.ApplySettingsPatch(mustParsePatch(t, `{"ui": {"decision_modes": null, "skills": null}}`))
	require.NoError(t, err)
	require.True(t, changed)
	view, err = store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Empty(t, view.UI.DecisionModes)
	require.Empty(t, view.UI.Skills)
	raw := readRawFile(t, path)
	require.False(t, raw.Get("desktop.ui.decision_modes").Exists())
	require.False(t, raw.Get("desktop.ui.skills").Exists())
}

func TestSettingsVisionModelNormalization(t *testing.T) {
	initial := `{
  "providers": {
    "visioncloud": {"type": "openai-compat", "base_url": "https://example.com/v1", "api_key": "x", "models": [{"id": "gpt-4o", "supports_images": true}, {"id": "text-only", "supports_images": false}]}
  }
}`
	store, path := newSettingsStore(t, initial)

	// Unknown model falls back to the builtin model (legacy desktop behavior).
	changed, err := store.ApplySettingsPatch(mustParsePatch(t, `{"agent": {"vision_model": "unknown/model"}}`))
	require.NoError(t, err)
	require.False(t, changed, "fallback to builtin equals the effective default")
	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, "tigerAgent/auto-model", view.Agent.VisionModel)

	// A provider model that supports images is stored normalized.
	changed, err = store.ApplySettingsPatch(mustParsePatch(t, `{"agent": {"vision_model": "visioncloud/gpt-4o"}}`))
	require.NoError(t, err)
	require.True(t, changed)
	view, err = store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, "visioncloud/gpt-4o", view.Agent.VisionModel)
	raw := readRawFile(t, path)
	require.Equal(t, "visioncloud", raw.Get("agent_vision_model.provider").String())
	require.Equal(t, "gpt-4o", raw.Get("agent_vision_model.model").String())

	// Object form with the legacy builtin name is normalized to auto-model.
	changed, err = store.ApplySettingsPatch(mustParsePatch(t, `{"agent": {"vision_model": {"provider": "tigerAgent", "model": "admImage-model"}}}`))
	require.NoError(t, err)
	require.True(t, changed)
	view, err = store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, "tigerAgent/auto-model", view.Agent.VisionModel)

	// A model that does not support images also falls back to builtin.
	changed, err = store.ApplySettingsPatch(mustParsePatch(t, `{"agent": {"vision_model": "visioncloud/text-only"}}`))
	require.NoError(t, err)
	require.False(t, changed, "fallback to builtin equals the effective default")
	view, err = store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, "tigerAgent/auto-model", view.Agent.VisionModel)
}

func TestSettingsModelPatchMerge(t *testing.T) {
	initial := `{
  "model": {"provider": "deepseek", "model": "deepseek-chat", "reasoning_effort": "low", "temperature": 0.4, "top_p": 0.9},
  "providers": {"deepseek": {"type": "openai-compat", "base_url": "https://api.deepseek.com/v1", "api_key": "x", "models": [{"id": "deepseek-chat"}]}}
}`
	store, _ := newSettingsStore(t, initial)

	update, err := store.ValidateSettingsPatch(mustParsePatch(t, `{"agent": {"model": {"reasoning_effort": "high"}}}`))
	require.NoError(t, err)
	require.NotNil(t, update)
	require.False(t, update.Reset)
	require.Equal(t, "deepseek", update.Model.Provider)
	require.Equal(t, "deepseek-chat", update.Model.Model)
	require.Equal(t, "high", update.Model.ReasoningEffort)
	require.NotNil(t, update.Model.Temperature)
	require.InDelta(t, 0.4, *update.Model.Temperature, 1e-9)
	require.NotNil(t, update.Model.TopP)

	update, err = store.ValidateSettingsPatch(mustParsePatch(t, `{"agent": {"model": {"temperature": null}}}`))
	require.NoError(t, err)
	require.Nil(t, update.Model.Temperature)
	require.Equal(t, "low", update.Model.ReasoningEffort)

	_, err = store.ValidateSettingsPatch(mustParsePatch(t, `{"agent": {"model": {"provider": null}}}`))
	requireAdminError(t, err, 400, "config:invalid_model")

	update, err = store.ValidateSettingsPatch(mustParsePatch(t, `{"agent": {"model": {"reasoning_effort": "none"}}}`))
	require.NoError(t, err)
	require.Equal(t, "none", update.Model.ReasoningEffort)

	update, err = store.ValidateSettingsPatch(mustParsePatch(t, `{"agent": {"model": null}}`))
	require.NoError(t, err)
	require.True(t, update.Reset)

	update, err = store.ValidateSettingsPatch(mustParsePatch(t, `{"agent": {"model": {"reasoning_effort": "high", "think": true, "provider_options": {"k": "v"}}}}`))
	require.NoError(t, err)
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, update.Model))
	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.NotNil(t, view.Agent.Model)
	require.Equal(t, "deepseek", view.Agent.Model.Provider)
	require.Equal(t, "high", view.Agent.Model.ReasoningEffort)
	require.True(t, view.Agent.Model.Think)
	require.Equal(t, "v", view.Agent.Model.ProviderOptions["k"])
}

func TestLegacyBuiltinModelNamesNormalizeToAutoModel(t *testing.T) {
	store, _ := newSettingsStore(t, `{
  "model": {"provider": "tigerAgent", "model": "adm-models"},
  "agent_vision_model": {"provider": "tigerAgent", "model": "adm-models"},
  "recent_models": [{"provider": "tigerAgent", "model": "adm-models"}]
}`)
	cfg := store.Config()
	require.Equal(t, "tigerAgent", cfg.ActiveModel.Provider)
	require.Equal(t, "auto-model", cfg.ActiveModel.Model)
	require.NotNil(t, cfg.AgentVisionModel)
	require.Equal(t, "auto-model", cfg.AgentVisionModel.Model)
	require.Len(t, cfg.RecentModels, 1)
	require.Equal(t, "auto-model", cfg.RecentModels[0].Model)

	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.NotNil(t, view.Agent.Model)
	require.Equal(t, "auto-model", view.Agent.Model.Model)
	require.Equal(t, "tigerAgent/auto-model", view.Agent.VisionModel)

	update, err := store.ValidateSettingsPatch(mustParsePatch(t, `{"agent": {"model": {"provider": "tigerAgent", "model": "adm-models"}}}`))
	require.NoError(t, err)
	require.Equal(t, "auto-model", update.Model.Model)
}

func TestSettingsWorkdirsLifecycle(t *testing.T) {
	store, path := newSettingsStore(t, "")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	dirA := t.TempDir()
	dirB := t.TempDir()
	normA := NormalizeWorkdirPath(dirA)
	normB := NormalizeWorkdirPath(dirB)

	view, err := store.ReadDesktopWorkdirs()
	require.NoError(t, err)
	require.Equal(t, []DesktopWorkdir{{Path: home, IsDefault: true}}, view.Workdirs)
	_, statErr := os.Stat(path)
	require.True(t, os.IsNotExist(statErr))

	_, err = store.AddDesktopWorkdir(filepath.Join(t.TempDir(), "missing"), false)
	requireAdminError(t, err, 400, "settings:workdir_missing")
	filePath := filepath.Join(t.TempDir(), "a-file")
	require.NoError(t, os.WriteFile(filePath, []byte("x"), 0o600))
	_, err = store.AddDesktopWorkdir(filePath, false)
	requireAdminError(t, err, 400, "settings:workdir_missing")

	res, err := store.AddDesktopWorkdir(dirA, false)
	require.NoError(t, err)
	require.True(t, res.Changed)
	require.Equal(t, []DesktopWorkdir{{Path: home, IsDefault: true}, {Path: normA, IsDefault: false}}, res.Workdirs)
	raw := readRawFile(t, path)
	require.Equal(t, home, raw.Get("desktop.workdirs.0.path").String())
	require.True(t, raw.Get("desktop.workdirs.0.is_default").Bool())
	require.Equal(t, normA, raw.Get("desktop.workdirs.1.path").String())
	require.False(t, raw.Get("desktop.workdirs.1.is_default").Bool())

	revBefore := res.Revision
	res, err = store.AddDesktopWorkdir("  "+dirA+"  ", false)
	require.NoError(t, err)
	require.False(t, res.Changed)
	require.Equal(t, revBefore, res.Revision)
	require.Len(t, res.Workdirs, 2)

	res, err = store.AddDesktopWorkdir(dirB, true)
	require.NoError(t, err)
	require.True(t, res.Changed)
	require.Len(t, res.Workdirs, 3)
	require.Equal(t, normB, res.Workdirs[2].Path)
	require.True(t, res.Workdirs[2].IsDefault)
	for _, d := range res.Workdirs[:2] {
		require.False(t, d.IsDefault)
	}

	_, err = store.RemoveDesktopWorkdir(dirB)
	requireAdminError(t, err, 409, "settings:workdir_default")
	_, err = store.RemoveDesktopWorkdir(filepath.Join(t.TempDir(), "nope"))
	requireAdminError(t, err, 404, "settings:workdir_not_found")

	res, err = store.RemoveDesktopWorkdir(dirA)
	require.NoError(t, err)
	require.True(t, res.Changed)
	require.Equal(t, []DesktopWorkdir{{Path: home, IsDefault: false}, {Path: normB, IsDefault: true}}, res.Workdirs)

	_, err = store.SetDefaultDesktopWorkdir(filepath.Join(t.TempDir(), "nope"))
	requireAdminError(t, err, 404, "settings:workdir_not_found")
	res, err = store.SetDefaultDesktopWorkdir(home)
	require.NoError(t, err)
	require.True(t, res.Changed)
	require.True(t, res.Workdirs[0].IsDefault)
	require.False(t, res.Workdirs[1].IsDefault)
	revBefore = res.Revision
	res, err = store.SetDefaultDesktopWorkdir(home)
	require.NoError(t, err)
	require.False(t, res.Changed)
	require.Equal(t, revBefore, res.Revision)
}

func TestSettingsWorkdirsWindowsCaseDedupe(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only case-insensitive dedupe")
	}
	store, _ := newSettingsStore(t, `{}`)
	dir := t.TempDir()
	res, err := store.AddDesktopWorkdir(dir, false)
	require.NoError(t, err)
	require.True(t, res.Changed)
	res, err = store.AddDesktopWorkdir(strings.ToUpper(dir), false)
	require.NoError(t, err)
	require.False(t, res.Changed)
}

func TestSettingsWorkdirsValidate(t *testing.T) {
	store, path := newSettingsStore(t, `{}`)
	dirC := t.TempDir()
	dirD := t.TempDir()
	normC := NormalizeWorkdirPath(dirC)
	normD := NormalizeWorkdirPath(dirD)

	res, err := store.AddDesktopWorkdir(dirC, true)
	require.NoError(t, err)
	require.True(t, res.Workdirs[0].Path == defaultWorkdirHome())
	require.True(t, res.Workdirs[len(res.Workdirs)-1].IsDefault)
	_, err = store.AddDesktopWorkdir(dirD, false)
	require.NoError(t, err)

	before := store.Revision()
	val, err := store.ValidateDesktopWorkdirs()
	require.NoError(t, err)
	require.Empty(t, val.Removed)
	require.Equal(t, before, val.Revision)

	require.NoError(t, os.RemoveAll(dirC))
	val, err = store.ValidateDesktopWorkdirs()
	require.NoError(t, err)
	require.Equal(t, []string{normC}, val.Removed)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.Equal(t, home, val.Workdirs[0].Path)
	require.True(t, val.Workdirs[0].IsDefault)
	for _, d := range val.Workdirs {
		require.NotEqual(t, normC, d.Path)
	}
	require.Contains(t, val.Workdirs, DesktopWorkdir{Path: normD, IsDefault: false})

	view, err := store.ReadDesktopWorkdirs()
	require.NoError(t, err)
	for _, d := range view.Workdirs {
		require.NotEqual(t, normC, d.Path)
	}
	raw := readRawFile(t, path)
	require.Equal(t, home, raw.Get("desktop.workdirs.0.path").String())
	require.True(t, raw.Get("desktop.workdirs.0.is_default").Bool())
}

func importTestGlobal() string {
	return `{
  "providers": {
    "deepseek": {"type": "openai-compat", "base_url": "https://api.deepseek.com/v1", "api_key": "x", "models": [{"id": "deepseek-chat"}]},
    "prov": {"type": "openai-compat", "base_url": "https://example.com/v1", "api_key": "x", "models": [{"id": "vision", "supports_images": true}]}
  }
}`
}

func TestSettingsImportFirstSourcePreservesStoredWorkdirs(t *testing.T) {
	existingDir := t.TempDir()
	legacyDir1 := t.TempDir()
	legacyDir2 := t.TempDir()
	initialBytes, err := json.Marshal(map[string]any{
		"desktop": map[string]any{
			"workdirs": []any{
				map[string]any{"path": NormalizeWorkdirPath(existingDir), "is_default": true},
			},
		},
	})
	require.NoError(t, err)
	store, _ := newSettingsStore(t, string(initialBytes))

	res, err := store.ImportLegacyDesktopSettings("adm", map[string]any{
		"agent_workdirs": []any{
			map[string]any{"path": legacyDir1, "is_default": true},
			map[string]any{"path": legacyDir2, "is_default": false},
		},
	})
	require.NoError(t, err)
	require.True(t, res.Imported)
	require.True(t, res.Changed)

	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, []DesktopWorkdir{
		{Path: NormalizeWorkdirPath(existingDir), IsDefault: true},
		{Path: NormalizeWorkdirPath(legacyDir1), IsDefault: false},
		{Path: NormalizeWorkdirPath(legacyDir2), IsDefault: false},
	}, view.Workdirs)
}

func TestSettingsImportFirstSourceAndIdempotent(t *testing.T) {
	store, path := newSettingsStore(t, importTestGlobal())
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	legacy := map[string]any{
		"launch_params": map[string]any{
			"ctx_size": json.Number("32768"), "port": json.Number("5678"), "host": "0.0.0.0",
			"multi_gpu": true, "split_mode": "row", "tensor_split": "3,1", "main_gpu": json.Number("1"),
			"device": "CUDA0", "exclude_integrated": true, "reasoning": "on", "temperature": json.Number("0.7"),
		},
		"agent_workdirs": []any{
			map[string]any{"path": dir1, "is_default": false},
			map[string]any{"path": dir2, "is_default": true},
		},
		"language":                  "en",
		"agent_live_reasoning":      true,
		"debug_logging":             true,
		"agent_vision_model":        "prov/vision",
		"agent_proxy":               map[string]any{"enabled": true, "url": "http://127.0.0.1:7890"},
		"agent_allow_all_tools":     true,
		"agent_lsp_enabled":         false,
		"agent_project_memory_sync": false,
		"agent_browser_enabled":     true,
		"agent_browser_headless":    false,
		"agent_default_provider":    "deepseek",
		"agent_thinking_enabled":    true,
		"agent_reasoning_effort":    "high",
		"agent_temperature":         json.Number("0.6"),
		"agent_model_sync_pending":  false,
	}
	res, err := store.ImportLegacyDesktopSettings("adm", legacy)
	require.NoError(t, err)
	require.True(t, res.Imported)
	require.True(t, res.Changed)
	require.FileExists(t, path+".bak")

	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, []DesktopWorkdir{
		{Path: NormalizeWorkdirPath(dir1), IsDefault: false},
		{Path: NormalizeWorkdirPath(dir2), IsDefault: true},
	}, view.Workdirs)
	require.Equal(t, 32768, view.LaunchParams.CtxSize)
	require.Equal(t, "0.0.0.0", view.LaunchParams.Host)
	require.True(t, view.LaunchParams.MultiGPU)
	require.Equal(t, "row", view.LaunchParams.SplitMode)
	require.Equal(t, "3,1", view.LaunchParams.TensorSplit)
	require.Equal(t, 1, view.LaunchParams.MainGPU)
	require.Equal(t, "CUDA0", view.LaunchParams.Device)
	require.True(t, view.LaunchParams.ExcludeIntegrated)
	require.Equal(t, "on", view.LaunchParams.Reasoning)
	require.NotNil(t, view.LaunchParams.Temperature)
	require.InDelta(t, 0.7, *view.LaunchParams.Temperature, 1e-9)
	require.Equal(t, "en", view.UI.Language)
	require.True(t, view.UI.LiveReasoning)
	require.True(t, view.Debug.Logging)
	require.Equal(t, "prov/vision", view.Agent.VisionModel)
	require.Equal(t, AgentProxyConfig{Enabled: true, URL: "http://127.0.0.1:7890"}, view.Agent.Proxy)
	require.True(t, view.Agent.AllowAllTools)
	require.False(t, view.Agent.LSPEnabled)
	require.False(t, view.Agent.ProjectMemorySync)
	require.True(t, view.Agent.BrowserEnabled)
	require.False(t, view.Agent.BrowserHeadless)
	require.NotNil(t, view.Agent.Model)
	require.Equal(t, "deepseek", view.Agent.Model.Provider)
	require.Equal(t, "deepseek-chat", view.Agent.Model.Model)
	require.Equal(t, "high", view.Agent.Model.ReasoningEffort)
	require.NotNil(t, view.Agent.Model.Temperature)
	require.InDelta(t, 0.6, *view.Agent.Model.Temperature, 1e-9)

	raw := readRawFile(t, path)
	require.Equal(t, "adm", raw.Get("desktop.migrated_sources.0").String())
	require.Equal(t, "deepseek-chat", raw.Get("model.model").String())

	revBefore := res.Revision
	res, err = store.ImportLegacyDesktopSettings("adm", legacy)
	require.NoError(t, err)
	require.False(t, res.Imported)
	require.False(t, res.Changed)
	require.Equal(t, revBefore, res.Revision)
}

func TestSettingsImportSecondSourceFirstWins(t *testing.T) {
	store, _ := newSettingsStore(t, importTestGlobal())
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	dir3 := t.TempDir()
	first := map[string]any{
		"agent_workdirs": []any{
			map[string]any{"path": dir1, "is_default": true},
			map[string]any{"path": dir2, "is_default": false},
		},
		"language":               "en",
		"launch_params":          map[string]any{"ctx_size": json.Number("32768")},
		"agent_default_provider": "deepseek",
	}
	res, err := store.ImportLegacyDesktopSettings("adm", first)
	require.NoError(t, err)
	require.True(t, res.Imported)

	second := map[string]any{
		"agent_workdirs": []any{
			map[string]any{"path": dir3, "is_default": true},
			map[string]any{"path": dir1, "is_default": false},
		},
		"language":               "zh",
		"launch_params":          map[string]any{"ctx_size": json.Number("40960"), "host": "10.0.0.1"},
		"agent_default_provider": "prov/vision",
		"agent_live_reasoning":   true,
	}
	res, err = store.ImportLegacyDesktopSettings("adm-go", second)
	require.NoError(t, err)
	require.True(t, res.Imported)
	require.True(t, res.Changed)

	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	// Workdirs union keeps existing order/default and appends new entries.
	require.Equal(t, []DesktopWorkdir{
		{Path: NormalizeWorkdirPath(dir1), IsDefault: true},
		{Path: NormalizeWorkdirPath(dir2), IsDefault: false},
		{Path: NormalizeWorkdirPath(dir3), IsDefault: false},
	}, view.Workdirs)
	// First source wins for non-default desktop fields.
	require.Equal(t, "en", view.UI.Language)
	require.Equal(t, 32768, view.LaunchParams.CtxSize)
	// Default-valued fields are filled by the second source.
	require.Equal(t, "10.0.0.1", view.LaunchParams.Host)
	require.True(t, view.UI.LiveReasoning)
	// Model is kept (tigerAgent.json.model is non-empty, pending=false).
	require.Equal(t, "deepseek", view.Agent.Model.Provider)

	raw := readRawFile(t, store.globalDataPath)
	require.Equal(t, "adm", raw.Get("desktop.migrated_sources.0").String())
	require.Equal(t, "adm-go", raw.Get("desktop.migrated_sources.1").String())
}

func TestSettingsImportModelRules(t *testing.T) {
	cases := []struct {
		name         string
		legacy       map[string]any
		providerName string // optional provider display name in tigerAgent.json
		wantProvider string
		wantModel    string
		wantEffort   string
	}{
		{
			name:         "local alias",
			legacy:       map[string]any{"agent_default_provider": "local:foo", "agent_thinking_enabled": true, "agent_reasoning_effort": "low"},
			wantProvider: "local", wantModel: "localModel", wantEffort: "low",
		},
		{
			name:         "provider slash model",
			legacy:       map[string]any{"agent_default_provider": "prov/vision", "agent_thinking_enabled": true},
			wantProvider: "prov", wantModel: "vision", wantEffort: "medium",
		},
		{
			name:         "provider key first model",
			legacy:       map[string]any{"agent_default_provider": "deepseek", "agent_thinking_enabled": false, "agent_reasoning_effort": "high"},
			wantProvider: "deepseek", wantModel: "deepseek-chat", wantEffort: "none",
		},
		{
			name:         "empty provider defaults to local",
			legacy:       map[string]any{"agent_thinking_enabled": true, "agent_reasoning_effort": ""},
			wantProvider: "local", wantModel: "localModel", wantEffort: "medium",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := newSettingsStore(t, importTestGlobal())
			res, err := store.ImportLegacyDesktopSettings("adm", tc.legacy)
			require.NoError(t, err)
			require.True(t, res.Imported)
			view, err := store.ReadDesktopSettingsView()
			require.NoError(t, err)
			require.NotNil(t, view.Agent.Model)
			require.Equal(t, tc.wantProvider, view.Agent.Model.Provider)
			require.Equal(t, tc.wantModel, view.Agent.Model.Model)
			require.Equal(t, tc.wantEffort, view.Agent.Model.ReasoningEffort)
		})
	}
	t.Run("pending overwrites existing model", func(t *testing.T) {
		initial := `{"model": {"provider": "deepseek", "model": "deepseek-chat"}, "providers": {"deepseek": {"type": "openai-compat", "base_url": "https://api.deepseek.com/v1", "api_key": "x", "models": [{"id": "deepseek-chat"}]}, "prov": {"type": "openai-compat", "base_url": "https://example.com/v1", "api_key": "x", "models": [{"id": "vision", "supports_images": true}]}}}`
		store, _ := newSettingsStore(t, initial)
		res, err := store.ImportLegacyDesktopSettings("adm", map[string]any{
			"agent_default_provider":   "prov/vision",
			"agent_model_sync_pending": true,
			"agent_reasoning_effort":   "high",
			"agent_thinking_enabled":   true,
		})
		require.NoError(t, err)
		require.True(t, res.Changed)
		view, err := store.ReadDesktopSettingsView()
		require.NoError(t, err)
		require.NotNil(t, view.Agent.Model)
		require.Equal(t, "prov", view.Agent.Model.Provider)
		require.Equal(t, "vision", view.Agent.Model.Model)
		require.Equal(t, "high", view.Agent.Model.ReasoningEffort)
	})

	t.Run("unknown provider slug", func(t *testing.T) {
		model, ok := legacyModelSelection(map[string]any{}, map[string]any{
			"agent_default_provider": "My Provider",
			"agent_thinking_enabled": true,
		})
		require.True(t, ok)
		require.Equal(t, "My Provider", model.Provider)
		require.Equal(t, "my-provider", model.Model)
		require.Equal(t, "medium", model.ReasoningEffort)
	})

	t.Run("out-of-range temperature dropped", func(t *testing.T) {
		model, ok := legacyModelSelection(map[string]any{}, map[string]any{
			"agent_default_provider": "local",
			"agent_thinking_enabled": true,
			"agent_temperature":      1.5,
		})
		require.True(t, ok)
		require.Nil(t, model.Temperature)

		model, ok = legacyModelSelection(map[string]any{}, map[string]any{
			"agent_default_provider": "local",
			"agent_thinking_enabled": true,
			"agent_temperature":      json.Number("0.7"),
		})
		require.True(t, ok)
		require.NotNil(t, model.Temperature)
		require.InDelta(t, 0.7, *model.Temperature, 1e-9)
	})

	t.Run("existing model kept when not pending", func(t *testing.T) {
		initial := `{"model": {"provider": "deepseek", "model": "deepseek-chat"}, "providers": {"deepseek": {"type": "openai-compat", "base_url": "https://api.deepseek.com/v1", "api_key": "x", "models": [{"id": "deepseek-chat"}]}}}`
		store, _ := newSettingsStore(t, initial)
		_, err := store.ImportLegacyDesktopSettings("adm", map[string]any{
			"agent_default_provider":   "local",
			"agent_model_sync_pending": false,
		})
		require.NoError(t, err)
		view, err := store.ReadDesktopSettingsView()
		require.NoError(t, err)
		require.Equal(t, "deepseek", view.Agent.Model.Provider)
	})
}

func TestSettingsImportMirrorsOnlyFallbackDefaults(t *testing.T) {
	initial := `{
  "agent_vision_model": {"provider": "other", "model": "img"},
  "agent_proxy": {"enabled": true, "url": "http://127.0.0.1:9999"},
  "options": {"auto_lsp": false, "project_memory_sync": true, "bash_allow_all": false},
  "browser": {"enabled": false, "headless": true},
  "providers": {
    "prov": {"type": "openai-compat", "base_url": "https://example.com/v1", "api_key": "x", "models": [{"id": "vision", "supports_images": true}]},
    "other": {"type": "openai-compat", "base_url": "https://example.com/v1", "api_key": "x", "models": [{"id": "img", "supports_images": true}]}
  }
}`
	store, _ := newSettingsStore(t, initial)
	legacy := map[string]any{
		"agent_vision_model":        "prov/vision",
		"agent_proxy":               map[string]any{"enabled": false, "url": "http://127.0.0.1:1111"},
		"agent_allow_all_tools":     true,
		"agent_lsp_enabled":         true,
		"agent_project_memory_sync": false,
		"agent_browser_enabled":     true,
		"agent_browser_headless":    false,
		"language":                  "en",
	}
	res, err := store.ImportLegacyDesktopSettings("adm", legacy)
	require.NoError(t, err)
	require.True(t, res.Changed)
	view, err := store.ReadDesktopSettingsView()
	require.NoError(t, err)
	require.Equal(t, "other/img", view.Agent.VisionModel)
	require.Equal(t, AgentProxyConfig{Enabled: true, URL: "http://127.0.0.1:9999"}, view.Agent.Proxy)
	require.True(t, view.Agent.AllowAllTools)
	require.True(t, view.Agent.LSPEnabled)
	require.False(t, view.Agent.ProjectMemorySync)
	require.True(t, view.Agent.BrowserEnabled)
	require.False(t, view.Agent.BrowserHeadless)
	require.Equal(t, "en", view.UI.Language)
}

func TestSettingsImportLegacyWorkdirFromSingleField(t *testing.T) {
	store, _ := newSettingsStore(t, `{}`)
	dir := t.TempDir()
	res, err := store.ImportLegacyDesktopSettings("adm", map[string]any{"agent_workdir": dir})
	require.NoError(t, err)
	require.True(t, res.Changed)
	view, err := store.ReadDesktopWorkdirs()
	require.NoError(t, err)
	require.Equal(t, []DesktopWorkdir{{Path: NormalizeWorkdirPath(dir), IsDefault: true}}, view.Workdirs)
}

func TestSettingsImportRejectsUnknownSource(t *testing.T) {
	store, _ := newSettingsStore(t, `{}`)
	_, err := store.ImportLegacyDesktopSettings("other", map[string]any{})
	requireAdminError(t, err, 400, "settings:invalid_field")
}

func TestWorkspaceConfigCannotOverrideDesktop(t *testing.T) {
	dataDir := t.TempDir()
	configDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dataDir)
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", configDir)
	global := `{"desktop": {"ui": {"theme": "dracula", "language": "en"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "tigerAgent.json"), []byte(global), 0o600))

	wsDir := filepath.Join(workDir, ".tigerAgent")
	require.NoError(t, os.MkdirAll(wsDir, 0o755))
	wsCfg := `{"desktop": {"ui": {"theme": "solarized", "language": "zh"}}, "options": {"debug": true}}`
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, "tigerAgent.json"), []byte(wsCfg), 0o600))

	store, err := Load(workDir, wsDir, false)
	require.NoError(t, err)
	cfg := store.Config()
	require.NotNil(t, cfg.Desktop)
	require.NotNil(t, cfg.Desktop.UI)
	require.Equal(t, "dracula", cfg.Desktop.UI.Theme)
	require.Equal(t, "en", cfg.Desktop.UI.Language)
	require.True(t, cfg.Options.Debug)
}

func TestLoadFromConfigPathsDesktopOnlyFromGlobalData(t *testing.T) {
	dataDir := t.TempDir()
	configDir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dataDir)
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", configDir)
	globalPath := filepath.Join(dataDir, "tigerAgent.json")
	otherDir := t.TempDir()
	otherPath := filepath.Join(otherDir, "tigerAgent.json")
	require.NoError(t, os.WriteFile(globalPath, []byte(`{"desktop": {"ui": {"theme": "global-theme"}}}`), 0o600))
	require.NoError(t, os.WriteFile(otherPath, []byte(`{"desktop": {"ui": {"theme": "other-theme"}}}`), 0o600))

	cfg, loaded, err := loadFromConfigPaths([]string{globalPath, otherPath})
	require.NoError(t, err)
	require.Len(t, loaded, 2)
	require.NotNil(t, cfg.Desktop)
	require.NotNil(t, cfg.Desktop.UI)
	require.Equal(t, "global-theme", cfg.Desktop.UI.Theme)
}

func TestRemoveLegacyWorkDirectoriesKeepsDesktop(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tigerAgent.json")
	initial := `{
  "options": {"work_directories": [{"path": "F:\\proj\\a", "is_default": true}]},
  "desktop": {"workdirs": [{"path": "F:\\proj\\b", "is_default": true}]}
}`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dir)
	removeLegacyWorkDirectories()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(data, "options.work_directories").Exists())
	require.True(t, gjson.GetBytes(data, "desktop.workdirs").Exists())
	require.Equal(t, "F:\\proj\\b", gjson.GetBytes(data, "desktop.workdirs.0.path").String())
}

func TestCheckAndRestoreGlobalConfigWithDesktop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dir)
	path := filepath.Join(dir, "tigerAgent.json")
	valid := `{"desktop": {"workdirs": [{"path": "C:\\\\proj", "is_default": true}], "ui": {"theme": "dracula"}}}`
	require.NoError(t, os.WriteFile(path, []byte(valid), 0o600))

	status := CheckGlobalConfig()
	require.True(t, status.Main.Valid)
	require.Equal(t, "none", status.Action)

	require.NoError(t, os.WriteFile(path+".bak", []byte(valid), 0o600))
	require.NoError(t, os.WriteFile(path, []byte("{not-json"), 0o600))
	status = CheckGlobalConfig()
	require.False(t, status.Main.Valid)
	require.True(t, status.Backup.Valid)
	require.Equal(t, "restore", status.Action)

	require.NoError(t, RestoreGlobalFromBackup())
	require.True(t, CheckGlobalConfig().Main.Valid)
	restored, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "dracula", gjson.GetBytes(restored, "desktop.ui.theme").String())
}

func TestCloneDesktopSettingsDeepCopy(t *testing.T) {
	src := &DesktopSettings{
		Workdirs: []DesktopWorkdir{{Path: "/a", IsDefault: true}},
		UI: &DesktopUISettings{
			DecisionModes: map[string]string{"s": "auto"},
			Skills:        map[string]DesktopSkillMeta{"k": {Sources: []string{"global"}}},
		},
		MigratedSources: []string{"adm"},
	}
	dst := cloneDesktopSettings(src)
	dst.Workdirs[0].Path = "/b"
	dst.UI.DecisionModes["s"] = "text"
	dst.UI.Skills["k"].Sources[0] = "project"
	dst.MigratedSources[0] = "adm-go"

	require.Equal(t, "/a", src.Workdirs[0].Path)
	require.Equal(t, "auto", src.UI.DecisionModes["s"])
	require.Equal(t, "global", src.UI.Skills["k"].Sources[0])
	require.Equal(t, "adm", src.MigratedSources[0])
}
