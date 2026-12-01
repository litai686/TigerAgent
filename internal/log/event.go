package log

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

type Trace struct {
	WS         string `json:"ws,omitempty"`
	Client     string `json:"client,omitempty"`
	Session    string `json:"session,omitempty"`
	Run        string `json:"run,omitempty"`
	Turn       string `json:"turn,omitempty"`
	Attempt    int    `json:"attempt,omitempty"`
	ParentTurn string `json:"parent_turn,omitempty"`
	PrevBoot   string `json:"prev_boot,omitempty"`
	ServerBoot string `json:"server_boot,omitempty"`
	Msg        string `json:"msg,omitempty"`
	Step       int    `json:"step,omitempty"`
	ToolCall   string `json:"tool_call,omitempty"`
	Req        string `json:"req,omitempty"`
	Conn       string `json:"conn,omitempty"`
	Permission string `json:"permission,omitempty"`
	Hook       string `json:"hook,omitempty"`
	LSP        string `json:"lsp,omitempty"`
	MCP        string `json:"mcp,omitempty"`
	Model      string `json:"model,omitempty"`
	Job        string `json:"job,omitempty"`
}

type traceKey struct{}

func WithTrace(ctx context.Context, tr Trace) context.Context {
	return context.WithValue(ctx, traceKey{}, tr)
}
func TraceFromContext(ctx context.Context) Trace {
	if ctx == nil {
		return Trace{}
	}
	tr, _ := ctx.Value(traceKey{}).(Trace)
	return tr
}
func (t Trace) With(key string, value any) Trace {
	switch key {
	case "ws":
		t.WS = fmt.Sprint(value)
	case "client":
		t.Client = fmt.Sprint(value)
	case "session":
		t.Session = fmt.Sprint(value)
	case "run":
		t.Run = fmt.Sprint(value)
	case "turn":
		t.Turn = fmt.Sprint(value)
	case "attempt":
		t.Attempt = intValue(value)
	case "parent_turn":
		t.ParentTurn = fmt.Sprint(value)
	case "prev_boot":
		t.PrevBoot = fmt.Sprint(value)
	case "server_boot":
		t.ServerBoot = fmt.Sprint(value)
	case "msg":
		t.Msg = fmt.Sprint(value)
	case "step":
		t.Step = intValue(value)
	case "tool_call":
		t.ToolCall = fmt.Sprint(value)
	case "req":
		t.Req = fmt.Sprint(value)
	case "conn":
		t.Conn = fmt.Sprint(value)
	case "permission":
		t.Permission = fmt.Sprint(value)
	case "hook":
		t.Hook = fmt.Sprint(value)
	case "lsp":
		t.LSP = fmt.Sprint(value)
	case "mcp":
		t.MCP = fmt.Sprint(value)
	case "model":
		t.Model = fmt.Sprint(value)
	case "job":
		t.Job = fmt.Sprint(value)
	}
	return t
}
func intValue(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}
func NewTurn() string    { return "t_" + uuid.NewString() }
func NewRequest() string { return "r_" + uuid.NewString() }
func NewConn() string    { return "c_" + uuid.NewString() }
func Detached(ctx context.Context) context.Context {
	return context.WithoutCancel(WithTrace(context.Background(), TraceFromContext(ctx)))
}

type Error struct {
	Code      string `json:"code"`
	Retryable bool   `json:"retryable,omitempty"`
	Status    int    `json:"status,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Text      string `json:"text,omitempty"`
}

func E(code, text string) Error { return Error{Code: code, Text: text} }

type Event struct {
	V              int            `json:"v"`
	TS             string         `json:"ts"`
	TSMS           int64          `json:"ts_ms"`
	Seq            uint64         `json:"seq"`
	Lvl            string         `json:"lvl"`
	Proc           string         `json:"proc"`
	PID            int            `json:"pid"`
	Boot           string         `json:"boot"`
	Origin         string         `json:"origin"`
	Doc            string         `json:"doc,omitempty"`
	Src            string         `json:"src,omitempty"`
	Comp           string         `json:"comp"`
	Evt            string         `json:"evt"`
	Msg            string         `json:"msg"`
	Trace          Trace          `json:"trace,omitempty"`
	Attrs          map[string]any `json:"-"`
	TSSource       string         `json:"ts_source,omitempty"`
	ClockUncertain bool           `json:"clock_uncertain,omitempty"`
}

var reserved = map[string]bool{
	"v": true, "ts": true, "ts_ms": true, "seq": true, "lvl": true, "proc": true, "pid": true, "boot": true, "origin": true, "doc": true, "src": true, "comp": true, "evt": true, "msg": true, "trace": true, "fields": true,
}

func NewEvent(lvl slog.Level, comp, evt, msg string) *Event {
	now := time.Now()
	proc, _ := procName.Load().(string)
	if proc == "" {
		proc = "admAgent-server"
	}
	origin := "server"
	if strings.HasPrefix(proc, "admAgent-tui") {
		origin = "tui"
	}
	return &Event{V: SchemaVersion, TS: now.Format(time.RFC3339Nano), TSMS: now.UnixMilli(), Seq: seq.Add(1), Lvl: lvl.String(), Proc: proc, PID: os.Getpid(), Boot: Boot(), Origin: origin, Comp: comp, Evt: evt, Msg: msg, Attrs: map[string]any{}}
}

func (e *Event) JSON() ([]byte, error) {
	obj := map[string]any{"v": e.V, "ts": e.TS, "ts_ms": e.TSMS, "seq": e.Seq, "lvl": e.Lvl, "proc": e.Proc, "pid": e.PID, "boot": e.Boot, "origin": e.Origin, "src": e.Src, "comp": e.Comp, "evt": e.Evt, "msg": e.Msg}
	if e.Doc != "" {
		obj["doc"] = e.Doc
	}
	if e.Trace != (Trace{}) {
		obj["trace"] = e.Trace
	}
	if e.TSSource != "" {
		obj["ts_source"] = e.TSSource
	}
	if e.ClockUncertain {
		obj["clock_uncertain"] = true
	}
	for k, v := range e.Attrs {
		if reserved[k] {
			continue
		}
		obj[k] = RedactValue(k, v)
	}
	obj["msg"] = RedactString(e.Msg)
	obj["comp"] = RedactString(e.Comp)
	obj["src"] = RedactSource(e.Src)
	if tr := e.Trace; tr != (Trace{}) {
		tr.WS, tr.Client, tr.Session, tr.Run, tr.Turn = safeID(tr.WS), safeID(tr.Client), safeID(tr.Session), safeID(tr.Run), safeID(tr.Turn)
		obj["trace"] = tr
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	limit := 16 * 1024
	if e.Evt == "proc.panic" || e.Evt == "http.panic" || e.Evt == "ui.error" {
		limit = 64 * 1024
	}
	if e.Evt == "llm.payload" || e.Evt == "raw.payload" {
		limit = 256 * 1024
	}
	if len(data) > limit {
		obj["truncated"] = appendTruncated(obj["truncated"], "$")
		if stack, ok := obj["stack"].(string); ok {
			obj["stack"] = truncateString(stack, 32*1024)
		}
		for k, v := range obj {
			if reserved[k] || k == "err" || k == "truncated" {
				continue
			}
			obj[k] = compactValue(v)
		}
		data, err = json.Marshal(obj)
	}
	return data, err
}

func appendTruncated(existing any, field string) []string {
	if list, ok := existing.([]string); ok {
		return append(list, field)
	}
	return []string{field}
}

func compactValue(v any) any {
	switch value := v.(type) {
	case string:
		return truncateString(value, 512)
	case []any:
		out := make([]any, 0, min(len(value), 5))
		for i, item := range value {
			if i >= 5 {
				break
			}
			out = append(out, compactValue(item))
		}
		return out
	case []string:
		if len(value) > 5 {
			value = value[:5]
		}
		return value
	case map[string]any:
		for key, item := range value {
			value[key] = compactValue(item)
		}
		return value
	default:
		return value
	}
}

func safeID(v string) string {
	if v == "" {
		return ""
	}
	if strings.ContainsAny(v, "/\\\n\r") {
		return Hash(v)
	}
	return truncateString(v, 256)
}

type Handler struct {
	role   string
	attrs  []slog.Attr
	groups []string
}

func NewHandler(role string) slog.Handler                       { return &Handler{role: role} }
func (h *Handler) Enabled(_ context.Context, l slog.Level) bool { return l >= level.Level() }
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	comp, evt := inferComponent(r)
	attrs := map[string]any{}
	for _, a := range h.attrs {
		attrs[a.Key] = a.Value.Any()
	}
	r.Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.Any(); return true })
	if explicit, ok := attrs["evt"].(string); ok {
		evt = explicit
		delete(attrs, "evt")
	}
	if c, ok := attrs["comp"].(string); ok {
		comp = c
		delete(attrs, "comp")
	}
	if tr, ok := attrs["trace"].(Trace); ok {
		ctx = WithTrace(ctx, tr)
		delete(attrs, "trace")
	}
	e := NewEvent(r.Level, comp, evt, r.Message)
	e.Trace = TraceFromContext(ctx)
	e.Src = sourcePath(r.PC)
	e.Attrs = attrs
	data, err := e.JSON()
	if err != nil {
		return err
	}
	urgent := r.Level >= slog.LevelWarn || strings.HasPrefix(evt, "proc.") || evt == "agent.turn.start" || evt == "agent.turn.end" || evt == "tool.call.start" || evt == "tool.call.end"
	if w := writer.Load(); w != nil {
		w.Enqueue(data, urgent)
	}
	return nil
}
func (h *Handler) WithAttrs(a []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr{}, h.attrs...), a...)
	return &c
}
func (h *Handler) WithGroup(g string) slog.Handler {
	c := *h
	c.groups = append(append([]string{}, h.groups...), g)
	return &c
}

func inferComponent(r slog.Record) (string, string) {
	src := sourcePath(r.PC)
	parts := strings.Split(src, "/")
	comp := "agent"
	if len(parts) > 2 {
		comp = strings.Join(parts[len(parts)-3:len(parts)-1], ".")
	}
	comp = strings.TrimSuffix(comp, ".go")
	msg := strings.ToLower(r.Message)
	evt := "log.message"
	switch {
	case strings.Contains(msg, "loop step request"):
		evt = "llm.step.request"
	case strings.Contains(msg, "loop step response"):
		evt = "llm.step.response"
	case strings.Contains(msg, "tool result"):
		evt = "tool.result"
	case strings.Contains(msg, "retry"):
		evt = "llm.retry"
	}
	return comp, evt
}
func sourcePath(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	fs := runtime.CallersFrames([]uintptr{pc})
	f, _ := fs.Next()
	return fmt.Sprintf("%s:%d", f.File, f.Line)
}

func (e *Event) Set(key string, value any) { e.Attrs[key] = value }
func (e *Event) Error(err Error)           { e.Attrs["err"] = err }
func (e *Event) Duration(start time.Time)  { e.Attrs["dur_ms"] = time.Since(start).Milliseconds() }
func (e *Event) Clone() *Event             { c := *e; c.Attrs = maps.Clone(e.Attrs); return &c }

func levelInfo() slog.Level { return slog.LevelInfo }

var _ atomic.Int64
