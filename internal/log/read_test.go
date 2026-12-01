package log

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadFilesFiltersAndLegacy(t *testing.T) {
	dir := t.TempDir()
	server := filepath.Join(dir, "admAgent.jsonl")
	desktop := filepath.Join(dir, "adm-desktop.jsonl")
	now := time.Now()
	writeTestEntries(t, server, []map[string]any{
		{"v": 1, "ts_ms": now.UnixMilli(), "lvl": "info", "evt": "agent.turn.start", "msg": "start", "trace": map[string]any{"session": "s1", "turn": "t1"}},
		{"v": 1, "ts_ms": now.UnixMilli(), "lvl": "warn", "evt": "llm.retry", "msg": "retry", "trace": map[string]any{"session": "s1", "turn": "t1"}},
		{"v": 1, "ts_ms": now.UnixMilli(), "lvl": "error", "evt": "proc.panic", "msg": "panic", "sensitive": true, "stack": "secret stack"},
	})
	os.WriteFile(desktop, []byte("legacy desktop line\n"), 0o600)
	report, err := ReadFiles([]string{server, desktop}, Filter{Session: "s1", MinLevel: "warn"}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Entries) != 1 || report.Entries[0]["evt"] != "llm.retry" {
		t.Fatalf("unexpected entries: %#v", report.Entries)
	}
	report, err = ReadFiles([]string{server, desktop}, Filter{}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if report.Legacy != 1 {
		t.Fatalf("legacy=%d", report.Legacy)
	}
	for _, e := range report.Entries {
		if e["evt"] == "proc.panic" {
			if _, ok := PublicEntry(e, false)["stack"]; ok {
				t.Fatal("panic stack exposed by default")
			}
		}
	}
}

func TestFilterGlobAndSensitive(t *testing.T) {
	entry := map[string]any{"ts_ms": time.Now().UnixMilli(), "lvl": "warn", "evt": "tool.call.end", "trace": map[string]any{"run": "r1"}}
	if !(Filter{Events: []string{"tool.call.*"}, Run: "r1"}).Match(entry) {
		t.Fatal("glob/filter mismatch")
	}
	entry["sensitive"] = true
	if (Filter{}).Match(entry) {
		t.Fatal("sensitive event included by default")
	}
	if !(Filter{All: true}).Match(entry) {
		t.Fatal("explicit all did not include sensitive event")
	}
}

func TestFollowHandlesPartialTrailingLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admAgent.jsonl")
	if err := os.WriteFile(path, []byte("{\"evt\":\"first\",\"boot\":\"b\",\"seq\":1}\n{\"evt\":\"partial\""), 0o600); err != nil {
		t.Fatal(err)
	}
	state := NewFollowState()
	var got []string
	if err := state.Poll([]string{path}, Filter{All: true}, func(e map[string]any) { got = append(got, e["evt"].(string)) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "first" {
		t.Fatalf("partial line emitted or first lost: %v", got)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(",\"boot\":\"b\",\"seq\":2}\n")
	f.Close()
	if err := state.Poll([]string{path}, Filter{All: true}, func(e map[string]any) { got = append(got, e["evt"].(string)) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != "partial" {
		t.Fatalf("completed partial line not emitted: %v", got)
	}
}

func writeTestEntries(t *testing.T, path string, entries []map[string]any) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
}

var _ = strings.Contains
