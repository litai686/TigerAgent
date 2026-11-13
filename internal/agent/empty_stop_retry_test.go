package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// TestEmptyStopRetry verifies that a local/small model emitting a degenerate
// empty "stop" response (no text AND no tool calls) mid-task is retried with a
// nudge rather than silently ending the turn. The mock returns an empty stop
// twice, then a real final answer; the agent loop must recover and surface it.
func TestEmptyStopRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")

		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// Count assistant turns already in the conversation = how many times
		// the model has been called this run.
		calls := 0
		for _, m := range body.Messages {
			if m.Role == llm.RoleAssistant {
				calls++
			}
		}

		var content string
		if calls < 2 {
			// Degenerate empty stop (no content) — the local-model failure.
			content = ""
		} else {
			content = "FINAL_ANALYSIS: the project is a Go CLI."
		}

		writeChunk := func(deltaRole, deltaContent, finish string) {
			chunk := map[string]any{
				"choices": []map[string]any{
					{
						"delta": map[string]any{
							"role":    deltaRole,
							"content": deltaContent,
						},
						"finish_reason": finish,
					},
				},
			}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		writeChunk("assistant", content, "stop")
		fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	client := llm.New(srv.URL, "")
	env := testEnv(t)
	lsTool := tools.NewLsTool(env.permissions, env.workingDir, config.ToolLs{})
	sa := testSessionAgent(env, client, client, "system", lsTool)

	sess, err := env.sessions.Create(context.Background(), "session")
	require.NoError(t, err)

	result, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "analyze the current project",
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	var sb strings.Builder
	for _, part := range result.Response.Content {
		if tc, ok := fantasy.AsMessagePart[fantasy.TextContent](part); ok {
			sb.WriteString(tc.Text)
		}
	}
	require.Contains(t, sb.String(), "FINAL_ANALYSIS",
		"empty-stop retries should recover and surface the final answer")
}
