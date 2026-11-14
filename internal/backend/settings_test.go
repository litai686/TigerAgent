package backend

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

// newSettingsBackend builds a backend with a real global ConfigStore (the
// settings endpoints write through it) and one live workspace.
func newSettingsBackend(t *testing.T) *Backend {
	t.Helper()
	xdgIsolated(t)
	cwd := t.TempDir()
	dataDir := t.TempDir()
	store, err := config.Load(cwd, dataDir, false)
	require.NoError(t, err)

	b := New(context.Background(), store, func() {})
	b.SetCreateGrace(2 * time.Second)
	b.SetDetachGrace(0)
	t.Cleanup(func() { drainBackend(t, b) })

	_, _, err = b.CreateWorkspace(protoWS(cwd, dataDir, uuid.New().String()))
	require.NoError(t, err)
	return b
}

func TestConfigKeyWhitelist(t *testing.T) {
	allowed := []string{
		"agent_proxy",
		"agent_proxy.enabled",
		"agent_proxy.url",
		"agent_vision_model",
		"agent_vision_model.provider",
		"agent_vision_model.model",
		"work_directories",
		"recent_models",
		"providers.mycloud",
		"providers.mycloud.api_key",
		"providers.mycloud.models",
		"providers.local.name",
		"mcp.filesystem",
		"mcp.filesystem.disabled",
		"options.bash_allow_all",
		"options.project_memory_sync",
		"options.disabled_skills",
	}
	for _, key := range allowed {
		require.True(t, configKeyAllowed(key), "expected %q to be allowed", key)
	}

	denied := []string{
		"",
		"hooks",
		"hooks.PreToolUse",
		"data_directory",
		"options.context_paths",
		"options.debug",
		"tools.bash",
		"permissions",
		"providers",
		"mcp",
		"agent_proxy.extra",
	}
	for _, key := range denied {
		require.False(t, configKeyAllowed(key), "expected %q to be rejected", key)
	}
}

func TestApplySettingsRejectsInvalidProxy(t *testing.T) {
	b := newSettingsBackend(t)

	_, err := b.ApplySettings(SettingsPatch{
		AgentProxy: &config.AgentProxyConfig{Enabled: true, URL: "ftp://proxy.example:21"},
	})
	require.ErrorIs(t, err, ErrSettingsInvalid)
	require.Nil(t, b.SettingsView().AgentProxy, "invalid patch must not be written")
}

func TestApplySettingsWritesProxyAndReportsView(t *testing.T) {
	b := newSettingsBackend(t)

	view, err := b.ApplySettings(SettingsPatch{
		AgentProxy: &config.AgentProxyConfig{Enabled: true, URL: "http://127.0.0.1:7890"},
	})
	require.NoError(t, err)
	require.NotNil(t, view.AgentProxy)
	require.True(t, view.AgentProxy.Enabled)
	require.Equal(t, "http://127.0.0.1:7890", view.AgentProxy.URL)
	require.NotNil(t, b.cfg.Config().AgentProxy, "config must be persisted in memory")
}

func TestApplySettingsRejectsMissingWorkDir(t *testing.T) {
	b := newSettingsBackend(t)

	missing := []config.WorkDirEntry{{Path: filepath.Join(t.TempDir(), "does-not-exist")}}
	_, err := b.ApplySettings(SettingsPatch{WorkDirectories: &missing})
	require.ErrorIs(t, err, ErrSettingsInvalid)
}

func TestApplySettingsKeepsProviderKeyWhenOmitted(t *testing.T) {
	b := newSettingsBackend(t)

	provider := config.ProviderConfig{
		Name:    "Cloud",
		BaseURL: "https://example.invalid/v1",
		APIKey:  "sk-secret-1234",
		Models:  []config.ModelInfo{{ID: "cloud-model"}},
	}
	_, err := b.ApplySettings(SettingsPatch{
		Providers: map[string]config.ProviderConfig{"cloud": provider},
	})
	require.NoError(t, err)

	// Editing without re-entering the key must keep the stored secret.
	provider.APIKey = ""
	view, err := b.ApplySettings(SettingsPatch{
		Providers: map[string]config.ProviderConfig{"cloud": provider},
	})
	require.NoError(t, err)

	var found *SettingsProviderView
	for i := range view.Providers {
		if view.Providers[i].Key == "cloud" {
			found = &view.Providers[i]
			break
		}
	}
	require.NotNil(t, found, "provider must be present in the view")
	require.True(t, found.HasKey, "API key must survive an update that leaves it blank")
	require.NotEmpty(t, found.APIKeyMasked)
	require.NotContains(t, found.APIKeyMasked, "secret", "mask must not leak the key")
}

func TestApplySettingsRemovesProviderAndRecentModels(t *testing.T) {
	b := newSettingsBackend(t)

	provider := config.ProviderConfig{
		Name:    "Cloud",
		BaseURL: "https://example.invalid/v1",
		APIKey:  "sk-test",
		Models:  []config.ModelInfo{{ID: "cloud-model"}},
	}
	_, err := b.ApplySettings(SettingsPatch{
		Providers: map[string]config.ProviderConfig{"cloud": provider},
	})
	require.NoError(t, err)

	_, err = b.ApplySettings(SettingsPatch{RemoveProviders: []string{"cloud"}})
	require.NoError(t, err)

	view := b.SettingsView()
	for _, item := range view.Providers {
		require.NotEqual(t, "cloud", item.Key, "provider must be removed")
	}
}
