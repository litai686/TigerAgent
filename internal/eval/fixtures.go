package eval

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// embeddedNameGitignore is how a fixture's .gitignore is stored in the repo.
// go:embed skips files whose name starts with "." or "_" (and whole
// directories that look like a nested module), so fixtures store dot-stripped
// or suffixed names and Materialize restores the real ones.
const embeddedNameGitignore = "gitignore"

// fixtureRenames maps storage names back to the name the working tree needs.
var fixtureRenames = map[string]string{
	embeddedNameGitignore: ".gitignore",
	// A checked-in go.mod makes the fixture directory look like a nested
	// module, which go:embed refuses to include.
	"go.mod.tmpl": "go.mod",
}

// Fixtures reads fixture trees either from the binary (embedded) or from a
// directory on disk.
type Fixtures struct {
	fsys fs.FS
	root string
}

// EmbeddedFixtures returns the fixtures compiled into the binary.
func EmbeddedFixtures() Fixtures {
	return Fixtures{fsys: embeddedFixtures, root: "fixtures"}
}

// FixturesFromDir returns fixtures rooted at dir.
func FixturesFromDir(dir string) (Fixtures, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return Fixtures{}, fmt.Errorf("fixtures directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return Fixtures{}, fmt.Errorf("fixtures path %q is not a directory", dir)
	}
	return Fixtures{fsys: os.DirFS(dir), root: "."}, nil
}

func (f Fixtures) paths(name string) string {
	if f.root == "." {
		return name
	}
	return path.Join(f.root, name)
}

// Has reports whether a fixture with the given name exists.
func (f Fixtures) Has(name string) bool {
	if f.fsys == nil || name == "" || strings.Contains(name, "..") {
		return false
	}
	info, err := fs.Stat(f.fsys, f.paths(name))
	return err == nil && info.IsDir()
}

// Materialize writes fixture name into dest. dest is created if missing; an
// existing non-empty dest is an error so a stale tree can never leak into a
// run.
func (f Fixtures) Materialize(name, dest string) error {
	if !f.Has(name) {
		return fmt.Errorf("unknown fixture %q", name)
	}
	if entries, err := os.ReadDir(dest); err == nil && len(entries) > 0 {
		return fmt.Errorf("destination %q is not empty", dest)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("create working tree: %w", err)
	}

	root := f.paths(name)
	return fs.WalkDir(f.fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(filepath.FromSlash(root), filepath.FromSlash(p))
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dest, restoreFixtureName(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := fs.ReadFile(f.fsys, p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

// restoreFixtureName maps a storage path back to the name the working tree
// needs (see fixtureRenames).
func restoreFixtureName(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, part := range parts {
		if real, ok := fixtureRenames[part]; ok {
			parts[i] = real
		}
	}
	return filepath.Join(parts...)
}

// loadTasksDir loads every *.json task file directly inside dir.
func loadTasksDir(dir string) ([]Task, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read tasks directory %q: %w", dir, err)
	}
	var tasks []Task
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read task %s: %w", entry.Name(), err)
		}
		task, err := parseTask(data)
		if err != nil {
			return nil, fmt.Errorf("task %s: %w", entry.Name(), err)
		}
		tasks = append(tasks, task)
	}
	if len(tasks) == 0 {
		return nil, errors.New("no tasks found in " + dir)
	}
	return tasks, nil
}
