package prompt

import "testing"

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
