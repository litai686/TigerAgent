package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// TestAgentLoopRequestPrefixIsStable locks the invariant every provider prompt
// cache depends on: the leading system message and the tool catalogue are
// byte-identical on every step of a turn, and each step only APPENDS messages.
// Rewriting the prefix (system text, tool order, or an earlier message) makes
// the provider cache miss from that byte onward, so the whole conversation is
// re-billed at the uncached input rate — the single most expensive regression a
// long agent loop can have.
func TestAgentLoopRequestPrefixIsStable(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("ok"), nil
		},
	)
	model := &toolScriptModel{script: []string{tools.ViewToolName, tools.ViewToolName, ""}}
	sa := testSessionAgent(env, model, model, "stable system prompt", view).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "read x.txt",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)

	model.mu.Lock()
	reqs := make([]llm.Request, len(model.requests))
	copy(reqs, model.requests)
	model.mu.Unlock()
	require.GreaterOrEqual(t, len(reqs), 3, "expected one request per scripted step")

	first := reqs[0]
	require.NotEmpty(t, first.Tools)
	require.NotEmpty(t, first.Messages)
	require.Equal(t, llm.RoleSystem, first.Messages[0].Role,
		"the stable prefix must start with the single system message")

	firstToolsDigest := toolCatalogueDigest(first.Tools)
	firstSystem := first.Messages[0].RawText

	for i, req := range reqs {
		require.Equal(t, firstSystem, req.Messages[0].RawText,
			"step %d changed the system message: provider prompt cache is invalidated", i)
		require.Equal(t, firstToolsDigest, toolCatalogueDigest(req.Tools),
			"step %d changed the tool catalogue: provider prompt cache is invalidated", i)
		require.Equal(t, shortDigest(firstToolsDigest, firstSystem),
			shortDigest(toolCatalogueDigest(req.Tools), req.Messages[0].RawText),
			"step %d changed the logged prefix digest", i)

		if i == 0 {
			continue
		}
		// Every message the previous step sent must still be there, unchanged
		// and in the same position: the new request is a strict extension.
		prev := reqs[i-1].Messages
		require.Greater(t, len(req.Messages), len(prev))
		for j := range prev {
			require.Equal(t, prev[j], req.Messages[j],
				"step %d rewrote message %d: everything after it is a cache miss", i, j)
		}
	}
}
