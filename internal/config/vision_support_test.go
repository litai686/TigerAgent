package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tigerAgent/tigerAgent/internal/csync"
)

func TestModelSupportsImages_BuiltinProviderAcceptsEveryName(t *testing.T) {
	t.Parallel()

	cfg := &Config{}

	assert.True(t, cfg.ModelSupportsImages("tigerAgent", DisplayModelName))
	assert.True(t, cfg.ModelSupportsImages("tigerAgent", "agent-models"), "legacy display model name must keep working")
	assert.True(t, cfg.ModelSupportsImages("tigerAgent", "anything"))
}

func TestModelSupportsImages_ConfiguredProvider(t *testing.T) {
	t.Parallel()

	cfg := &Config{Providers: csync.NewMapFrom(map[string]ProviderConfig{
		"vision": {ID: "vision", Models: []ModelInfo{{ID: "img", SupportsImages: true}, {ID: "text"}}},
	})}

	assert.True(t, cfg.ModelSupportsImages("vision", "img"))
	assert.False(t, cfg.ModelSupportsImages("vision", "text"))
	assert.False(t, cfg.ModelSupportsImages("vision", "missing"))
	assert.False(t, cfg.ModelSupportsImages("unknown", "img"))
	assert.False(t, (&Config{}).ModelSupportsImages("vision", "img"))
}

func TestModelSupportsImages_NilConfigOnlyBuiltin(t *testing.T) {
	t.Parallel()

	var cfg *Config
	assert.False(t, cfg.ModelSupportsImages("vision", "img"))
}
