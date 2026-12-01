package log

import (
	"sync"
	"sync/atomic"
	"time"
)

type Finalizer struct {
	done     atomic.Bool
	once     sync.Once
	start    time.Time
	trace    Trace
	tool     string
	toolCall string
}

var turnFinalizers sync.Map
var toolFinalizers sync.Map

func NewTurnFinalizer(trace Trace) *Finalizer {
	key := Boot() + "/" + trace.Turn
	if existing, ok := turnFinalizers.Load(key); ok {
		return existing.(*Finalizer)
	}
	f := &Finalizer{start: time.Now(), trace: trace}
	actual, loaded := turnFinalizers.LoadOrStore(key, f)
	if !loaded {
		time.AfterFunc(10*time.Minute, func() { turnFinalizers.Delete(key) })
	}
	return actual.(*Finalizer)
}
func NewToolCallFinalizer(trace Trace, tool string) *Finalizer {
	key := Boot() + "/" + trace.ToolCall
	if existing, ok := toolFinalizers.Load(key); ok {
		return existing.(*Finalizer)
	}
	f := &Finalizer{start: time.Now(), trace: trace, tool: tool, toolCall: trace.ToolCall}
	actual, loaded := toolFinalizers.LoadOrStore(key, f)
	if !loaded {
		time.AfterFunc(10*time.Minute, func() { toolFinalizers.Delete(key) })
	}
	return actual.(*Finalizer)
}
func (f *Finalizer) Done() bool             { return f.done.Load() }
func (f *Finalizer) Elapsed() time.Duration { return time.Since(f.start) }

func (f *Finalizer) EndTurn(outcome, reason string, attrs map[string]any) bool {
	won := false
	f.once.Do(func() {
		won = true
		f.done.Store(true)
		if attrs == nil {
			attrs = map[string]any{}
		}
		attrs["outcome"] = outcome
		attrs["end_reason"] = reason
		attrs["terminal_source"] = "authoritative"
		attrs["dur_ms"] = f.Elapsed().Milliseconds()
		Emit(levelInfo(), "agent.turn", "agent.turn.end", "Agent turn ended", attrs, f.trace)
	})
	return won
}
func (f *Finalizer) EndTool(reason string, attrs map[string]any) bool {
	won := false
	f.once.Do(func() {
		won = true
		f.done.Store(true)
		if attrs == nil {
			attrs = map[string]any{}
		}
		attrs["tool"] = f.tool
		attrs["terminal_reason"] = reason
		attrs["terminal_source"] = "authoritative"
		attrs["dur_ms"] = f.Elapsed().Milliseconds()
		Emit(levelInfo(), "tool.call", "tool.call.end", "Tool call ended", attrs, f.trace)
	})
	return won
}
