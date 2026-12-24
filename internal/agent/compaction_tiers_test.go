package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

func toolCallMsg(id string) message.Message {
	return message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: id, Name: "view", Input: `{"path":"a"}`, Finished: true},
		},
	}
}

func toolResultMsg(id string) message.Message {
	return message.Message{
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: id, Name: "view", Content: "ok"},
		},
	}
}

func TestSplitCompressibleTiersKeepsToolBlocksTogether(t *testing.T) {
	compressibles := []message.Message{
		tailMsg(message.User, "u"),
		tailMsg(message.Assistant, "a"),
		toolCallMsg("call_1"),
		toolResultMsg("call_1"),
		toolCallMsg("call_2"),
		toolResultMsg("call_2"),
	}
	ancient, mid := splitCompressibleTiers(compressibles)
	require.Len(t, ancient, 4)
	require.Len(t, mid, 2)
	require.Equal(t, message.Tool, ancient[len(ancient)-1].Role)
	require.Equal(t, message.Assistant, mid[0].Role)
	require.Equal(t, message.Tool, mid[1].Role)
}

func TestSplitCompressibleTiersSmallHistoryStaysInOneTier(t *testing.T) {
	single := []message.Message{tailMsg(message.User, "only")}
	ancient, mid := splitCompressibleTiers(single)
	require.Empty(t, ancient)
	require.Len(t, mid, 1)

	pair := []message.Message{toolCallMsg("call_x"), toolResultMsg("call_x")}
	ancient, mid = splitCompressibleTiers(pair)
	require.Len(t, ancient, 2)
	require.Empty(t, mid)
}

func TestSummarizeIntoDoesNotDeleteOrphanedMessagesFromStore(t *testing.T) {
	env := testEnv(t)
	runner := &captureSummaryRunner{}
	agent := testSessionAgent(env, runner, runner, "system prompt").(*sessionAgent)
	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "summary readonly")
	require.NoError(t, err)

	orphanMsg, err := env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.ToolCall{ID: "call_orphan", Name: "view", Input: `{"path":"a"}`, Finished: true}},
	})
	require.NoError(t, err)

	summaryMsg, err := env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:             message.Assistant,
		IsSummaryMessage: true,
	})
	require.NoError(t, err)

	var totalUsage fantasy.Usage
	require.NoError(t, agent.summarizeInto(ctx, &summaryMsg, []message.Message{orphanMsg}, 1.0, 3000, string(summaryPrompt), "summarize", &totalUsage))
	stored, err := env.messages.Get(ctx, orphanMsg.ID)
	require.NoError(t, err)
	require.Len(t, stored.ToolCalls(), 1)
}
