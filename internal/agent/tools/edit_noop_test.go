package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEditToolRejectsIdenticalStrings(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "f.go")
	require.NoError(t, os.WriteFile(path, []byte("x := 1\n"), 0o644))
	tool := NewEditTool(&mockPermissionService{}, &mockHistoryService{}, &mockFileTrackerService{}, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "x := 1\n",
		NewString: "x := 1\n",
	})
	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "old_string and new_string are identical")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "x := 1\n", string(got), "a no-op edit must not touch the file")
}

func TestEditToolReportsAlreadyAppliedNoop(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "f.go")
	require.NoError(t, os.WriteFile(path, []byte("alpha\nbeta\n"), 0o644))
	tracker := &staleTracker{reads: map[string]time.Time{path: time.Now()}}
	tool := NewEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "alpha\nbetta\n",
		NewString: "alpha\nbeta\n",
	})
	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "already contains new_string")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "alpha\nbeta\n", string(got), "a no-op edit must not touch the file")
}
