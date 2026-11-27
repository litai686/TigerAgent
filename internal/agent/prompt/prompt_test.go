package prompt

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

func TestFormatDateIsISO8601WithOffset(t *testing.T) {
	got := formatDate(time.Date(2026, 11, 21, 8, 4, 0, 0, time.FixedZone("CST", 8*3600)))
	if got != "2026-11-21 (UTC+08:00)" {
		t.Fatalf("formatDate = %q, want ISO date with offset", got)
	}
}

// TestFirstLines covers the Go-side replacement for the "| head -20" pipeline
// in the git status snapshot: head is a PATH tool that Windows installs
// without external coreutils cannot rely on.
func TestFirstLines(t *testing.T) {
	t.Parallel()

	short := "a\nb\nc"
	if got := firstLines(short, 5); got != short {
		t.Fatalf("short input must be returned unchanged, got %q", got)
	}

	if got := firstLines(short, 2); got != "a\nb" {
		t.Fatalf("expected first two lines, got %q", got)
	}

	if got := firstLines("only", 1); got != "only" {
		t.Fatalf("single line must be unchanged, got %q", got)
	}
}

func TestProcessFileTruncatesOversizedContentOnRuneBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	body := strings.Repeat("中文约定\n", maxContextFileBytes)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	cf := processFile(path, &contextBudget{remaining: maxContextBytes})
	if cf == nil {
		t.Fatal("processFile returned nil for an existing file")
	}
	if !utf8.ValidString(cf.Content) {
		t.Fatal("truncation split a UTF-8 rune")
	}
	idx := strings.Index(cf.Content, "truncated at")
	if idx < 0 {
		t.Fatal("truncation marker missing")
	}
	// The marker follows the cut (plus its own "\n... (" prefix), so allow
	// that slack: the file body itself must not exceed the cap.
	if body := idx - len("\n... ("); body > maxContextFileBytes {
		t.Fatalf("kept %d bytes of file body; cap is %d", body, maxContextFileBytes)
	}
}

func TestProcessFileKeepsSmallFilesIntact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	body := "# 约定\n\n- 用 pnpm\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	cf := processFile(path, &contextBudget{remaining: maxContextBytes})
	if cf == nil || cf.Content != body {
		t.Fatalf("small file was rewritten: %#v", cf)
	}
}

// TestLoadContextFilesEnforcesTotalBudget covers the cap a per-file limit
// cannot: two files that each fit on their own must not both be injected once
// the total is exhausted, and the prompt must say how many were dropped.
func TestLoadContextFilesEnforcesTotalBudget(t *testing.T) {
	dir := t.TempDir()
	store, err := config.Init(dir, t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}

	half := maxContextBytes/2 + 1
	for _, name := range []string{"a.md", "b.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte("x"), half), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	budget := &contextBudget{remaining: maxContextBytes}
	files := loadContextFiles([]string{"a.md", "b.md"}, store, budget)

	if len(files) != 2 {
		t.Fatalf("want the first file plus an omission marker, got %d entries", len(files))
	}
	if !strings.HasSuffix(files[0].Path, "a.md") {
		t.Fatalf("first injected file = %q, want a.md (config order)", files[0].Path)
	}
	if files[1].Path != "(omitted)" || !strings.Contains(files[1].Content, "1 context file(s) omitted") {
		t.Fatalf("missing omission marker for the dropped file: %#v", files[1])
	}
	if budget.omitted != 0 {
		t.Fatalf("omission counter not reset after rendering the marker: %d", budget.omitted)
	}
}
