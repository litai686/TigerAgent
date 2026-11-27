package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func newSeedingTestStore(t *testing.T) (*ConfigStore, string) {
	t.Helper()
	globalPath := filepath.Join(t.TempDir(), appName+".json")
	// workingDir is intentionally empty: autoReload skips the expensive
	// reload path, so the test only exercises the write itself.
	return &ConfigStore{
		config:         &Config{},
		globalDataPath: globalPath,
	}, globalPath
}

func TestEnsureDefaultWorkDir_SeedsEmptyList(t *testing.T) {
	store, globalPath := newSeedingTestStore(t)
	homeDir := t.TempDir()

	require.Equal(t, "home", DefaultWorkDirName, "default work directory name is part of the startup contract")

	got, err := EnsureDefaultWorkDir(store, homeDir)
	require.NoError(t, err)
	want := filepath.Join(homeDir, DefaultWorkDirName)
	require.Equal(t, want, got)

	info, err := os.Stat(want)
	require.NoError(t, err)
	require.True(t, info.IsDir(), "default work directory must exist")

	dataDir := filepath.Join(want, defaultDataDirectory)
	require.FileExists(t, filepath.Join(dataDir, InitFlagFilename), "project must be marked initialized")
	require.FileExists(t, filepath.Join(dataDir, ".gitignore"))

	require.Equal(t, []WorkDirEntry{{Path: want, IsDefault: true}}, store.Config().WorkDirectories)

	data, err := os.ReadFile(globalPath)
	require.NoError(t, err)
	require.Contains(t, string(data), `"work_directories"`)
	require.Contains(t, string(data), `"is_default": true`)
}

func TestEnsureDefaultWorkDir_KeepsExistingList(t *testing.T) {
	store, _ := newSeedingTestStore(t)
	existing := []WorkDirEntry{{Path: filepath.Join(t.TempDir(), "proj"), IsDefault: true}}
	store.config = &Config{WorkDirectories: existing}
	homeDir := t.TempDir()

	got, err := EnsureDefaultWorkDir(store, homeDir)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoDirExists(t, filepath.Join(homeDir, DefaultWorkDirName))
	require.Equal(t, existing, store.Config().WorkDirectories)
}

func TestEnsureDefaultWorkDir_KeepsExplicitlyEmptyList(t *testing.T) {
	store, globalPath := newSeedingTestStore(t)
	content := []byte(`{"work_directories":[]}`)
	require.NoError(t, os.WriteFile(globalPath, content, 0o600))
	store.config = &Config{WorkDirectories: []WorkDirEntry{}}
	homeDir := t.TempDir()

	got, err := EnsureDefaultWorkDir(store, homeDir)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoDirExists(t, filepath.Join(homeDir, DefaultWorkDirName))

	data, err := os.ReadFile(globalPath)
	require.NoError(t, err)
	require.Equal(t, content, data, "explicitly empty list must not be overwritten")
}

func TestEnsureDefaultWorkDir_RejectsEmptyHome(t *testing.T) {
	store, _ := newSeedingTestStore(t)

	_, err := EnsureDefaultWorkDir(store, "  ")
	require.Error(t, err)
}

// TestEnsureDefaultWorkDir_LoadedStore mirrors the server startup path: a
// full ConfigStore loaded from disk must both publish the new default in
// memory and persist it to the global data file.
func TestEnsureDefaultWorkDir_LoadedStore(t *testing.T) {
	globalDir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", globalDir)
	t.Setenv("TIGERAGENT_GLOBAL_DATA", globalDir)
	t.Setenv("TIGERAGENT_DISABLE_DEFAULT_PROVIDERS", "true")
	// DisableDefaultProviders requires at least one fully specified provider.
	require.NoError(t, os.WriteFile(
		filepath.Join(globalDir, appName+".json"),
		[]byte(`{"providers":{"local":{"type":"openai-compat","name":"Local","base_url":"http://127.0.0.1:1010/v1","models":[{"id":"m"}]}}}`),
		0o600,
	))

	store, err := Load(t.TempDir(), "", false)
	require.NoError(t, err)

	homeDir := t.TempDir()
	got, err := EnsureDefaultWorkDir(store, homeDir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(homeDir, DefaultWorkDirName), got)
	require.Equal(t, []WorkDirEntry{{Path: got, IsDefault: true}}, store.Config().WorkDirectories)

	data, err := os.ReadFile(GlobalConfigData())
	require.NoError(t, err)
	require.Contains(t, string(data), `"work_directories"`)
	require.Contains(t, string(data), `"is_default": true`)
}
