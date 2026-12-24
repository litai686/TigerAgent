package shell

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func writeScript(t *testing.T, dir, name, contents string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return filepath.ToSlash(path)
}

func randSuffix() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func TestIsPathPrefixed(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"./foo.sh", true},
		{"../foo.sh", true},
		{"/usr/bin/foo", true},
		{"foo", false},
		{"foo.sh", false},
		{"jq", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isPathPrefixed(c.in); got != c.want {
			t.Errorf("isPathPrefixed(%q) = %v, want %v", c.in, got, c.want)
		}
	}

	if runtime.GOOS == "windows" {
		winCases := []struct {
			in   string
			want bool
		}{
			{`C:\foo\bar.exe`, true},
			{`C:/foo/bar.exe`, true},
			{`c:\foo`, true},
			{`Z:/x`, true},
			{`C:`, false},
			{`\\server\share`, true},
		}
		for _, c := range winCases {
			if got := isPathPrefixed(c.in); got != c.want {
				t.Errorf("isPathPrefixed(%q) = %v, want %v", c.in, got, c.want)
			}
		}
	}
}

func TestParseShebang(t *testing.T) {
	type want struct {
		interp string
		args   []string
		errSub string
	}
	cases := []struct {
		name string
		in   string
		want want
	}{
		{
			name: "literal-no-args",
			in:   "#!/bin/bash\necho body\n",
			want: want{interp: "/bin/bash"},
		},
		{
			name: "literal-kernel-single-arg",
			in:   "#!/bin/bash -x -y\n",
			want: want{interp: "/bin/bash", args: []string{"-x -y"}},
		},
		{
			name: "env-basic",
			in:   "#!/usr/bin/env bash\n",
			want: want{interp: "bash"},
		},
		{
			name: "env-kernel-single-arg",
			in:   "#!/usr/bin/env bash -x\n",
			want: want{interp: "bash", args: []string{"-x"}},
		},
		{
			name: "env-dash-S-splits",
			in:   "#!/usr/bin/env -S bash -x\n",
			want: want{interp: "bash", args: []string{"-x"}},
		},
		{
			name: "env-dash-S-multi-args",
			in:   "#!/usr/bin/env -S bash -x --noprofile\n",
			want: want{interp: "bash", args: []string{"-x", "--noprofile"}},
		},
		{
			name: "leading-space",
			in:   "#! /usr/bin/env bash\n",
			want: want{interp: "bash"},
		},
		{
			name: "crlf",
			in:   "#!/bin/bash\r\n",
			want: want{interp: "/bin/bash"},
		},
		{
			name: "bare-env-name",
			in:   "#!env bash\n",
			want: want{interp: "bash"},
		},
		{
			name: "empty-after-hashbang",
			in:   "#!\n",
			want: want{errSub: "empty shebang"},
		},
		{
			name: "env-alone",
			in:   "#!/usr/bin/env\n",
			want: want{errSub: "missing program name"},
		},
		{
			name: "env-dash-S-alone",
			in:   "#!/usr/bin/env -S\n",
			want: want{errSub: "env -S requires a program"},
		},
		{
			name: "env-unknown-flag",
			in:   "#!/usr/bin/env -x bash\n",
			want: want{errSub: "unsupported env flag"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sb, err := parseShebang([]byte(c.in))
			if c.want.errSub != "" {
				if err == nil || !strings.Contains(err.Error(), c.want.errSub) {
					t.Fatalf("expected error containing %q, got: %v", c.want.errSub, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if sb.interpreter != c.want.interp {
				t.Errorf("interpreter = %q, want %q", sb.interpreter, c.want.interp)
			}
			if !equalStringSlice(sb.args, c.want.args) {
				t.Errorf("args = %v, want %v", sb.args, c.want.args)
			}
		})
	}
}

func equalStringSlice(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func TestIsBinary(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want bool
	}{
		{"shell", []byte("echo hi\n"), false},
		{"nul", []byte("hello\x00world"), true},
		{"elf", []byte{0x7F, 'E', 'L', 'F', 0x02, 0x01}, true},
		{"mz", []byte("MZ\x90\x00"), true},
		{"macho-64-le", []byte{0xCF, 0xFA, 0xED, 0xFE}, true},
		{"short-non-binary", []byte("a"), false},
	}
	for _, c := range cases {
		if got := isBinary(c.in); got != c.want {
			t.Errorf("%s: isBinary = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestDispatch_ShellSourceNoShebang(t *testing.T) {
	dir := t.TempDir()
	script := writeScript(t, dir, "args.sh", `echo "$1 $2"`)

	var stdout bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: script + " alpha beta",
		Cwd:     dir,
		Stdout:  &stdout,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if got := stdout.String(); got != "alpha beta\n" {
		t.Fatalf("stdout = %q, want %q", got, "alpha beta\n")
	}
}

func TestDispatch_EmptyFile(t *testing.T) {
	dir := t.TempDir()
	script := writeScript(t, dir, "empty.sh", "")

	var stdout, stderr bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: script,
		Cwd:     dir,
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v (stderr=%q)", err, stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("expected empty output, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestDispatch_ShellSourceComposesWithPipe(t *testing.T) {
	dir := t.TempDir()
	script := writeScript(t, dir, "emit.sh", `printf '"value"'`)

	var stdout bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: script + ` | jq -r .`,
		Cwd:     dir,
		Stdout:  &stdout,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if got := stdout.String(); got != "value\n" {
		t.Fatalf("stdout = %q, want %q", got, "value\n")
	}
}

func TestDispatch_MissingFile(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.sh")
	err := Run(t.Context(), RunOptions{
		Command: missing,
		Cwd:     dir,
	})
	if err == nil {
		t.Fatal("expected error for missing script, got nil")
	}
}

func TestDispatch_DirectoryNotFile(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "adir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	var stderr bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: "./adir",
		Cwd:     dir,
		Stderr:  &stderr,
	})
	if err == nil {
		t.Fatal("expected error when invoking a directory, got nil")
	}
	if !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("expected 'is a directory' in error, got: %v", err)
	}
}

func TestDispatch_BashShebang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX bash with Windows paths")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash not in PATH: %v", err)
	}
	_ = bash

	dir := t.TempDir()
	script := writeScript(t, dir, "bash-echo.sh", "#!/usr/bin/env bash\necho bashout\n")

	var stdout, stderr bytes.Buffer
	err = Run(t.Context(), RunOptions{
		Command: script,
		Cwd:     dir,
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v (stderr=%q)", err, stderr.String())
	}
	if got := stdout.String(); got != "bashout\n" {
		t.Fatalf("stdout = %q, want %q", got, "bashout\n")
	}
}

func TestDispatch_ShebangPassesExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX bash with Windows paths")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not in PATH: %v", err)
	}
	dir := t.TempDir()
	script := writeScript(t, dir, "fail.sh", "#!/usr/bin/env bash\nexit 5\n")

	err := Run(t.Context(), RunOptions{
		Command: script,
		Cwd:     dir,
	})
	if err == nil {
		t.Fatal("expected non-nil error from exit 5")
	}
	if code := ExitCode(err); code != 5 {
		t.Fatalf("ExitCode = %d, want 5", code)
	}
}

func TestDispatch_MissingInterpreter(t *testing.T) {
	dir := t.TempDir()
	script := writeScript(t, dir, "bad.sh", "#!/no/such/interpreter-"+randSuffix()+"\n:\n")

	var stderr bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: script,
		Cwd:     dir,
		Stderr:  &stderr,
	})
	if err == nil {
		t.Fatal("expected error for missing interpreter, got nil")
	}
	if ExitCode(err) == 0 {
		t.Fatalf("expected non-zero exit code, got 0")
	}
	if !strings.Contains(stderr.String(), "not found") {
		t.Fatalf("expected 'not found' in stderr, got: %q", stderr.String())
	}
}

func TestDispatch_BarePathNotHandled(t *testing.T) {
	dir := t.TempDir()
	err := Run(t.Context(), RunOptions{
		Command: "true",
		Cwd:     dir,
	})
	if err != nil {
		t.Fatalf("bare `true` should not trigger dispatch: %v", err)
	}
}

func TestDispatch_ProbeWindowClassifiesByHead(t *testing.T) {
	dir := t.TempDir()
	head := "echo prefix\n"
	padding := strings.Repeat(" ", probeWindow)
	contents := head + padding + "\x00\x00\x00"
	script := writeScript(t, dir, "long.sh", contents)

	var stdout bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: script,
		Cwd:     dir,
		Stdout:  &stdout,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if got := stdout.String(); !strings.HasPrefix(got, "prefix\n") {
		t.Fatalf("stdout = %q, want prefix %q", got, "prefix\n")
	}
}

func TestDispatch_BinaryPassthroughExecutes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on a Unix-style PATH binary")
	}
	src, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("no `true` binary on PATH: %v", err)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "copied-true")
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}

	runErr := Run(t.Context(), RunOptions{
		Command: dst,
		Cwd:     dir,
		Env:     os.Environ(),
	})
	if runErr != nil {
		t.Fatalf("expected copy of /bin/true to exit 0, got: %v", runErr)
	}
}

func TestDispatch_UnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission model")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode permission checks")
	}
	dir := t.TempDir()
	script := writeScript(t, dir, "unreadable.sh", "echo nope\n")
	if err := os.Chmod(script, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(script, 0o644) })

	err := Run(t.Context(), RunOptions{
		Command: script,
		Cwd:     dir,
	})
	if err == nil {
		t.Fatal("expected permission error, got nil")
	}
	if !strings.Contains(err.Error(), "permission") {
		t.Fatalf("expected 'permission' in error, got: %v", err)
	}
}

func TestDispatch_SymlinkLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires special privileges on Windows")
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.Symlink(b, a); err != nil {
		t.Fatalf("symlink a→b: %v", err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatalf("symlink b→a: %v", err)
	}

	err := Run(t.Context(), RunOptions{
		Command: a,
		Cwd:     dir,
	})
	if err == nil {
		t.Fatal("expected loop error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "too many") &&
		!strings.Contains(msg, "loop") &&
		!strings.Contains(msg, "level") {
		t.Fatalf("expected symlink-loop-ish error, got: %v", err)
	}
}

func TestResolveInterpreter_PermissiveFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows PATH lookup requires an extension-matched binary")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "bash")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake bash: %v", err)
	}
	t.Setenv("PATH", dir)

	missingDir := filepath.Join(dir, "definitely-not-here-"+randSuffix())
	resolved, err := resolveInterpreter(filepath.Join(missingDir, "bash"))
	if err != nil {
		t.Fatalf("expected fallback to succeed, got: %v", err)
	}
	if resolved != fake {
		t.Fatalf("resolved = %q, want %q", resolved, fake)
	}
}

func TestResolveInterpreter_NonENOENTErrorsSurface(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission model")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses dir mode permission checks")
	}
	dir := t.TempDir()
	inner := filepath.Join(dir, "private")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	interp := filepath.Join(inner, "bash")
	if err := os.WriteFile(interp, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write interpreter: %v", err)
	}
	if err := os.Chmod(inner, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(inner, 0o755) })

	_, err := resolveInterpreter(interp)
	if err == nil {
		t.Fatal("expected error for unreadable interpreter, got nil")
	}
	if !strings.Contains(err.Error(), "permission") {
		t.Fatalf("expected permission-denied error to surface, got: %v", err)
	}
}
