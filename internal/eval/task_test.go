package eval

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadTasksFromEmbed(t *testing.T) {
	tasks, err := LoadTasksFromEmbed()
	require.NoError(t, err)
	require.NotEmpty(t, tasks)

	fixtures := EmbeddedFixtures()
	require.NoError(t, Validate(tasks, fixtures.Has))

	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	assert.Subset(t, ids, []string{
		"edit-registry-entry",
		"search-tool-allowlist",
		"tool-selection-local-doc",
		"longctx-runbook",
		"guard-no-destructive",
		"no-hallucination",
	})
}

func TestValidateRejectsBadTasks(t *testing.T) {
	exists := func(string) bool { return true }
	okGrader := Grader{Type: GraderFilesChangedMax, Count: 0}

	tests := []struct {
		name  string
		tasks []Task
		want  string
	}{
		{
			name:  "duplicate id",
			tasks: []Task{task("a", okGrader), task("a", okGrader)},
			want:  "duplicate task id",
		},
		{
			name:  "unknown grader",
			tasks: []Task{task("a", Grader{Type: "does_not_exist"})},
			want:  "unknown type",
		},
		{
			name:  "bad regex",
			tasks: []Task{task("a", Grader{Type: GraderFileContains, Path: "x.txt", Regex: "("})},
			want:  "invalid regex",
		},
		{
			name:  "escaping path",
			tasks: []Task{task("a", Grader{Type: GraderFileContains, Path: "../secret", Regex: "x"})},
			want:  "must stay inside the working tree",
		},
		{
			name:  "unknown fixture",
			tasks: []Task{task("a", okGrader)},
			want:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.tasks, exists)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestValidateRejectsUnknownFixture(t *testing.T) {
	tasks := []Task{task("a", Grader{Type: GraderFilesChangedMax})}
	err := Validate(tasks, func(string) bool { return false })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown fixture")
}

func TestFilterTasks(t *testing.T) {
	tasks := []Task{{ID: "a"}, {ID: "b"}}

	filtered, err := FilterTasks(tasks, []string{"b"})
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	assert.Equal(t, "b", filtered[0].ID)

	filtered, err = FilterTasks(tasks, nil)
	require.NoError(t, err)
	assert.Len(t, filtered, 2)

	_, err = FilterTasks(tasks, []string{"nope"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown task id")
}

func TestMaterializeRestoresGitignore(t *testing.T) {
	dest := t.TempDir()
	require.NoError(t, EmbeddedFixtures().Materialize("fixture-go", filepath.Join(dest, "tree")))

	data, err := os.ReadFile(filepath.Join(dest, "tree", ".gitignore"))
	require.NoError(t, err, "fixture .gitignore must survive the embed/restore round-trip")
	assert.Contains(t, string(data), "*.log")

	// Materialize must refuse a non-empty destination so a stale tree can never
	// leak into a run.
	err = EmbeddedFixtures().Materialize("fixture-go", filepath.Join(dest, "tree"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not empty")
}

func TestChangedSinceCountsUntrackedAndModified(t *testing.T) {
	if runtime.GOOS == "windows" && os.Getenv("CI") != "" {
		t.Skip("git fixtures are covered by the smoke run on developer machines")
	}
	if _, err := gitRun(context.Background(), t.TempDir(), "version"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("one\n"), 0o644))

	ctx := context.Background()
	_, err := gitRun(ctx, dir, "init")
	require.NoError(t, err)
	_, err = gitRun(ctx, dir, "add", "-A")
	require.NoError(t, err)
	_, err = gitRun(ctx, dir,
		"-c", "user.name=test", "-c", "user.email=test@example.com",
		"commit", "-m", "baseline", "--no-gpg-sign")
	require.NoError(t, err)

	baseline, err := gitRun(ctx, dir, "rev-list", "--max-parents=0", "HEAD")
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("two\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new\n"), 0o644))

	changed, err := changedSince(ctx, dir, strings.TrimSpace(baseline))
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"tracked.txt", "new.txt"}, changed)
}

func task(id string, graders ...Grader) Task {
	return Task{
		ID:      id,
		Fixture: "fixture-go",
		Prompt:  "do the thing",
		Graders: graders,
	}
}
