package shell

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeFindTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := []string{
		"a.txt",
		"README.md",
		filepath.Join("sub", "b.txt"),
		filepath.Join("sub", "deep", "c.txt"),
	}
	for _, rel := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func quotePath(p string) string {
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

func runFindCommand(t *testing.T, cwd, command string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: command,
		Cwd:     cwd,
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	return stdout.String(), stderr.String(), err
}

func TestFind_MaxDepth(t *testing.T) {
	if !useGoCoreUtils {
		t.Skip("Go coreutils are disabled on this platform")
	}
	root := makeFindTree(t)
	q := quotePath(root)

	tests := []struct {
		name string
		cmd  string
		want []string
	}{
		{
			name: "maxdepth 0 prints root only",
			cmd:  "find " + q + " -maxdepth 0",
			want: []string{root},
		},
		{
			name: "maxdepth 1 type f",
			cmd:  "find " + q + " -maxdepth 1 -type f",
			want: []string{
				filepath.Join(root, "README.md"),
				filepath.Join(root, "a.txt"),
			},
		},
		{
			name: "maxdepth 2 type f",
			cmd:  "find " + q + " -maxdepth 2 -type f",
			want: []string{
				filepath.Join(root, "README.md"),
				filepath.Join(root, "a.txt"),
				filepath.Join(root, "sub", "b.txt"),
			},
		},
		{
			name: "mindepth and maxdepth with type d",
			cmd:  "find " + q + " -mindepth 1 -maxdepth 1 -type d",
			want: []string{filepath.Join(root, "sub")},
		},
		{
			name: "name with maxdepth",
			cmd:  "find " + q + " -name '*.txt' -maxdepth 2",
			want: []string{
				filepath.Join(root, "a.txt"),
				filepath.Join(root, "sub", "b.txt"),
			},
		},
		{
			name: "iname is case insensitive",
			cmd:  "find " + q + " -maxdepth 1 -iname 'readme*'",
			want: []string{filepath.Join(root, "README.md")},
		},
		{
			name: "multiple roots",
			cmd:  "find " + quotePath(filepath.Join(root, "sub", "deep")) + " " + quotePath(filepath.Join(root, "a.txt")) + " -type f",
			want: []string{
				filepath.Join(root, "sub", "deep", "c.txt"),
				filepath.Join(root, "a.txt"),
			},
		},
		{
			name: "relative root resolves against shell cwd",
			cmd:  "find . -maxdepth 1 -name 'a.txt'",
			want: []string{filepath.Join(root, "a.txt")},
		},
		{
			name: "default root is dot",
			cmd:  "find -maxdepth 1 -type d",
			want: []string{root, filepath.Join(root, "sub")},
		},
		{
			name: "equals form",
			cmd:  "find " + q + " -maxdepth=1 -name 'a.txt'",
			want: []string{filepath.Join(root, "a.txt")},
		},
		{
			name: "piped output",
			cmd:  "find " + q + " -maxdepth 1 -name 'a.txt' | cat",
			want: []string{filepath.Join(root, "a.txt")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, err := runFindCommand(t, root, tt.cmd)
			if err != nil {
				t.Fatalf("Run returned error: %v (stderr=%q)", err, stderr)
			}
			var got []string
			if trimmed := strings.TrimRight(stdout, "\n"); trimmed != "" {
				got = strings.Split(trimmed, "\n")
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %d lines %q, want %d %q", len(got), got, len(tt.want), tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("line %d = %q, want %q (all: %q)", i, got[i], tt.want[i], got)
				}
			}
		})
	}
}

func TestFind_Errors(t *testing.T) {
	if !useGoCoreUtils {
		t.Skip("Go coreutils are disabled on this platform")
	}
	root := makeFindTree(t)
	q := quotePath(root)

	tests := []struct {
		name    string
		cmd     string
		wantErr string
	}{
		{name: "negative maxdepth", cmd: "find " + q + " -maxdepth -1", wantErr: "invalid argument"},
		{name: "non numeric maxdepth", cmd: "find " + q + " -maxdepth abc", wantErr: "invalid argument"},
		{name: "invalid type", cmd: "find " + q + " -type z", wantErr: "not a valid file type"},
		{name: "unsupported predicate", cmd: "find " + q + " -exec rm", wantErr: "unsupported predicate"},
		{name: "missing value", cmd: "find " + q + " -maxdepth", wantErr: "missing argument"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, stderr, err := runFindCommand(t, root, tt.cmd)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v (stderr=%q), want containing %q", err, stderr, tt.wantErr)
			}
		})
	}

	t.Run("missing path exits 1", func(t *testing.T) {
		missing := filepath.Join(root, "does-not-exist")
		_, stderr, err := runFindCommand(t, root, "find "+quotePath(missing)+" -maxdepth 1")
		if err == nil {
			t.Fatal("expected error for missing path")
		}
		if ExitCode(err) != 1 {
			t.Fatalf("ExitCode = %d, want 1", ExitCode(err))
		}
		if !strings.Contains(stderr, "does-not-exist") {
			t.Fatalf("stderr = %q, want missing path mentioned", stderr)
		}
	})
}
