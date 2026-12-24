package agent

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	admlog "github.com/tigerAgent/tigerAgent/internal/log"
)

func TestClassifyTurnErrorNoProgressGuard(t *testing.T) {
	reason, e := classifyTurnError(errors.New("no_progress_guard: 30 consecutive steps ran without changing any file after this run had already edited files; ending the turn to stop the read-only spin"))
	require.Equal(t, "no_progress", reason)
	require.Equal(t, "loop_guard", e.Code)
	require.Contains(t, e.Text, "no_progress_guard")
}

func TestClassifyTurnErrorRepetitionGuard(t *testing.T) {
	reason, e := classifyTurnError(errors.New("repetition_guard: the model repeated the same tool call(s) 3 consecutive steps; ending the turn to stop the loop"))
	require.Equal(t, "repetition", reason)
	require.Equal(t, "loop_guard", e.Code)
	require.Contains(t, e.Text, "repetition_guard")
}

func TestClassifyTurnErrorJobWaitGuard(t *testing.T) {
	reason, e := classifyTurnError(errors.New("job_wait_guard: the model waited on a still-running background job for 9 consecutive polls; ending the turn so it cannot wait forever"))
	require.Equal(t, "job_wait", reason)
	require.Equal(t, "loop_guard", e.Code)
	require.Contains(t, e.Text, "job_wait_guard")
}

func TestClassifyTurnErrorProviderUnavailable(t *testing.T) {
	reason, e := classifyTurnError(errors.New("dial tcp: connection refused"))
	require.Equal(t, "provider_error", reason)
	require.Equal(t, "provider_unavailable", e.Code)
}

func TestTurnEndAttrsUseLoopStats(t *testing.T) {
	tr := admlog.Trace{Turn: "t_test_turn_end_attrs"}
	addTurnLoopStats(tr, 3, 120, 2)
	addTurnLoopStats(tr, 2, 80, 1)

	attrs := turnEndAttrs(tr)
	require.Equal(t, 5, attrs["steps"])
	require.Equal(t, 200, attrs["text_bytes"])
	require.Equal(t, 3, attrs["tool_calls"])

	tr.Step = 4
	attrs = turnEndAttrs(tr)
	require.Equal(t, 4, attrs["steps"])
	require.Equal(t, 0, attrs["text_bytes"])
	require.Equal(t, 0, attrs["tool_calls"])
}

func TestTurnTraceChildSessionGetsOwnTurn(t *testing.T) {
	parent := admlog.Trace{WS: "ws-1", Session: "parent-session", Run: "run-1", Turn: "t_parent"}
	ctx := admlog.WithTrace(t.Context(), parent)

	child := turnTrace(ctx, SessionAgentCall{SessionID: "child-session", RunID: "run-1"})
	require.Equal(t, "child-session", child.Session)
	require.Equal(t, "run-1", child.Run)
	require.Equal(t, "t_parent", child.ParentTurn)
	require.NotEmpty(t, child.Turn)
	require.NotEqual(t, "t_parent", child.Turn)

	same := turnTrace(ctx, SessionAgentCall{SessionID: "parent-session", RunID: "run-1"})
	require.Equal(t, "parent-session", same.Session)
	require.Equal(t, "t_parent", same.Turn)
	require.Empty(t, same.ParentTurn)
}
