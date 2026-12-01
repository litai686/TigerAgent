package log

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestJSONLWriterBatchAndRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admAgent.jsonl")
	w, err := NewWriter(path, "admAgent-server")
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		w.Enqueue([]byte("{\"evt\":\"test\"}\n"), false)
	}
	if err := w.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, MaxFileBytes); err != nil {
		t.Fatal(err)
	}
	w.Enqueue([]byte("{\"evt\":\"after_rotate\"}\n"), true)
	if err := w.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "after_rotate") {
		t.Fatalf("new inode missing event: %s", data)
	}
	w.Close()
}

func TestRedactSecretsAndPaths(t *testing.T) {
	t.Setenv("ADM_LOG_PATHS", "")
	input := map[string]any{"api_key": "sk-abcdefghijklmnopqrstuv", "prompt": "secret prompt", "nested": map[string]any{"authorization": "Bearer abcdefghijk"}, "message": "failed at C:\\work\\project\\main.go token=abc"}
	got := RedactValue("event", input).(map[string]any)
	if got["api_key"] != "[REDACTED]" || got["prompt"] != "[REDACTED]" {
		t.Fatalf("sensitive values leaked: %#v", got)
	}
	encoded, _ := json.Marshal(got)
	if strings.Contains(string(encoded), "sk-abcdefghijklmnopqrstuv") || strings.Contains(string(encoded), "C:\\work") {
		t.Fatalf("redaction failed: %s", encoded)
	}
}

func TestTurnAndToolFinalizerDedup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admAgent.jsonl")
	w, _ := NewWriter(path, "admAgent-server")
	old := writer.Swap(w)
	defer func() { writer.Store(old); w.Close() }()
	tf := NewTurnFinalizer(Trace{Turn: "t_1"})
	if !tf.EndTurn("completed", "normal", nil) || tf.EndTurn("error", "unknown", nil) {
		t.Fatal("turn finalized more than once")
	}
	tool := NewToolCallFinalizer(Trace{ToolCall: "tc_1"}, "view")
	if !tool.EndTool("ok", nil) || tool.EndTool("panic", nil) {
		t.Fatal("tool finalized more than once")
	}
	if err := w.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if strings.Count(string(data), `"evt":"agent.turn.end"`) != 1 || strings.Count(string(data), `"evt":"tool.call.end"`) != 1 {
		t.Fatalf("unexpected terminal count: %s", data)
	}
}

func TestRecoveryInfersUnclosedLifecycleOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admAgent.jsonl")
	oldAlive := processAlive
	processAlive = func(int) bool { return false }
	defer func() { processAlive = oldAlive }()
	old := time.Now().Add(-10 * time.Minute).UnixMilli()
	lines := []map[string]any{
		{"boot": "old", "pid": 999999, "ts_ms": old, "evt": "proc.start"},
		{"boot": "old", "pid": 999999, "ts_ms": old, "evt": "proc.heartbeat", "trace": map[string]any{"turn": "t_1"}},
		{"boot": "old", "pid": 999999, "ts_ms": old, "evt": "agent.turn.start", "trace": map[string]any{"turn": "t_1"}},
		{"boot": "old", "pid": 999999, "ts_ms": old, "evt": "tool.call.start", "trace": map[string]any{"turn": "t_1", "tool_call": "tc_1"}},
	}
	f, _ := os.Create(path)
	enc := json.NewEncoder(f)
	for _, line := range lines {
		_ = enc.Encode(line)
	}
	f.Close()
	r, err := Recover(path, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r.InferredTurns != 1 || r.InferredTools != 1 {
		t.Fatalf("unexpected report: %+v", r)
	}
	r, err = Recover(path, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r.InferredTurns != 0 || r.InferredTools != 0 {
		t.Fatalf("recovery duplicated terminals: %+v", r)
	}
}

func TestEventJSONGoldenShape(t *testing.T) {
	e := NewEvent(4, "agent.turn", "agent.turn.end", "Agent turn ended")
	e.Trace = Trace{Session: "s_1", Run: "r_1", Turn: "t_1", Step: 3}
	e.Attrs = map[string]any{"outcome": "completed", "dur_ms": 12, "sensitive": true, "err": E("unknown", "boom"), "trace": "must not override"}
	data, err := e.JSON()
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"v", "ts", "ts_ms", "seq", "lvl", "proc", "pid", "boot", "origin", "comp", "evt", "msg", "trace", "outcome", "dur_ms", "sensitive", "err"} {
		if _, ok := obj[key]; !ok {
			t.Fatalf("missing %s: %s", key, data)
		}
	}
	if obj["sensitive"] != true || obj["dur_ms"].(float64) != 12 {
		t.Fatalf("reserved event fields dropped: %s", data)
	}
	tr := obj["trace"].(map[string]any)
	if tr["turn"] != "t_1" || tr["step"].(float64) != 3 {
		t.Fatalf("trace mismatch: %#v", tr)
	}
}

func TestConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admAgent.jsonl")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			w, _ := NewWriter(path, "admAgent-server")
			for range 50 {
				w.Enqueue([]byte("{\"evt\":\"concurrent\"}\n"), false)
			}
			_ = w.Flush(context.Background())
			w.Close()
		})
	}
	wg.Wait()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "concurrent"); n != 400 {
		t.Fatalf("got %d records", n)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("torn line: %q", line)
		}
	}
}
