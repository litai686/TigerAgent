package fsext

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildProjectTree(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	write := func(rel string) {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("go.mod")
	write("internal/agent/tools/view.go")
	write("internal/agent/tools/ls.go")
	write("internal/session/session.go")
	// A nested directory that exceeds the requested depth should be elided
	// from the snapshot when the walk is depth-limited.
	write("a/b/c/d/e/deep.go")

	tree, err := BuildProjectTree(root, 4, 200)
	if err != nil {
		t.Fatalf("BuildProjectTree: %v", err)
	}

	for _, want := range []string{"go.mod", "internal/", "view.go", "session.go"} {
		if !strings.Contains(tree, want) {
			t.Errorf("tree missing %q:\n%s", want, tree)
		}
	}

	// The deeply nested file is beyond depth 4, so it must not appear.
	if strings.Contains(tree, "deep.go") {
		t.Errorf("tree should not include deep.go beyond depth limit:\n%s", tree)
	}
}
