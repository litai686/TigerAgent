package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// fakePNG is a byte stream that sniffs as image/png. view hands it over without
// decoding, so a full encoder is unnecessary.
var fakePNG = append([]byte("\x89PNG\r\n\x1a\n"), []byte(strings.Repeat("p", 128))...)

func writeRequestStream(w http.ResponseWriter, deltas ...map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, delta := range deltas {
		chunk := map[string]any{"choices": []map[string]any{{"delta": delta, "finish_reason": nil}}}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprintf(w, "data: [DONE]\n\n")
}

// A view call that returns an image must actually reach a vision-capable model:
// the follow-up request of the same run has to carry the image as an image_url
// part. Anything less (the image silently dropped with the tool result) makes
// the feature useless, so this asserts on the wire body itself.
func TestAgentLoopSendsViewedImageToVisionModel(t *testing.T) {
	env := testEnv(t)
	imagePath := filepath.Join(env.workingDir, "pic.png")
	require.NoError(t, os.WriteFile(imagePath, fakePNG, 0o644))

	var (
		agentRequests int
		firstBody     string
		followUpBody  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)

		// The desktop/TUI also asks for a session title in parallel; ignore it.
		if strings.Contains(body, "generate a short title") {
			writeRequestStream(w, map[string]any{"role": "assistant", "content": "Image test"})
			return
		}

		agentRequests++
		switch agentRequests {
		case 1:
			firstBody = body
			writeRequestStream(w,
				map[string]any{"role": "assistant", "content": "Looking at the image."},
				map[string]any{"tool_calls": []map[string]any{
					{"index": 0, "id": "call_1", "function": map[string]any{"name": "view", "arguments": `{"file_path":"pic.png"}`}},
				}},
			)
		case 2:
			followUpBody = body
			writeRequestStream(w, map[string]any{"role": "assistant", "content": "FINAL: a 1x1 PNG."})
		default:
			writeRequestStream(w, map[string]any{"role": "assistant", "content": "FINAL: a 1x1 PNG."})
		}
	}))
	t.Cleanup(srv.Close)

	client := llm.New(srv.URL, "")
	viewTool := tools.NewViewTool(nil, env.permissions, *env.filetracker, nil, env.workingDir, true, nil)
	model := Model{
		Client: client,
		ModelInfo: config.ModelInfo{
			ContextWindow:    200000,
			DefaultMaxTokens: 10000,
			SupportsImages:   true,
		},
	}
	agent := NewSessionAgent(SessionAgentOptions{
		Model:                     model,
		SystemPrompt:              "system",
		IsYolo:                    true,
		Sessions:                  env.sessions,
		Messages:                  env.messages,
		Tools:                     []fantasy.AgentTool{viewTool},
		DisableNarrativeStopRetry: true,
	})

	sess, err := env.sessions.Create(context.Background(), "session")
	require.NoError(t, err)

	_, err = agent.Run(context.Background(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "look at pic.png",
	})
	require.NoError(t, err)

	require.Equal(t, 2, agentRequests, "one tool-call round, then the answer")
	require.False(t, strings.Contains(firstBody, `"image_url"`), "the first request cannot contain the image yet")
	require.Contains(t, followUpBody, `"role":"tool"`, "the tool result travels as a tool message")
	require.Contains(t, followUpBody, `"tool_call_id":"call_1"`)
	require.Contains(t, followUpBody, `"image_url"`, "the viewed image must reach the model")
	require.Contains(t, followUpBody, "data:image/png;base64,")
	// The tool message itself must not be empty: strict upstreams reject that.
	require.NotContains(t, followUpBody, `{"role":"tool","content":"","tool_call_id":"call_1"}`)
}

// The text-only counterpart: the same view call must hand the model a text
// description from the vision bridge and no image parts, which would otherwise
// brick the conversation on a non-vision model.
func TestAgentLoopSendsImageDescriptionToTextOnlyModel(t *testing.T) {
	env := testEnv(t)
	imagePath := filepath.Join(env.workingDir, "pic.png")
	require.NoError(t, os.WriteFile(imagePath, fakePNG, 0o644))

	var (
		agentRequests int
		followUpBody  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, "generate a short title") {
			writeRequestStream(w, map[string]any{"role": "assistant", "content": "Image test"})
			return
		}
		agentRequests++
		if agentRequests == 1 {
			writeRequestStream(w,
				map[string]any{"role": "assistant", "content": "Looking at the image."},
				map[string]any{"tool_calls": []map[string]any{
					{"index": 0, "id": "call_1", "function": map[string]any{"name": "view", "arguments": `{"file_path":"pic.png"}`}},
				}},
			)
			return
		}
		followUpBody = body
		writeRequestStream(w, map[string]any{"role": "assistant", "content": "FINAL: described it."})
	}))
	t.Cleanup(srv.Close)

	client := llm.New(srv.URL, "")
	describe := func(_ context.Context, path, _ string) (string, error) {
		require.Equal(t, imagePath, path)
		return "DESCRIBED: a tiny PNG logo", nil
	}
	viewTool := tools.NewViewTool(nil, env.permissions, *env.filetracker, nil, env.workingDir, false, describe)
	model := Model{
		Client: client,
		ModelInfo: config.ModelInfo{
			ContextWindow:    200000,
			DefaultMaxTokens: 10000,
		},
	}
	agent := NewSessionAgent(SessionAgentOptions{
		Model:                     model,
		SystemPrompt:              "system",
		IsYolo:                    true,
		Sessions:                  env.sessions,
		Messages:                  env.messages,
		Tools:                     []fantasy.AgentTool{viewTool},
		DisableNarrativeStopRetry: true,
	})

	sess, err := env.sessions.Create(context.Background(), "session")
	require.NoError(t, err)

	_, err = agent.Run(context.Background(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "look at pic.png",
	})
	require.NoError(t, err)

	require.Equal(t, 2, agentRequests)
	require.Contains(t, followUpBody, "DESCRIBED: a tiny PNG logo", "the description must reach the model")
	require.NotContains(t, followUpBody, `"image_url"`, "text-only models must not receive image parts")
}
