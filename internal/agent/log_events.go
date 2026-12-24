package agent

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	admlog "github.com/tigerAgent/tigerAgent/internal/log"
)

type turnLoopStats struct {
	steps     atomic.Int64
	textBytes atomic.Int64
	toolCalls atomic.Int64
}

var turnLoopStatsStore sync.Map

func turnStatsKey(tr admlog.Trace) string {
	if tr.Turn != "" {
		return tr.Turn
	}
	return tr.Session + "|" + tr.Run
}

func addTurnLoopStats(tr admlog.Trace, steps, textBytes, toolCalls int) {
	v, _ := turnLoopStatsStore.LoadOrStore(turnStatsKey(tr), &turnLoopStats{})
	s := v.(*turnLoopStats)
	s.steps.Add(int64(steps))
	s.textBytes.Add(int64(textBytes))
	s.toolCalls.Add(int64(toolCalls))
}

func takeTurnLoopStats(tr admlog.Trace) (steps, textBytes, toolCalls int, ok bool) {
	v, loaded := turnLoopStatsStore.LoadAndDelete(turnStatsKey(tr))
	if !loaded {
		return 0, 0, 0, false
	}
	s := v.(*turnLoopStats)
	return int(s.steps.Load()), int(s.textBytes.Load()), int(s.toolCalls.Load()), true
}

func turnEndAttrs(tr admlog.Trace) map[string]any {
	steps, textBytes, toolCalls, ok := takeTurnLoopStats(tr)
	if !ok {
		steps = tr.Step
	}
	return map[string]any{
		"steps":      steps,
		"queue_ms":   0,
		"text_bytes": textBytes,
		"tool_calls": toolCalls,
	}
}

func turnTrace(ctx context.Context, call SessionAgentCall) admlog.Trace {
	tr := admlog.TraceFromContext(ctx)
	if tr.Session != "" && tr.Session != call.SessionID {
		if tr.Turn != "" {
			tr.ParentTurn = tr.Turn
		}
		tr.Turn = ""
	}
	tr.Session = call.SessionID
	tr.Run = call.RunID
	if tr.Turn == "" {
		tr.Turn = admlog.NewTurn()
	}
	return tr
}

func startTurnEvent(call SessionAgentCall, tr admlog.Trace, model Model, queueMS int64) {
	admlog.Emit(slog.LevelInfo, "agent.turn", "agent.turn.start", "Agent turn started", map[string]any{
		"model": model.ModelInfo.ID, "provider": model.ModelCfg.Provider, "mode": map[bool]string{true: "decision", false: "agent"}[call.Decision != nil],
		"message_count": 0, "est_input_tokens": approxTokenCount(call.Prompt), "queue_ms": queueMS,
	}, tr)
}

func finishTurn(finalizer *admlog.Finalizer, call SessionAgentCall, tr admlog.Trace, retErr error, ctx context.Context, empty bool) {
	outcome, reason := "completed", "normal"
	errAttrs := map[string]any{}
	if retErr != nil {
		outcome = "error"
		reason, errAttrs["err"] = classifyTurnError(retErr)
		if errors.Is(retErr, context.Canceled) {
			outcome, reason = "cancelled", "user_cancel"
		}
	} else if ctx.Err() != nil {
		outcome, reason = "cancelled", "user_cancel"
	} else if empty {
		outcome, reason = "incomplete", "empty_output"
	}
	attrs := turnEndAttrs(tr)
	for k, v := range errAttrs {
		attrs[k] = v
	}
	finalizer.EndTurn(outcome, reason, attrs)
}

func classifyProviderCode(status int) string {
	switch status {
	case 401, 403:
		return "provider_auth"
	case 429:
		return "provider_rate_limit"
	case 408, 504:
		return "provider_timeout"
	case 400:
		return "provider_invalid_request"
	default:
		return "provider_unavailable"
	}
}

func classifyTurnError(err error) (string, admlog.Error) {
	text := strings.ToLower(err.Error())
	code := "unknown"
	reason := "unknown"
	switch {
	case strings.Contains(text, "unauthorized") || strings.Contains(text, "invalid api key") || strings.Contains(text, "401"):
		code, reason = "provider_auth", "provider_auth"
	case strings.Contains(text, "rate limit") || strings.Contains(text, "429"):
		code, reason = "provider_rate_limit", "provider_rate_limit"
	case strings.Contains(text, "timeout") || strings.Contains(text, "deadline exceeded"):
		code, reason = "provider_timeout", "provider_timeout"
	case strings.Contains(text, "context") && (strings.Contains(text, "overflow") || strings.Contains(text, "too long") || strings.Contains(text, "exceed")):
		code, reason = "provider_context_overflow", "context_overflow"
	case strings.Contains(text, "stream") && strings.Contains(text, "interrupt"):
		code, reason = "provider_stream_interrupted", "provider_stream_interrupted"
	case strings.Contains(text, "reasoning") && strings.Contains(text, "overrun"):
		code, reason = "reasoning_overrun", "reasoning_overrun"
	case strings.Contains(text, "max_steps"):
		code, reason = "max_steps", "max_steps"
	case strings.Contains(text, "summarize") || strings.Contains(text, "compaction"):
		code, reason = "compaction_failed", "compaction_failed"
	case strings.Contains(text, "tool loop"):
		code, reason = "tool_loop", "tool_loop"
	case strings.Contains(text, "no_progress_guard") || strings.Contains(text, "no-progress guard"):
		code, reason = "loop_guard", "no_progress"
	case strings.Contains(text, "repetition_guard"):
		code, reason = "loop_guard", "repetition"
	case strings.Contains(text, "job_wait_guard"):
		code, reason = "loop_guard", "job_wait"
	default:
		code, reason = "provider_unavailable", "provider_error"
	}
	return reason, admlog.E(code, err.Error())
}

func ClassifyTurnError(err error) (string, admlog.Error) {
	return classifyTurnError(err)
}

func emitToolStart(tr admlog.Trace, tool string, inputBytes int) {
	admlog.Emit(slog.LevelInfo, "tool.call", "tool.call.start", "Tool call started", map[string]any{"tool": tool, "input_bytes": inputBytes, "source": "model"}, tr)
}

func finishRejectedTool(tr admlog.Trace, tool, reason string, inputBytes int) {
	emitToolStart(tr, tool, inputBytes)
	f := admlog.NewToolCallFinalizer(tr, tool)
	f.EndTool(reason, map[string]any{"result_tokens": 0})
}

func toolFailureReason(err error, ctx context.Context) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled_before_start"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case strings.Contains(strings.ToLower(err.Error()), "not found"):
		return "not_found"
	case strings.Contains(strings.ToLower(err.Error()), "invalid") || strings.Contains(strings.ToLower(err.Error()), "validation"):
		return "invalid_input"
	default:
		return "error"
	}
}

func toolErrorCode(err error) admlog.Error {
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "permission"):
		return admlog.E("tool_permission_denied", err.Error())
	case strings.Contains(text, "timeout") || errors.Is(err, context.DeadlineExceeded):
		return admlog.E("tool_timeout", err.Error())
	case errors.Is(err, context.Canceled):
		return admlog.E("tool_cancelled", err.Error())
	case strings.Contains(text, "not found"):
		return admlog.E("tool_not_found", err.Error())
	default:
		return admlog.E("tool_execution", err.Error())
	}
}

func emitQueueDrop(call SessionAgentCall, reason string) {
	tr := call.Trace
	if tr.Turn == "" {
		tr = turnTrace(context.Background(), call)
	}
	admlog.Emit(slog.LevelWarn, "agent.queue", "agent.queue.drop", "Queued prompt dropped", map[string]any{"reason": reason}, tr)
	admlog.NewTurnFinalizer(tr).EndTurn("cancelled", "cancelled_before_start", map[string]any{"queue_ms": 0})
}

func emitFold(call SessionAgentCall, into admlog.Trace) {
	admlog.Emit(slog.LevelInfo, "agent.turn", "agent.turn.fold", "Queued prompt folded into active turn", map[string]any{"into_turn": into.Turn, "prompt_bytes": len(call.Prompt)}, into)
}
