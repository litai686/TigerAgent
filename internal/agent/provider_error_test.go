package agent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// A provider that sends no title used to be stored as a bare "Provider Error"
// with the only clue — often a raw body fragment — hidden in the details field,
// so neither the chat bubble nor the database explained why the turn died.
func TestProviderErrorHeadlineAndDetail(t *testing.T) {
	t.Parallel()

	t.Run("silent provider falls back", func(t *testing.T) {
		err := &fantasy.ProviderError{StatusCode: 500}
		require.Equal(t, "Provider Error", providerErrorHeadline(err, "Provider Error"))
		require.Equal(t, "HTTP 500", providerErrorDetail(err))
	})

	t.Run("message becomes the headline", func(t *testing.T) {
		err := &fantasy.ProviderError{StatusCode: 400, Message: "  {\"model\":\"deepseek-v4.1-flash\"}  "}
		require.Equal(t, `{"model":"deepseek-v4.1-flash"}`, providerErrorHeadline(err, "Provider Error"))
		require.Equal(t, `HTTP 400: {"model":"deepseek-v4.1-flash"}`, providerErrorDetail(err))
	})

	t.Run("title keeps precedence and is tidy", func(t *testing.T) {
		err := &fantasy.ProviderError{StatusCode: 429, Title: "rate limited", Message: "slow down"}
		require.Equal(t, "Rate Limited", providerErrorHeadline(err, "Provider Error"))
		require.Equal(t, "HTTP 429: slow down", providerErrorDetail(err))
	})

	t.Run("multi-line messages collapse", func(t *testing.T) {
		err := &fantasy.ProviderError{Message: "first line\n\n   second   line"}
		require.Equal(t, "first line second line", providerErrorHeadline(err, "Provider Error"))
		require.Equal(t, "first line\n\n   second   line", providerErrorDetail(err))
	})

	t.Run("long messages are bounded", func(t *testing.T) {
		err := &fantasy.ProviderError{Message: strings.Repeat("x", 400)}
		headline := providerErrorHeadline(err, "Provider Error")
		require.Len(t, []rune(headline), 161)
		require.True(t, strings.HasSuffix(headline, "…"))
	})
}
