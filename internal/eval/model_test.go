package eval

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

func TestResolveCloudModelSkipsLocalDefault(t *testing.T) {
	cfg := testConfig(
		map[string]config.ProviderConfig{
			"local": {
				ID:      "local",
				BaseURL: "http://127.0.0.1:8080/v1",
				Models:  []config.ModelInfo{{ID: "qwen3"}},
			},
			"cloud": {
				ID:      "cloud",
				BaseURL: "https://api.example.com/v1",
				APIKey:  "$EXAMPLE_KEY",
				Models:  []config.ModelInfo{{ID: "big-model"}},
			},
		},
		config.SelectedModel{Provider: "local", Model: "qwen3"},
	)

	model, err := ResolveCloudModel(cfg)
	require.NoError(t, err)
	assert.Equal(t, ModelRef{Provider: "cloud", Model: "big-model"}, model)
}

func TestResolveCloudModelPrefersActiveCloudModel(t *testing.T) {
	cfg := testConfig(
		map[string]config.ProviderConfig{
			"aaa": {
				ID:      "aaa",
				BaseURL: "https://aaa.example.com/v1",
				APIKey:  "$AAA_KEY",
				Models:  []config.ModelInfo{{ID: "aaa-mini"}},
			},
			"zzz": {
				ID:      "zzz",
				BaseURL: "https://zzz.example.com/v1",
				APIKey:  "$ZZZ_KEY",
				Models:  []config.ModelInfo{{ID: "zzz-large"}},
			},
		},
		config.SelectedModel{Provider: "zzz", Model: "zzz-large"},
	)

	model, err := ResolveCloudModel(cfg)
	require.NoError(t, err)
	assert.Equal(t, ModelRef{Provider: "zzz", Model: "zzz-large"}, model)
}

func TestResolveCloudModelRejectsLocalHostingProvider(t *testing.T) {
	cfg := testConfig(
		map[string]config.ProviderConfig{
			"mybox": {
				ID:      "mybox",
				BaseURL: "http://localhost:9000/v1",
				APIKey:  "$ANY",
				Models:  []config.ModelInfo{{ID: "mine"}},
			},
		},
		config.SelectedModel{Provider: "mybox", Model: "mine"},
	)

	_, err := ResolveCloudModel(cfg)
	require.ErrorIs(t, err, ErrNoCloudModel)
}

// A keyless cloud provider cannot be evaluated: every task would fail on auth
// and the run would be reported as a regression instead of a skip.
func TestResolveCloudModelSkipsProvidersWithoutCredentials(t *testing.T) {
	cfg := testConfig(
		map[string]config.ProviderConfig{
			"keyless": {
				ID:      "keyless",
				BaseURL: "https://keyless.example.com/v1",
				Models:  []config.ModelInfo{{ID: "some-model"}},
			},
			"keyed": {
				ID:      "keyed",
				BaseURL: "https://keyed.example.com/v1",
				APIKey:  "$KEYED",
				Models:  []config.ModelInfo{{ID: "good-model"}},
			},
		},
		config.SelectedModel{Provider: "keyless", Model: "some-model"},
	)

	model, err := ResolveCloudModel(cfg)
	require.NoError(t, err)
	assert.Equal(t, ModelRef{Provider: "keyed", Model: "good-model"}, model)

	onlyKeyless := testConfig(
		map[string]config.ProviderConfig{
			"keyless": {
				ID:      "keyless",
				BaseURL: "https://keyless.example.com/v1",
				Models:  []config.ModelInfo{{ID: "some-model"}},
			},
		},
		config.SelectedModel{Provider: "keyless", Model: "some-model"},
	)
	_, err = ResolveCloudModel(onlyKeyless)
	require.ErrorIs(t, err, ErrNoCloudModel)
}

func TestResolveCloudModelAcceptsBedrockAWSCredentials(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "token")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")

	cfg := testConfig(
		map[string]config.ProviderConfig{
			"bedrock": {
				ID:       "bedrock",
				Protocol: config.ProtocolBedrock,
				Models:   []config.ModelInfo{{ID: "claude-on-bedrock"}},
			},
		},
		config.SelectedModel{Provider: "bedrock", Model: "claude-on-bedrock"},
	)

	model, err := ResolveCloudModel(cfg)
	require.NoError(t, err)
	assert.Equal(t, ModelRef{Provider: "bedrock", Model: "claude-on-bedrock"}, model)
}

func TestResolveCloudModelWithoutProviders(t *testing.T) {
	_, err := ResolveCloudModel(nil)
	require.ErrorIs(t, err, ErrNoCloudModel)

	_, err = ResolveCloudModel(testConfig(nil, config.SelectedModel{}))
	require.ErrorIs(t, err, ErrNoCloudModel)
}

func TestModelRefKeyIsFileSafe(t *testing.T) {
	key := ModelRef{Provider: "open/router", Model: "gpt:4o"}.Key()
	assert.NotContains(t, key, "/")
	assert.NotContains(t, key, ":")
}
