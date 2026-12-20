package config

import (
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/fsext"
)

const (
	InitFlagFilename = "init"

	// DefaultWorkDirName is the folder tigerAgent creates under the user's
	// home directory as the server's default work directory on first start.
	DefaultWorkDirName = "home"
)

type ProjectInitFlag struct {
	Initialized bool `json:"initialized"`
}

func Init(workingDir, dataDir string, debug bool) (*ConfigStore, error) {
	store, err := Load(workingDir, dataDir, debug)
	if err != nil {
		slog.Error("Config load failed", "evt", "config.error", "comp", "config", "stage", "read", "err", err)
		return nil, err
	}
	slog.Info("Config loaded", "evt", "config.load", "comp", "config", "config_path", GlobalConfig(), "ok", true, "fingerprint", configFingerprint(GlobalConfig()))
	return store, nil
}

func configFingerprint(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("missing/%d", len(path))
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum[:8])
}

// configSourceEntry is a config file sampled from disk once. Loading and
// fingerprinting share the same sampled bytes: re-reading at the end of a
// reload would record a concurrent external write that was never loaded as the
// new baseline, making every later reload skip it.
type configSourceEntry struct {
	path string
	data []byte
	err  error
}

func readConfigSource(path string) configSourceEntry {
	data, err := os.ReadFile(path)
	return configSourceEntry{path: path, data: data, err: err}
}

func snapshotConfigPaths(paths []string) []configSourceEntry {
	entries := make([]configSourceEntry, 0, len(paths))
	for _, path := range paths {
		entries = append(entries, readConfigSource(path))
	}
	return entries
}

func configSourceFingerprint(entries []configSourceEntry) string {
	h := sha256.New()
	for _, entry := range entries {
		fmt.Fprintf(h, "%s\x00", entry.path)
		if entry.err != nil {
			if os.IsNotExist(entry.err) {
				h.Write([]byte("missing\x00"))
			} else {
				fmt.Fprintf(h, "err:%v\x00", entry.err)
			}
			continue
		}
		fmt.Fprintf(h, "%d\x00", len(entry.data))
		h.Write(entry.data)
		h.Write([]byte{0})
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("%x", sum[:8])
}

func ProjectNeedsInitialization(store *ConfigStore) (bool, error) {
	if store == nil {
		return false, fmt.Errorf("config not loaded")
	}

	cfg := store.Config()
	flagFilePath := filepath.Join(cfg.Options.DataDirectory, InitFlagFilename)

	_, err := os.Stat(flagFilePath)
	if err == nil {
		return false, nil
	}

	if !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to check init flag file: %w", err)
	}

	someContextFileExists, err := contextPathsExist(store.WorkingDir())
	if err != nil {
		return false, fmt.Errorf("failed to check for context files: %w", err)
	}
	if someContextFileExists {
		return false, nil
	}

	// If the working directory has no non-ignored files, skip initialization step
	empty, err := dirHasNoVisibleFiles(store.WorkingDir())
	if err != nil {
		return false, fmt.Errorf("failed to check if directory is empty: %w", err)
	}
	if empty {
		return false, nil
	}

	return true, nil
}

func contextPathsExist(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}

	// Create a slice of lowercase filenames for lookup with slices.Contains
	var files []string
	for _, entry := range entries {
		if !entry.IsDir() {
			files = append(files, strings.ToLower(entry.Name()))
		}
	}

	// Check if any of the default context paths exist in the directory
	for _, path := range defaultContextPaths {
		// Extract just the filename from the path
		_, filename := filepath.Split(path)
		filename = strings.ToLower(filename)

		if slices.Contains(files, filename) {
			return true, nil
		}
	}

	return false, nil
}

// dirHasNoVisibleFiles returns true if the directory has no files/dirs after applying ignore rules.
func dirHasNoVisibleFiles(dir string) (bool, error) {
	files, _, err := fsext.ListDirectory(dir, nil, 1, 1)
	if err != nil {
		return false, err
	}
	return len(files) == 0, nil
}

func MarkProjectInitialized(store *ConfigStore) error {
	if store == nil {
		return fmt.Errorf("config not loaded")
	}
	return markDataDirInitialized(store.Config().Options.DataDirectory)
}

// markDataDirInitialized writes the init flag that makes
// ProjectNeedsInitialization treat the project as initialized.
func markDataDirInitialized(dataDir string) error {
	flagFilePath := filepath.Join(dataDir, InitFlagFilename)
	file, err := os.Create(flagFilePath)
	if err != nil {
		return fmt.Errorf("failed to create init flag file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("failed to close init flag file: %w", err)
	}
	return nil
}

// EnsureProjectDataDir creates the project data directory together with the
// .gitignore that keeps its contents out of git. Workspace creation and
// default work directory seeding share it so both produce identical data
// directories.
func EnsureProjectDataDir(dataDir string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("failed to create data directory: %q %w", dataDir, err)
	}
	gitIgnorePath := filepath.Join(dataDir, ".gitignore")
	if _, err := os.Stat(gitIgnorePath); os.IsNotExist(err) {
		if err := os.WriteFile(gitIgnorePath, []byte("*\n"), 0o644); err != nil {
			return fmt.Errorf("failed to create .gitignore file: %q %w", gitIgnorePath, err)
		}
	}
	return nil
}

// EnsureDefaultWorkDir gives the server a default work directory on first
// start. When work_directories has never been configured it creates
// <homeDir>/home, prepares the project data directory (.tigerAgent with the
// init flag, so the project counts as initialized), then seeds
// work_directories with that path as the single default entry.
//
// It returns the created path, or "" when work_directories was already
// configured. A persisted empty list counts as configured and is left alone:
// users may clear the list explicitly.
func EnsureDefaultWorkDir(store *ConfigStore, homeDir string) (string, error) {
	if store == nil {
		return "", fmt.Errorf("config not loaded")
	}
	if len(store.Config().WorkDirectories) > 0 || store.HasConfigField(ScopeGlobal, "work_directories") {
		return "", nil
	}
	homeDir = strings.TrimSpace(homeDir)
	if homeDir == "" {
		return "", fmt.Errorf("cannot resolve the user home directory")
	}

	dir := filepath.Join(homeDir, DefaultWorkDirName)
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if err := CreateInitializedProjectDir(dir); err != nil {
		return "", err
	}
	dirs := []WorkDirEntry{{Path: dir, IsDefault: true}}
	err := store.update(ScopeGlobal, func(c *Config) map[string]any {
		c.WorkDirectories = dirs
		return map[string]any{"work_directories": dirs}
	})
	if err != nil {
		return "", fmt.Errorf("failed to persist default work directory: %w", err)
	}
	return dir, nil
}

// CreateInitializedProjectDir creates dir if needed and initializes it as a
// tigerAgent project: <dir>/.tigerAgent exists, ignores its own contents in
// git, and carries the init flag so the project is not flagged as needing
// initialization.
func CreateInitializedProjectDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create work directory %q: %w", dir, err)
	}
	dataDir := filepath.Join(dir, defaultDataDirectory)
	if err := EnsureProjectDataDir(dataDir); err != nil {
		return err
	}
	return markDataDirInitialized(dataDir)
}

func HasInitialDataConfig(store *ConfigStore) bool {
	if store == nil {
		return false
	}
	cfgPath := GlobalConfigData()
	if _, err := os.Stat(cfgPath); err != nil {
		return false
	}
	return store.Config().IsConfigured()
}
