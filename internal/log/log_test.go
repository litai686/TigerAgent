package log

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareLogFileResetsExistingContent(t *testing.T) {
	for name, env := range map[string]string{"unset": "", "disabled": "0"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "admAgent.log")
			if err := os.WriteFile(path, []byte("previous run\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(EnvAppendLog, env)

			prepareLogFile(path)

			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != 0 {
				t.Fatalf("expected empty log file, got %d bytes", info.Size())
			}
		})
	}
}

func TestPrepareLogFileKeepsContentWhenAppending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admAgent.log")
	content := []byte("current launch\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAppendLog, "1")

	prepareLogFile(path)

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("expected content %q, got %q", content, got)
	}
}

func TestPrepareLogFileCreatesMissingDirectories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "cache", "admAgent.log")
	t.Setenv(EnvAppendLog, "")

	prepareLogFile(path)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("expected empty log file, got %d bytes", info.Size())
	}
}
