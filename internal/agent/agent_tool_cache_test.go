package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

func TestStoreTaskToolReturnsPreviousAgent(t *testing.T) {
	c := &coordinator{}
	a1 := &taskToolAgent{agent: &mockSessionAgent{}}
	a2 := &taskToolAgent{agent: &mockSessionAgent{}}

	require.Nil(t, c.storeTaskTool(nil, 1, a1))
	prev := c.storeTaskTool(nil, 2, a2)
	require.Same(t, a1, prev)
}

func TestReleaseAgentClosesIdleAgent(t *testing.T) {
	c := &coordinator{}
	agent := &mockSessionAgent{}
	state := &taskToolAgent{agent: agent}
	c.builtAgents = []SessionAgent{agent}

	c.releaseAgent(state)
	require.Empty(t, c.builtAgents)
	require.Equal(t, 1, agent.closed)
}

func TestReleaseAgentKeepsBusyAgent(t *testing.T) {
	c := &coordinator{}
	agent := &mockSessionAgent{}
	state := &taskToolAgent{agent: agent}
	c.builtAgents = []SessionAgent{agent}

	require.True(t, state.begin())
	c.releaseAgent(state)
	require.Equal(t, []SessionAgent{agent}, c.builtAgents)
	require.Equal(t, 0, agent.closed)
	require.False(t, state.begin())
	state.end()

	c.releaseAgent(nil)
	require.Equal(t, []SessionAgent{agent}, c.builtAgents)
	require.Equal(t, 0, agent.closed)
}

func TestAgentToolResolvesCurrentTaskAgentAfterRebuild(t *testing.T) {
	const providerID = "test-openai-compat"
	_, _, coord := prefixBaselineCatalogue(t)
	require.NoError(t, coord.readyWg.Wait())
	t.Cleanup(coord.Close)

	tool, err := coord.agentTool(t.Context())
	require.NoError(t, err)
	require.NoError(t, coord.readyWg.Wait())

	built := coord.taskAgent
	first := &taskToolAgent{agent: newMockAgent(providerID, 4096, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("first"), nil
	})}
	coord.releaseAgent(coord.storeTaskTool(tool, coord.cfg.Revision(), first))

	parent, err := coord.sessions.Create(t.Context(), "parent")
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, parent.ID)
	ctx = context.WithValue(ctx, tools.MessageIDContextKey, "agent-msg-1")

	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call-1", Name: AgentToolName, Input: `{"prompt":"hello"}`})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, "first", resp.Content)
	require.False(t, built.begin())

	coord.cfg.OverridePreferredModel(coord.cfg.Config().ActiveModel)
	second := &taskToolAgent{agent: newMockAgent(providerID, 4096, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("second"), nil
	})}
	coord.releaseAgent(coord.storeTaskTool(tool, coord.cfg.Revision(), second))

	resp, err = tool.Run(ctx, fantasy.ToolCall{ID: "call-2", Name: AgentToolName, Input: `{"prompt":"hello again"}`})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, "second", resp.Content)
}
