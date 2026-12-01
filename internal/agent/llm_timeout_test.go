package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/llm"
)

// TestLLMClientOpts_IdleTimeout verifies that a provider's idle_timeout_seconds
// is translated into the LLM client's idle timeout. This is the fix for LLM
// turns being cut off with "stream idle timeout" while a slow local model is
// still processing a large prompt before emitting its first token.
func TestLLMClientOpts_IdleTimeout(t *testing.T) {
	c := &coordinator{}

	tests := []struct {
		name string
		secs *int
		want time.Duration
	}{
		{name: "unset uses client default", secs: nil, want: 10 * time.Minute},
		{name: "zero uses client default", secs: intPtr(0), want: 10 * time.Minute},
		{name: "positive overrides", secs: intPtr(900), want: 900 * time.Second},
		{name: "negative disables", secs: intPtr(-1), want: -time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.ProviderConfig{IdleTimeoutSeconds: tt.secs}
			opts := c.llmClientOpts(cfg)
			client := llm.New("http://localhost:1234/v1", "", opts...)
			require.Equal(t, tt.want, client.IdleTimeout())
		})
	}
}

func intPtr(n int) *int { return &n }
