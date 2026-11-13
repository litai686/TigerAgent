package context

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseExpandLines(t *testing.T) {
	raw := "1. first variant\n- second variant\n* third\n\nfourth variant\nfirst variant\n" // dup
	got := parseExpandLines(raw, 5)
	require.Equal(t, []string{"first variant", "second variant", "third", "fourth variant"}, got)
}

func TestParseExpandLinesCapsAtMax(t *testing.T) {
	raw := "a\nb\nc\nd\ne\nf"
	require.Len(t, parseExpandLines(raw, 3), 3)
}

func TestHeuristicExpanderEntitiesOnly(t *testing.T) {
	e := HeuristicExpander{}
	vars, err := e.Expand(context.Background(),
		"fix the timeout in internal/agent/coordinator.go buildAgent")
	require.NoError(t, err)
	require.NotEmpty(t, vars)
	// entities-only variant should contain the path/symbol, not the filler.
	require.Contains(t, vars[0], "coordinator")
	require.Contains(t, vars[0], "buildagent")
}

func TestHeuristicExpanderSynonymCNtoEN(t *testing.T) {
	e := HeuristicExpander{}
	vars, err := e.Expand(context.Background(), "之前那个超时的连接错误怎么处理")
	require.NoError(t, err)
	joined := ""
	for _, v := range vars {
		joined += v
	}
	// 超时->timeout, 连接->connection, 错误->error must appear via synonym expansion.
	require.Contains(t, joined, "timeout")
	require.Contains(t, joined, "connection")
	require.Contains(t, joined, "error")
}

// TestLLMExpanderNoopOnNilComplete ensures a misconfigured expander degrades
// to no expansion rather than erroring out and breaking recall.
func TestLLMExpanderNoopOnNilComplete(t *testing.T) {
	e := NewLLMExpander(nil)
	vars, err := e.Expand(context.Background(), "anything")
	require.NoError(t, err)
	require.Empty(t, vars)
}

func TestNoopExpander(t *testing.T) {
	vars, err := NoopExpander{}.Expand(context.Background(), "x")
	require.NoError(t, err)
	require.Empty(t, vars)
}
