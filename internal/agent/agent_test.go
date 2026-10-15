package agent

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"charm.land/x/vcr"
	"github.com/admAgent/admAgent/internal/agent/tools"
	"github.com/admAgent/admAgent/internal/config"
	"github.com/admAgent/admAgent/internal/llm"
	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/admAgent/admAgent/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/joho/godotenv/autoload"
)

func TestMain(m *testing.M) {
	slog.SetLogLoggerLevel(slog.LevelError)
	m.Run()
}

var modelPairs = []modelPair{
	{"glm-5.1", hyperBuilder("glm-5.1"), hyperBuilder("gpt-oss-120b")},
}

func getModels(t *testing.T, r *vcr.Recorder, pair modelPair) (llm.ModelRunner, llm.ModelRunner) {
	large, err := pair.largeModel(t, r)
	require.NoError(t, err)
	small, err := pair.smallModel(t, r)
	require.NoError(t, err)
	return large, small
}

func setupAgent(t *testing.T, pair modelPair) (SessionAgent, fakeEnv) {
	r := vcr.NewRecorder(t)
	large, small := getModels(t, r, pair)
	env := testEnv(t)

	createSimpleGoProject(t, env.workingDir)
	agent, err := coderAgent(r, env, large, small)
	require.NoError(t, err)
	return agent, env
}

func TestCoderAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows for now")
	}

	for _, pair := range modelPairs {
		t.Run(pair.name, func(t *testing.T) {
			t.Run("simple test", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "Hello",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)
				// Should have the agent and user message
				assert.Equal(t, len(msgs), 2)
			})
			t.Run("read a file", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)
				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "Read the go mod",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})

				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)
				foundFile := false
				var tcID string
			out:
				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.ViewToolName {
								tcID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == tcID {
								if strings.Contains(tr.Content, "module example.com/testproject") {
									foundFile = true
									break out
								}
							}
						}
					}
				}
				require.True(t, foundFile)
			})
			t.Run("update a file", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "update the main.go file by changing the print to say hello from admAgent",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundRead := false
				foundWrite := false
				var readTCID, writeTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.ViewToolName {
								readTCID = tc.ID
							}
							if tc.Name == tools.EditToolName || tc.Name == tools.WriteToolName {
								writeTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == readTCID {
								foundRead = true
							}
							if tr.ToolCallID == writeTCID {
								foundWrite = true
							}
						}
					}
				}

				require.True(t, foundRead, "Expected to find a read operation")
				require.True(t, foundWrite, "Expected to find a write operation")

				mainGoPath := filepath.Join(env.workingDir, "main.go")
				content, err := os.ReadFile(mainGoPath)
				require.NoError(t, err)
				require.Contains(t, strings.ToLower(string(content)), "hello from admAgent")
			})
			t.Run("bash tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "use bash to create a file named test.txt with content 'hello bash'. do not print its timestamp",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundBash := false
				var bashTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.BashToolName {
								bashTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == bashTCID {
								foundBash = true
							}
						}
					}
				}

				require.True(t, foundBash, "Expected to find a bash operation")

				testFilePath := filepath.Join(env.workingDir, "test.txt")
				content, err := os.ReadFile(testFilePath)
				require.NoError(t, err)
				require.Contains(t, string(content), "hello bash")
			})
			t.Run("download tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "download the file from https://example-files.online-convert.com/document/txt/example.txt and save it as example.txt",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundDownload := false
				var downloadTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.DownloadToolName {
								downloadTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == downloadTCID {
								foundDownload = true
							}
						}
					}
				}

				require.True(t, foundDownload, "Expected to find a download operation")

				examplePath := filepath.Join(env.workingDir, "example.txt")
				_, err = os.Stat(examplePath)
				require.NoError(t, err, "Expected example.txt file to exist")
			})
			t.Run("fetch tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "fetch the content from https://example-files.online-convert.com/website/html/example.html and tell me if it contains the word 'John Doe'",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundFetch := false
				var fetchTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.FetchToolName {
								fetchTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == fetchTCID {
								foundFetch = true
							}
						}
					}
				}

				require.True(t, foundFetch, "Expected to find a fetch operation")
			})
			t.Run("glob tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "use glob to find all .go files in the current directory",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundGlob := false
				var globTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.GlobToolName {
								globTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == globTCID {
								foundGlob = true
								require.Contains(t, tr.Content, "main.go", "Expected glob to find main.go")
							}
						}
					}
				}

				require.True(t, foundGlob, "Expected to find a glob operation")
			})
			t.Run("grep tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "use grep to search for the word 'package' in go files",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundGrep := false
				var grepTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.GrepToolName {
								grepTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == grepTCID {
								foundGrep = true
								require.Contains(t, tr.Content, "main.go", "Expected grep to find main.go")
							}
						}
					}
				}

				require.True(t, foundGrep, "Expected to find a grep operation")
			})
			t.Run("ls tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "use ls to list the files in the current directory",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundLS := false
				var lsTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.LSToolName {
								lsTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == lsTCID {
								foundLS = true
								require.Contains(t, tr.Content, "main.go", "Expected ls to list main.go")
								require.Contains(t, tr.Content, "go.mod", "Expected ls to list go.mod")
							}
						}
					}
				}

				require.True(t, foundLS, "Expected to find an ls operation")
			})
			t.Run("multiedit tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "use multiedit to change 'Hello, World!' to 'Hello, admAgent!' and add a comment '// Greeting' above the fmt.Println line in main.go",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundMultiEdit := false
				var multiEditTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.MultiEditToolName {
								multiEditTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == multiEditTCID {
								foundMultiEdit = true
							}
						}
					}
				}

				require.True(t, foundMultiEdit, "Expected to find a multiedit operation")

				mainGoPath := filepath.Join(env.workingDir, "main.go")
				content, err := os.ReadFile(mainGoPath)
				require.NoError(t, err)
				require.Contains(t, string(content), "Hello, admAgent!", "Expected file to contain 'Hello, admAgent!'")
			})
			t.Run("sourcegraph tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "use sourcegraph to search for 'func main' in Go repositories",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundSourcegraph := false
				var sourcegraphTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.SourcegraphToolName {
								sourcegraphTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == sourcegraphTCID {
								foundSourcegraph = true
							}
						}
					}
				}

				require.True(t, foundSourcegraph, "Expected to find a sourcegraph operation")
			})
			t.Run("write tool", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "use write to create a new file called config.json with content '{\"name\": \"test\", \"version\": \"1.0.0\"}'",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundWrite := false
				var writeTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == tools.WriteToolName {
								writeTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == writeTCID {
								foundWrite = true
							}
						}
					}
				}

				require.True(t, foundWrite, "Expected to find a write operation")

				configPath := filepath.Join(env.workingDir, "config.json")
				content, err := os.ReadFile(configPath)
				require.NoError(t, err)
				require.Contains(t, string(content), "test", "Expected config.json to contain 'test'")
				require.Contains(t, string(content), "1.0.0", "Expected config.json to contain '1.0.0'")
			})
			t.Run("parallel tool calls", func(t *testing.T) {
				agent, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Prompt:          "use glob to find all .go files and use ls to list the current directory, it is very important that you run both tool calls in parallel",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				var assistantMsg *message.Message
				var toolMsgs []message.Message

				for _, msg := range msgs {
					if msg.Role == message.Assistant && len(msg.ToolCalls()) > 0 {
						assistantMsg = &msg
					}
					if msg.Role == message.Tool {
						toolMsgs = append(toolMsgs, msg)
					}
				}

				require.NotNil(t, assistantMsg, "Expected to find an assistant message with tool calls")
				require.NotNil(t, toolMsgs, "Expected to find a tool message")

				toolCalls := assistantMsg.ToolCalls()
				require.GreaterOrEqual(t, len(toolCalls), 2, "Expected at least 2 tool calls in parallel")

				foundGlob := false
				foundLS := false
				var globTCID, lsTCID string

				for _, tc := range toolCalls {
					if tc.Name == tools.GlobToolName {
						foundGlob = true
						globTCID = tc.ID
					}
					if tc.Name == tools.LSToolName {
						foundLS = true
						lsTCID = tc.ID
					}
				}

				require.True(t, foundGlob, "Expected to find a glob tool call")
				require.True(t, foundLS, "Expected to find an ls tool call")

				require.GreaterOrEqual(t, len(toolMsgs), 2, "Expected at least 2 tool results in the same message")

				foundGlobResult := false
				foundLSResult := false

				for _, msg := range toolMsgs {
					for _, tr := range msg.ToolResults() {
						if tr.ToolCallID == globTCID {
							foundGlobResult = true
							require.Contains(t, tr.Content, "main.go", "Expected glob result to contain main.go")
							require.False(t, tr.IsError, "Expected glob result to not be an error")
						}
						if tr.ToolCallID == lsTCID {
							foundLSResult = true
							require.Contains(t, tr.Content, "main.go", "Expected ls result to contain main.go")
							require.False(t, tr.IsError, "Expected ls result to not be an error")
						}
					}
				}

				require.True(t, foundGlobResult, "Expected to find glob tool result")
				require.True(t, foundLSResult, "Expected to find ls tool result")
			})
		})
	}
}

func makeTestTodos(n int) []session.Todo {
	todos := make([]session.Todo, n)
	for i := range n {
		todos[i] = session.Todo{
			Status:  session.TodoStatusPending,
			Content: fmt.Sprintf("Task %d: Implement feature with some description that makes it realistic", i),
		}
	}
	return todos
}

func BenchmarkBuildSummaryPrompt(b *testing.B) {
	cases := []struct {
		name     string
		numTodos int
	}{
		{"0todos", 0},
		{"5todos", 5},
		{"10todos", 10},
		{"50todos", 50},
	}

	for _, tc := range cases {
		todos := makeTestTodos(tc.numTodos)

		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				_ = buildSummaryPrompt(todos)
			}
		})
	}
}

func TestPreparePrompt_FiltersImageAttachments(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	// User message with text, a text attachment, and an image attachment.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "hello world"},
			message.BinaryContent{Path: "notes.txt", MIMEType: "text/plain", Data: []byte("important notes")},
			message.BinaryContent{Path: "image.png", MIMEType: "image/png", Data: []byte("fake-image-data")},
		},
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)

	// When supportsImages is false, image attachments should be stripped.
	history, _ := agent.preparePrompt(ctx, msgs)
	// First message is the system reminder, second is the user message.
	require.Len(t, history, 2)
	require.Len(t, history[1].Content, 1)
	text, ok := fantasy.AsMessagePart[fantasy.TextPart](history[1].Content[0])
	require.True(t, ok)
	require.Contains(t, text.Text, "hello world")
	require.Contains(t, text.Text, "important notes")

	// 统一视觉链路：无论 supportsImages 取值，图片附件一律从历史剥离
	// （识别由服务端直调 describe / base64 内联，见 ingestAttachments）。
	history, _ = agent.preparePrompt(ctx, msgs)
	require.Len(t, history, 2)
	require.Len(t, history[1].Content, 1)
	text, ok = fantasy.AsMessagePart[fantasy.TextPart](history[1].Content[0])
	require.True(t, ok)
	require.Contains(t, text.Text, "hello world")
}

func TestPreparePrompt_OrphanedToolUse(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	// Create a user message.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "hello"},
		},
	})
	require.NoError(t, err)

	// Create an assistant message with a tool call but no tool result —
	// this simulates a cancelled/interrupted agent tool call.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: "let me check"},
			message.ToolCall{
				ID:       "call_orphaned_1",
				Name:     "agent",
				Input:    `{"prompt":"do something"}`,
				Finished: true,
			},
		},
	})
	require.NoError(t, err)

	// Create the next user message (the one that interrupted the tool call).
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "Fix #2"},
		},
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)

	history, _ := agent.preparePrompt(ctx, msgs)

	// The orphaned tool call must be dropped entirely: no tool_call part and
	// no synthetic tool result for it. The assistant's narrative text is kept.
	for _, msg := range history {
		for _, part := range msg.Content {
			if tc, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part); ok {
				require.NotEqual(t, "call_orphaned_1", tc.ToolCallID, "orphaned tool call should be dropped")
			}
			if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok {
				require.NotEqual(t, "call_orphaned_1", tr.ToolCallID, "orphaned call should not get a synthetic result")
			}
		}
	}
	foundText := false
	for _, msg := range history {
		for _, part := range msg.Content {
			if tp, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok && tp.Text == "let me check" {
				foundText = true
			}
		}
	}
	require.True(t, foundText, "assistant narrative text should be preserved")
}

func TestPreparePrompt_OrphanedToolUseMixed(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "hello"},
		},
	})
	require.NoError(t, err)

	// Assistant with 2 tool calls: one has a result, one is orphaned.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{
				ID:       "call_ok",
				Name:     "view",
				Input:    `{"path":"/foo"}`,
				Finished: true,
			},
			message.ToolCall{
				ID:       "call_orphaned",
				Name:     "agent",
				Input:    `{"prompt":"search"}`,
				Finished: true,
			},
		},
	})
	require.NoError(t, err)

	// Only one tool result — for call_ok.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{
				ToolCallID: "call_ok",
				Name:       "view",
				Content:    "file contents",
			},
		},
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)

	history, _ := agent.preparePrompt(ctx, msgs)

	// The orphaned call must be dropped; the successful call must be kept.
	droppedFound := false
	keptFound := false
	for _, msg := range history {
		for _, part := range msg.Content {
			if tc, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part); ok {
				switch tc.ToolCallID {
				case "call_orphaned":
					droppedFound = true
				case "call_ok":
					keptFound = true
				}
			}
		}
	}
	require.False(t, droppedFound, "orphaned tool call should be dropped")
	require.True(t, keptFound, "successful tool call should be kept")
	// No synthetic result for the orphaned call.
	for _, msg := range history {
		if msg.Role != fantasy.MessageRoleTool {
			continue
		}
		for _, part := range msg.Content {
			if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok {
				require.NotEqual(t, "call_orphaned", tr.ToolCallID, "orphaned call should not get a synthetic result")
			}
		}
	}
}

func TestPreparePrompt_OrphanedToolUse_DeletedFromStore(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "hello"}},
	})
	require.NoError(t, err)

	// Assistant message with ONLY an orphaned tool call (no text/reasoning):
	// it must be deleted entirely from the store, not merely dropped from the
	// wire, so it stops re-inflating recent_tokens every turn.
	orphanMsg, err := env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "call_orphaned", Name: "agent", Input: `{"prompt":"x"}`, Finished: true},
		},
	})
	require.NoError(t, err)

	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "Fix #2"}},
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	_, _ = agent.preparePrompt(ctx, msgs)

	// The whole orphaned message must be gone from the store.
	_, err = env.messages.Get(ctx, orphanMsg.ID)
	require.Error(t, err, "orphaned tool call message should be deleted from the store")

	// Partial orphan: a mixed assistant message (one ok call, one orphaned)
	// must be updated in place, keeping the ok call and dropping the orphan.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "call_ok", Name: "view", Input: `{"path":"/foo"}`, Finished: true},
			message.ToolCall{ID: "call_orphaned2", Name: "agent", Input: `{"prompt":"y"}`, Finished: true},
		},
	})
	require.NoError(t, err)
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.Tool,
		Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_ok", Name: "view", Content: "file contents"}},
	})
	require.NoError(t, err)

	msgs, err = env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	_, _ = agent.preparePrompt(ctx, msgs)

	// The mixed message must still exist but with only call_ok — the orphaned
	// call must be gone from the store.
	stored, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	foundOK := false
	for _, m := range stored {
		for _, tc := range m.ToolCalls() {
			require.NotEqual(t, "call_orphaned2", tc.ID, "orphaned tool call should be removed from the store")
			if tc.ID == "call_ok" {
				foundOK = true
			}
		}
	}
	require.True(t, foundOK, "successful tool call should remain in the store")
}

func TestClampContextUnderLimit(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	// Lead message (index 0) — must survive clamping.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: strings.Repeat("s", 40)}},
	})
	require.NoError(t, err)
	// Original task goal (user) — must survive clamping.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: strings.Repeat("g", 40)}},
	})
	require.NoError(t, err)
	// Several oversized recent steps that should be trimmed from the oldest.
	for i := 0; i < 5; i++ {
		_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.TextContent{Text: strings.Repeat("a", 400)}},
		})
		require.NoError(t, err)
	}

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	var tokens int64
	for _, m := range msgs {
		tokens += approxTokenCount(m.Content().Text)
	}

	before := len(msgs)
	// Tiny context window => very low clamp limit => oldest steps must drop.
	// No fixed overhead wired here, so the clamp falls back to contextLimit/4.
	msgs, tokens = agent.clampContextUnderLimit(ctx, msgs, tokens, sess.ID, 512, 0)
	after := len(msgs)

	require.Less(t, after, before, "clamp should have dropped some messages")
	require.Equal(t, message.Assistant, msgs[0].Role, "lead message (index 0) must survive")
	foundGoal := false
	for _, m := range msgs {
		if m.Role == message.User {
			foundGoal = true
		}
	}
	require.True(t, foundGoal, "user task goal must survive clamp")
}

// TestClampContextUnderLimitReservesFixedOverhead pins the summarize-resume
// loop fix: when a large fixed overhead (tool schemas) eats most of the
// context window, the clamp must target the TRUE remaining budget
// (contextLimit - fixedOverhead), not contextLimit/2. With contextLimit/2 the
// post-clamp history could still push the guard's committedTokens (which DOES
// count schemas) back over the 70% threshold, re-firing summarize on the next
// step. The new target leaves the next request safely under the guard.
func TestClampContextUnderLimitReservesFixedOverhead(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	// Lead summary (index 0) + user goal + 20 oversized assistant steps.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: strings.Repeat("s", 40)}},
	})
	require.NoError(t, err)
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: strings.Repeat("g", 40)}},
	})
	require.NoError(t, err)
	for i := 0; i < 20; i++ {
		_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.TextContent{Text: strings.Repeat("a", 400)}},
		})
		require.NoError(t, err)
	}

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	var tokens int64
	for _, m := range msgs {
		tokens += approxTokenCount(m.Content().Text)
	}

	// Simulate a 64k window where tool schemas consume ~36k tokens.
	const cw = 65536
	const fixedOverhead = 36000
	guardThreshold := contextLimit(cw) // 40632 (62% small-window rule)

	msgs, tokens = agent.clampContextUnderLimit(ctx, msgs, tokens, sess.ID, cw, fixedOverhead)

	// The surviving history must fit the true remaining budget so the next
	// request's committedTokens (= history + fixedOverhead) stays under the
	// guard threshold. We assert strictly: history + overhead < threshold.
	require.Less(t, tokens+fixedOverhead, guardThreshold,
		"clamped history + fixed overhead must stay under the guard threshold")
	// Core memory survives: lead (index 0) and the user goal must remain.
	require.Equal(t, message.Assistant, msgs[0].Role, "lead summary must survive")
	foundGoal := false
	for _, m := range msgs {
		if m.Role == message.User {
			foundGoal = true
		}
	}
	require.True(t, foundGoal, "user task goal must survive clamp")
}

// TestDeriveKeepRecentShrinksWithOverhead pins the companion fix: when fixed
// overhead dominates the window, the verbatim recent tail must shrink so it
// does not refill the budget and re-trigger summarize.
func TestDeriveKeepRecentShrinksWithOverhead(t *testing.T) {
	// No overhead: normal window-based choice (capped 12).
	require.Equal(t, 8, deriveKeepRecent(65536, 0))
	// 43k overhead exceeds the 62% small-window budget (40632) => clamp to floor 2.
	require.Equal(t, 2, deriveKeepRecent(65536, 43000))
	// Small overhead: still shrinks below the 8 the bare window would allow
	// (budget 40632-20000=20632 => 5).
	require.Equal(t, 5, deriveKeepRecent(65536, 20000))
	// Large window + modest overhead: budget is ample, no shrink below window default.
	require.Equal(t, 12, deriveKeepRecent(200000, 5000))
}

// TestDeriveKeepRecentCountEnforcesTokenBudget pins the second half of the tail
// fix: the count heuristic alone let a single oversized message (an 88KB model
// output kept "verbatim") blow past everything left under the guard, so the
// tail must also be cut by tokens.
func TestDeriveKeepRecentCountEnforcesTokenBudget(t *testing.T) {
	const cw, overhead = 65536, 16381
	budget := recentTailBudget(cw, overhead)
	require.Greater(t, budget, int64(0), "test needs a usable budget")

	msg := func(text string) message.Message {
		return message.Message{
			ID:    text[:min(len(text), 8)],
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.TextContent{Text: text}},
		}
	}

	// 6 small messages fit the budget: the count heuristic decides.
	small := make([]message.Message, 0, 8)
	small = append(small, msg("goal"))
	for i := 0; i < 7; i++ {
		small = append(small, msg("small tool result"))
	}
	kept, limited := deriveKeepRecentCount(small, 0, cw, overhead)
	require.False(t, limited, "small messages must not trigger the token cut")
	require.Equal(t, deriveKeepRecent(cw, overhead), kept)

	// One huge message inside the would-be tail: the token budget must cut the
	// tail below the count heuristic, but never below the floor that keeps the
	// turn alive. The huge message sits far enough from the end that the count
	// heuristic WOULD have kept it, which is exactly the case the budget must
	// override.
	huge := make([]message.Message, 0, 12)
	huge = append(huge, msg("goal"))
	for i := 0; i < 12; i++ {
		huge = append(huge, msg("small tool result"))
	}
	huge = append(huge, msg(strings.Repeat("x", int(budget*4)*3)))
	huge = append(huge, msg("small tool result"))
	huge = append(huge, msg("small tool result"))
	kept, limited = deriveKeepRecentCount(huge, 0, cw, overhead)
	require.True(t, limited, "an oversized message must trip the token cut")
	require.GreaterOrEqual(t, kept, minRecentTail)
	require.Less(t, kept, deriveKeepRecent(cw, overhead))

	// The goal is never part of the tail: keep can never exceed it.
	require.LessOrEqual(t, kept, len(huge)-1)
}

func TestRecentTailBudgetLeavesRoomForTheSummary(t *testing.T) {
	const cw = 65536
	budget := recentTailBudget(cw, 16381)
	require.Less(t, budget, committedGuardLimit(cw)-16381,
		"the tail budget must reserve room for the summary and the clamp margin")
	require.Greater(t, budget, int64(512), "the floor keeps the tail usable on tiny windows")

	// The tail must also leave the work window behind: sized up to the clamp's
	// own limit it lands the next request right under the guard and compaction
	// runs every few steps (field log: tail 1.9k → 16.6k while the landing
	// point rose 19k → 36k across four compactions).
	left := func(cw int64) int64 {
		return usableRequestBudget(cw, 16381) - int64(deriveSummaryMaxTokens(cw))*2 - recentTailBudget(cw, 16381)
	}
	require.GreaterOrEqual(t, left(cw), reservedWorkWindow(cw, 16381))
	require.GreaterOrEqual(t, left(int64(recommendedContextWindow)), int64(minUsableWorkWindow),
		"on the target window the whole work window survives the tail")
}

// TestCompactionTargetLeavesAWorkWindow pins the anti-thrash target: a
// compaction must land meaningfully BELOW the guard, otherwise the local-model
// runs compacted every ~4 steps (15-70s each).
func TestCompactionTargetLeavesAWorkWindow(t *testing.T) {
	const cw, overhead = 65536, 16381
	guard := committedGuardLimit(cw)
	target := compactionTargetBudget(cw, overhead)
	require.Greater(t, target, int64(0))
	require.Less(t, target, guard-overhead)
	require.Equal(t, int64(float64(guard-overhead)*compactionHeadroomRatio), target)

	// No usable budget (overhead eats the window): the target collapses to 0
	// rather than going negative, and the clamp's own floor takes over.
	require.Equal(t, int64(0), compactionTargetBudget(cw, guard+1))
}

// TestNextSummarizeResumeIsProgressAware pins the fix for the local-model
// symptom: a long turn that needs several compactions was killed by a
// per-turn cap even though every compaction worked.
func TestNextSummarizeResumeIsProgressAware(t *testing.T) {
	// A run that did real work before tripping resets the counter, so a long
	// productive turn never reaches the cap no matter how often it compacts.
	require.Equal(t, 1, nextSummarizeResume(compactionSignal{steps: compactionProgressSteps}, 4))
	require.Equal(t, 1, nextSummarizeResume(compactionSignal{steps: 12}, 99))

	// A run that re-trips after a step or two is a spin: the counter keeps
	// accumulating so the cap (maxSummarizeResumes) can end the turn.
	require.Equal(t, 5, nextSummarizeResume(compactionSignal{steps: 1}, 4))
	require.Equal(t, 2, nextSummarizeResume(compactionSignal{steps: compactionProgressSteps - 1}, 1))
}

func TestDedupeSummaryDigest(t *testing.T) {
	text := strings.Join([]string{
		"[Session Facts]",
		"- Modified: internal/agent/agent.go",
		"The auth bug was fixed by refreshing the token after reset.",
		"",
		"---",
		"The auth bug was fixed by refreshing the token after reset.",
		"Short.",
		"Short.",
	}, "\n")
	merged, dropped := dedupeSummaryDigest(text)
	require.Equal(t, 1, dropped, "the repeated sentence must collapse")
	require.Equal(t, 1, strings.Count(merged, "refreshing the token"))
	// Structural lines and very short lines are preserved as written.
	require.Contains(t, merged, "[Session Facts]")
	require.Contains(t, merged, "---")
	require.Equal(t, 2, strings.Count(merged, "Short."))

	// Nothing to collapse -> identical text, zero count.
	same, n := dedupeSummaryDigest("a single line of prose")
	require.Zero(t, n)
	require.Equal(t, "a single line of prose", same)
}

func TestTruncateToolOutputDeterministically(t *testing.T) {
	cw := int64(64000)
	capTokens := int64(deriveToolResultMaxTokens(cw))

	big := strings.Repeat("filler line of output\n", 4000) // ~20k tokens raw
	out := truncateToolOutputDeterministically(big, cw)
	require.LessOrEqual(t, approxTokenCount(out), capTokens,
		"the deterministic fallback must respect the tool-result cap")
	require.Contains(t, out, "dropped to fit the context window")

	// Small outputs pass through untouched.
	small := "ok: 3 files changed"
	require.Equal(t, small, truncateToolOutputDeterministically(small, cw))
}

// TestToolResultCompressThresholdIsEager pins the lower ingress threshold: at
// 12% a single 10k-token dump entered history raw on every step. The floor
// stays at 2000 so a recall result (recallToolTokenBudget) is never large
// enough to be compressed again.
func TestToolResultCompressThresholdIsEager(t *testing.T) {
	require.Equal(t, 3840, deriveToolResultCompressThreshold(64000))
	require.Equal(t, 2000, deriveToolResultCompressThreshold(8000), "floor keeps tiny windows sane")
	require.GreaterOrEqual(t, deriveToolResultCompressThreshold(8000), recallToolTokenBudget)

	// Ceiling: 6% of a 1M-token window is 60k, which let a 25.6k-token tool
	// result enter the context untouched on a huge-window model.
	require.Equal(t, toolResultCompressThresholdCap, deriveToolResultCompressThreshold(1_000_000))
	require.Greater(t, deriveToolResultCompressThreshold(1_000_000), recallToolTokenBudget,
		"still above the recall budget, so a recall result is never re-compressed")
}

// TestSummarizeLimitHonoursConfiguredThreshold pins options.max_summarize_tokens:
// it replaces the window-derived guard, and compaction sizes itself against the
// window that threshold implies — otherwise the derived target/tail budgets
// would land above the threshold and re-trip it on the very next step.
func TestSummarizeLimitHonoursConfiguredThreshold(t *testing.T) {
	const cw = 128000
	model := Model{ModelInfo: config.ModelInfo{ContextWindow: cw}}

	a := &sessionAgent{}
	require.Equal(t, contextLimit(cw), a.summarizeLimit(cw))
	require.Equal(t, int64(cw), a.sizingContext(model))

	// A threshold below the window's own guard is honoured: the sizing window
	// maps back to it, so the derived budgets cannot land above the threshold.
	a.maxSummarizeTokens = 50000
	require.Equal(t, int64(50000), a.summarizeLimit(cw))
	sized := a.sizingContext(model)
	require.Less(t, sized, int64(cw))
	require.InDelta(t, 50000, contextLimit(sized), 2,
		"the sizing window maps back to the configured threshold")

	// A threshold above the window's own guard cannot raise it: the window is
	// the hard ceiling, so compaction can only be made earlier.
	a.maxSummarizeTokens = 500000
	require.Equal(t, int64(cw), a.sizingContext(model))
}

// TestCapsScaleAtRecommendedWindow pins the 128k tier: the 64k-class caps are
// kept below it byte-for-byte, and windows at/above it get more room for the
// summary and for compressed tool output (in-context detail = accuracy).
func TestCapsScaleAtRecommendedWindow(t *testing.T) {
	// Below the recommended window: unchanged from the 64k-era behaviour.
	require.Equal(t, 3072, deriveSummaryMaxTokens(64000))
	require.Equal(t, 1920, deriveToolResultMaxTokens(64000)) // 3% of 64k, under the small cap

	// The field case this boundary exists for: a model advertised as "128k" is
	// configured with 128000, and it must get the larger caps — the KiB
	// boundary (131072) missed exactly that window.
	require.Equal(t, summaryMaxTokensCapLarge, deriveSummaryMaxTokens(128000))
	require.Equal(t, toolResultMaxTokensCapLarge, deriveToolResultMaxTokens(128000))

	// At and above it: the larger caps apply (still bounded).
	require.Equal(t, summaryMaxTokensCapLarge, deriveSummaryMaxTokens(int64(recommendedContextWindow)))
	require.Equal(t, summaryMaxTokensCapLarge, deriveSummaryMaxTokens(262144))
	require.Equal(t, toolResultMaxTokensCapLarge, deriveToolResultMaxTokens(int64(recommendedContextWindow)))
	require.Equal(t, toolResultMaxTokensCapLarge, deriveToolResultMaxTokens(262144))

	// The documented line: 128k clears the work window, 64k is the borderline
	// case that compacts every few steps, 32k cannot land a compaction at all.
	usableAt128k, shortAt128k := contextWindowShortfall(int64(recommendedContextWindow), 22900)
	require.False(t, shortAt128k, "128k must clear the recommended work window")
	require.Greater(t, usableAt128k, int64(minUsableWorkWindow))

	usableAt64k, shortAt64k := contextWindowShortfall(64000, 22900)
	require.True(t, shortAt64k, "64k is below the recommended window and must warn")
	require.Greater(t, usableAt64k, int64(0), "64k can still land, just often")

	usableAt32k, shortAt32k := contextWindowShortfall(32768, 22900)
	require.True(t, shortAt32k, "32k with a 28-tool catalogue leaves no usable work window")
	require.Less(t, usableAt32k, int64(0), "the fixed cost alone already exceeds the guard")
}

func TestWorkaroundProviderMediaLimitations_TextOnlyModel(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))

	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "call_1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
					},
				},
			},
		},
	}

	// Non-Anthropic provider, no image support — should replace media with
	// a text placeholder and not create a synthetic user message.
	largeModel := Model{
		ModelCfg: config.SelectedModel{Provider: "openai"},
		ModelInfo: config.ModelInfo{
			SupportsImages: false,
		},
	}

	result := agent.workaroundProviderMediaLimitations(messages, largeModel)

	// Should produce exactly one message: the tool message with a text
	// placeholder. No synthetic user message with FilePart.
	require.Len(t, result, 1)
	require.Equal(t, fantasy.MessageRoleTool, result[0].Role)

	tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](result[0].Content[0])
	require.True(t, ok)
	_, ok = fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](tr.Output)
	require.True(t, ok)
}

func TestWorkaroundProviderMediaLimitations_VisionModel(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))

	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "call_1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
					},
				},
			},
		},
	}

	// Non-Anthropic provider, image support — should create a synthetic
	// user message with FilePart.
	largeModel := Model{
		ModelCfg: config.SelectedModel{Provider: "openai"},
		ModelInfo: config.ModelInfo{
			SupportsImages: true,
		},
	}

	result := agent.workaroundProviderMediaLimitations(messages, largeModel)

	// Should produce two messages: tool message with placeholder text,
	// and synthetic user message with FilePart.
	require.Len(t, result, 2)
	require.Equal(t, fantasy.MessageRoleTool, result[0].Role)
	require.Equal(t, fantasy.MessageRoleUser, result[1].Role)

	// The tool message should have text placeholder.
	tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](result[0].Content[0])
	require.True(t, ok)
	textOutput, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](tr.Output)
	require.True(t, ok)
	require.Contains(t, textOutput.Text, "see attached file")

	// The synthetic user message should contain a TextPart and a FilePart.
	require.Len(t, result[1].Content, 2)
	file, ok := fantasy.AsMessagePart[fantasy.FilePart](result[1].Content[1])
	require.True(t, ok)
	require.Equal(t, "image/png", file.MediaType)
}

func TestWorkaroundProviderMediaLimitations_AnthropicProvider(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))

	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "call_1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
					},
				},
			},
		},
	}

	// Anthropic provider — should return messages unchanged regardless of
	// SupportsImages, since Anthropic handles media in tool results natively.
	largeModel := Model{
		ModelCfg: config.SelectedModel{Provider: "anthropic"},
		ModelInfo: config.ModelInfo{
			SupportsImages: true,
		},
	}

	result := agent.workaroundProviderMediaLimitations(messages, largeModel)
	require.Len(t, result, 1)
	require.Equal(t, fantasy.MessageRoleTool, result[0].Role)

	// The media should still be in the tool result, untouched.
	tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](result[0].Content[0])
	require.True(t, ok)
	media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](tr.Output)
	require.True(t, ok)
	require.Equal(t, "image/png", media.MediaType)
}

func TestProviderRetryLogFields(t *testing.T) {
	t.Run("nil provider error", func(t *testing.T) {
		fields := providerRetryLogFields(nil, 2*time.Second)
		require.Equal(t, []any{"retry_delay", "2s"}, fields)
	})

	t.Run("provider error with title and message", func(t *testing.T) {
		fields := providerRetryLogFields(&fantasy.ProviderError{
			StatusCode: 429,
			Title:      "rate limit",
			Message:    "too many requests",
		}, 1500*time.Millisecond)
		require.Equal(t, []any{
			"retry_delay", "1.5s",
			"status_code", 429,
			"title", "rate limit",
			"message", "too many requests",
		}, fields)
	})

	t.Run("provider error without optional strings", func(t *testing.T) {
		fields := providerRetryLogFields(&fantasy.ProviderError{
			StatusCode: 503,
		}, time.Second)
		require.Equal(t, []any{
			"retry_delay", "1s",
			"status_code", 503,
		}, fields)
	})
}
