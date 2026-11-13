package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestModelInfoAcceptsUnifiedAndLegacyKeys pins the vocabulary migration: the
// unified keys (ctx_size, output_tokens, provider_max_output_tokens) are the
// ones written and documented, while the names this struct used before
// (context_window, default_max_tokens, max_output_tokens) keep working so an
// existing tigerAgent.json is not broken by the rename.
func TestModelInfoAcceptsUnifiedAndLegacyKeys(t *testing.T) {
	t.Parallel()

	var legacy ModelInfo
	require.NoError(t, json.Unmarshal([]byte(
		`{"id":"m","context_window":128000,"default_max_tokens":4096,"max_output_tokens":65536}`), &legacy))
	require.Equal(t, int64(128000), legacy.ContextWindow)
	require.Equal(t, int64(4096), legacy.DefaultMaxTokens)
	require.Equal(t, int64(65536), legacy.MaxOutputTokens)

	var unified ModelInfo
	require.NoError(t, json.Unmarshal([]byte(
		`{"id":"m","ctx_size":200000,"output_tokens":8192,"provider_max_output_tokens":16384}`), &unified))
	require.Equal(t, int64(200000), unified.ContextWindow)
	require.Equal(t, int64(8192), unified.DefaultMaxTokens)
	require.Equal(t, int64(16384), unified.MaxOutputTokens)

	// The unified key wins when a file carries both.
	var both ModelInfo
	require.NoError(t, json.Unmarshal([]byte(
		`{"id":"m","ctx_size":200000,"context_window":1,"output_tokens":10,"default_max_tokens":1}`), &both))
	require.Equal(t, int64(200000), both.ContextWindow)
	require.Equal(t, int64(10), both.DefaultMaxTokens)

	// Marshalling writes the unified names only.
	out, err := json.Marshal(ModelInfo{ID: "m", ContextWindow: 128000, DefaultMaxTokens: 4096})
	require.NoError(t, err)
	require.Contains(t, string(out), `"ctx_size":128000`)
	require.Contains(t, string(out), `"output_tokens":4096`)
	require.NotContains(t, string(out), "context_window")
}
