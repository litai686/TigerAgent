package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/csync"
)

// TestEstimatePostSummarizePromptTokensIgnoresSummarizeInput pins the fix for
// the auto-summarize guard runaway: after compression, the next-request token
// estimate must reflect only the surviving conversation history plus the fixed
// system prompt + prompt prefix. It must NOT depend on the layered summarize
// call's own (huge, re-ingested) input tokens, which previously inflated
// currentSession.PromptTokens above the guard threshold and caused an infinite
// summarize -> re-queue loop.
func TestEstimatePostSummarizePromptTokensIgnoresSummarizeInput(t *testing.T) {
	t.Parallel()

	const systemPrompt = "You are a coding agent. Follow the user's instructions carefully and use the provided tools."
	const promptPrefix = "Context: you are editing files in the user's workspace."

	a := &sessionAgent{
		systemPrompt:       csync.NewValue(systemPrompt),
		systemPromptPrefix: csync.NewValue(promptPrefix),
	}

	postHistoryTokens := int64(6000)
	schemaTok := int64(0)

	got := a.estimatePostSummarizePromptTokens("s", postHistoryTokens, schemaTok)

	want := postHistoryTokens +
		schemaTok +
		approxTokenCount(systemPrompt) +
		approxTokenCount(promptPrefix)
	require.Equal(t, want, got, "estimate must equal post-history plus fixed system/prefix/schema overhead")

	require.Less(t, got, int64(45875),
		"post-summarize estimate must not carry the summarize call's own huge input")
}
