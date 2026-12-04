package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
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
	// A retired agent must not accept new calls; the running one finishes.
	require.False(t, state.begin())
	state.end()

	c.releaseAgent(nil)
	require.Equal(t, []SessionAgent{agent}, c.builtAgents)
	require.Equal(t, 0, agent.closed)
}
