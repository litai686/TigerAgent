package log

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareLogFileResetsExistingContent(t *testing.T) {
	for name, env := range map[string]string{"unset": "", "disabled": "0"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tigerAgent.log")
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
	path := filepath.Join(t.TempDir(), "tigerAgent.log")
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
	path := filepath.Join(t.TempDir(), "nested", "cache", "tigerAgent.log")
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

func TestWritePanicToAppendsRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tigerAgent-panic.log")

	if err := WritePanicTo(path, "agent.run", "boom", []byte("goroutine 7 [running]:")); err != nil {
		t.Fatal(err)
	}
	if err := WritePanicTo(path, "app.Subscribe", "second", []byte("stack-2")); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{
		"panic in agent.run", "value: boom", "goroutine 7 [running]:",
		"panic in app.Subscribe", "value: second", "stack-2",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("panic log missing %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "panic in "); n != 2 {
		t.Fatalf("expected 2 appended records, got %d:\n%s", n, got)
	}
}

func TestWritePanicToRotatesOversizedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tigerAgent-panic.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxPanicLogBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if err := WritePanicTo(path, "agent.run", "x", []byte("y")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".prev"); err != nil {
		t.Fatalf("expected oversized panic log to be rotated: %v", err)
	}
}

func TestRecoverPanicWritesDedicatedFile(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("TIGERAGENT_CACHE_DIR", cacheDir)

	func() {
		defer RecoverPanic("app.Subscribe", nil)
		panic("kaboom")
	}()

	data, err := os.ReadFile(filepath.Join(cacheDir, panicLogName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "panic in app.Subscribe") {
		t.Fatalf("recovered panic not written to dedicated file:\n%s", data)
	}
}
