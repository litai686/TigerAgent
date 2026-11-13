package config

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// readConfigJSON reads and unmarshals the JSON config file at path.
func readConfigJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	baseDir := filepath.Dir(path)
	fileName := filepath.Base(path)
	b, err := fs.ReadFile(os.DirFS(baseDir), fileName)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(b, &out))
	return out
}

// readRecentModels reads the recent_models section from the config file.
func readRecentModels(t *testing.T, path string) []any {
	t.Helper()
	out := readConfigJSON(t, path)
	rm, ok := out["recent_models"].([]any)
	require.True(t, ok)
	return rm
}

// testStoreWithPath creates a ConfigStore backed by a Config for recent model tests.
func testStoreWithPath(cfg *Config, dir string) *ConfigStore {
	return &ConfigStore{
		config:         cfg,
		globalDataPath: filepath.Join(dir, "config.json"),
	}
}

// configWithRecents builds a Config seeded with the given recent models.
func configWithRecents(recents ...SelectedModel) *Config {
	return &Config{
		RecentModels: recents,
	}
}

func TestNextRecentModels_AddsToFront(t *testing.T) {
	t.Parallel()

	cfg := configWithRecents()
	updated, changed := nextRecentModels(cfg, SelectedModel{Provider: "openai", Model: "gpt-4o"})
	require.True(t, changed)
	require.Equal(t, []SelectedModel{{Provider: "openai", Model: "gpt-4o"}}, updated)
}

func TestNextRecentModels_DedupeAndMoveToFront(t *testing.T) {
	t.Parallel()

	cfg := configWithRecents(
		SelectedModel{Provider: "anthropic", Model: "claude"},
		SelectedModel{Provider: "openai", Model: "gpt-4o"},
	)
	updated, changed := nextRecentModels(cfg, SelectedModel{Provider: "openai", Model: "gpt-4o"})
	require.True(t, changed)
	require.Equal(t, []SelectedModel{
		{Provider: "openai", Model: "gpt-4o"},
		{Provider: "anthropic", Model: "claude"},
	}, updated)
}

func TestNextRecentModels_TrimsToMax(t *testing.T) {
	t.Parallel()

	var seed []SelectedModel
	for _, id := range []string{"m5", "m4", "m3", "m2", "m1"} {
		seed = append(seed, SelectedModel{Provider: "p", Model: id})
	}
	cfg := configWithRecents(seed...)

	updated, changed := nextRecentModels(cfg, SelectedModel{Provider: "p", Model: "m6"})
	require.True(t, changed)
	require.Len(t, updated, maxRecentModelsPerType)
	require.Equal(t, SelectedModel{Provider: "p", Model: "m6"}, updated[0])
	require.Equal(t, SelectedModel{Provider: "p", Model: "m2"}, updated[maxRecentModelsPerType-1])
}

func TestNextRecentModels_SkipsEmptyValues(t *testing.T) {
	t.Parallel()

	cfg := configWithRecents()
	_, changed := nextRecentModels(cfg, SelectedModel{Provider: "", Model: "m"})
	require.False(t, changed)
	_, changed = nextRecentModels(cfg, SelectedModel{Provider: "p", Model: ""})
	require.False(t, changed)
}

func TestNextRecentModels_NoChangeWhenAlreadyFront(t *testing.T) {
	t.Parallel()

	entry := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	cfg := configWithRecents(entry)
	_, changed := nextRecentModels(cfg, entry)
	require.False(t, changed)
}

func TestUpdatePreferredModel_PersistsModelAndRecents(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &Config{}
	cfg.setDefaults(dir, "")
	store := testStoreWithPath(cfg, dir)

	sel := SelectedModel{
		Provider: "openai",
		Model:    "gpt-4o",
		Thinking: &ThinkingConfig{Type: ThinkingDisabled},
	}
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, sel))

	// in-memory state (read through the store; copy-on-write publishes a
	// new Config, so the seed cfg pointer is intentionally unchanged).
	require.Equal(t, sel, store.Config().ActiveModel)
	require.Len(t, store.Config().RecentModels, 1)

	// persisted state
	rm := readRecentModels(t, store.globalDataPath)
	require.Len(t, rm, 1)
	item := rm[0].(map[string]any)
	require.Equal(t, "openai", item["provider"])
	require.Equal(t, "gpt-4o", item["model"])

	persistedConfig := readConfigJSON(t, store.globalDataPath)
	activeModel, ok := persistedConfig["model"].(map[string]any)
	require.True(t, ok)
	thinking, ok := activeModel["thinking"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "disabled", thinking["type"])
}

func TestUpdatePreferredModel_ReplacesActiveAndAppendsRecents(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &Config{}
	cfg.setDefaults(dir, "")
	store := testStoreWithPath(cfg, dir)

	largeModel := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	smallModel := SelectedModel{Provider: "anthropic", Model: "claude"}
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, largeModel))
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, smallModel))

	// Selecting another model replaces the active model and appends to the
	// recents list (newest first).
	another := SelectedModel{Provider: "google", Model: "gemini"}
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, another))

	require.Equal(t, another, store.Config().ActiveModel)
	require.Len(t, store.Config().RecentModels, 3)
	require.Equal(t, another, store.Config().RecentModels[0])
}

// TestConfig_UnmarshalRecentModelsToleratesObject verifies that a config file
// which stores recent_models as a JSON object (instead of the expected array)
// does not abort loading: the malformed field is dropped and the rest of the
// config still parses.
func TestConfig_UnmarshalRecentModelsToleratesObject(t *testing.T) {
	t.Parallel()

	data := []byte(`{
		"model": {"model": "gpt-4o", "provider": "openai"},
		"recent_models": {"model": "gpt-4o", "provider": "openai"},
		"providers": {
			"openai": {"base_url": "https://api.openai.com/v1", "models": [{"id": "gpt-4o"}]}
		}
	}`)

	var cfg Config
	require.NoError(t, json.Unmarshal(data, &cfg))
	require.Nil(t, cfg.RecentModels)
	require.Equal(t, "gpt-4o", cfg.ActiveModel.Model)
	require.Equal(t, "openai", cfg.ActiveModel.Provider)
}

// TestConfig_UnmarshalRecentModelsStillParsesArray verifies that a valid array
// form continues to be parsed normally.
func TestConfig_UnmarshalRecentModelsStillParsesArray(t *testing.T) {
	t.Parallel()

	data := []byte(`{
		"recent_models": [
			{"model": "gpt-4o", "provider": "openai"},
			{"model": "claude", "provider": "anthropic"}
		]
	}`)

	var cfg Config
	require.NoError(t, json.Unmarshal(data, &cfg))
	require.Len(t, cfg.RecentModels, 2)
	require.Equal(t, "anthropic", cfg.RecentModels[1].Provider)
}
