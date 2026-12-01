package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// defaultLocalConfigJSON is the default model selection written to the global
// config file on first launch when no config exists yet. It points at the
// built-in pool provider; no local OpenAI-compatible server is assumed.
const defaultLocalConfigJSON = `{
  "model": {
    "provider": "tigerAgent",
    "model": "adm-models"
  }
}`

// EnsureDefaultConfig writes the default built-in-model configuration to the global
// config path (see GlobalConfig) the first time tigerAgent launches, i.e. when no
// config file exists there yet. It is safe to call on every launch: it is a
// no-op once the file already exists.
//
// The path honours the TIGERAGENT_GLOBAL_CONFIG environment variable.
func EnsureDefaultConfig() error {
	path := GlobalConfig()
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to check existing config %s: %w", path, err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(defaultLocalConfigJSON), 0o644); err != nil {
		return fmt.Errorf("failed to write default config %s: %w", path, err)
	}
	slog.Info("Created default built-in-model config", "path", path)
	return nil
}
