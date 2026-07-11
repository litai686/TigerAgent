package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// defaultLocalConfigJSON is the default providers/models configuration written
// to the global config file on first launch when no config exists yet. It points
// admAgent at a local OpenAI-compatible server listening on 127.0.0.1:1010.
const defaultLocalConfigJSON = `{
  "providers": {
    "local": {
      "type": "openai-compat",
      "name": "Local",
      "base_url": "http://127.0.0.1:1010/v1",
      "models": [
        {
          "id": "localModel",
          "name": "Local Model",
          "context_window": 128000,
          "default_max_tokens": 35535
        }
      ]
    }
  },
  "models": {
    "large": {
      "provider": "local",
      "model": "localModel"
    },
    "small": {
      "provider": "local",
      "model": "localModel"
    }
  }
}`

// EnsureDefaultConfig writes the default local-model configuration to the global
// config path (see GlobalConfig) the first time admAgent launches, i.e. when no
// config file exists there yet. It is safe to call on every launch: it is a
// no-op once the file already exists.
//
// The path honours the ADMAGENT_GLOBAL_CONFIG environment variable.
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
	slog.Info("Created default local-model config", "path", path)
	return nil
}
