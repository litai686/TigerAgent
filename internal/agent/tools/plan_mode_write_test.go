package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
	"github.com/stretchr/testify/require"
)

// planModePermissionService reports plan (read-only) mode as active while
// otherwise behaving like mockPermissionService (all requests granted).
type planModePermissionService struct {
	*mockPermissionService
}

func (m *planModePermissionService) PlanMode() bool { return true }

func newPlanModePermissions() *planModePermissionService {
	return &planModePermissionService{mockPermissionService: &mockPermissionService{}}
}

func TestEditToolBlockedInPlanMode(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	tool := NewEditTool(nil, newPlanModePermissions(), &mockHistoryService{}, mockFileTrackerService{}, workingDir)

	input, err := json.Marshal(EditParams{FilePath: "new.txt", NewString: "hello"})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "c", Name: EditToolName, Input: string(input)})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "Plan mode")

	_, statErr := os.Stat(filepath.Join(workingDir, "new.txt"))
	require.True(t, os.IsNotExist(statErr), "file must not be created in plan mode")
}

func TestWriteToolBlockedInPlanMode(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	tool := NewWriteTool(nil, newPlanModePermissions(), &mockHistoryService{}, mockFileTrackerService{}, workingDir)

	input, err := json.Marshal(WriteParams{FilePath: "new.txt", Content: "hello"})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "c", Name: WriteToolName, Input: string(input)})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "Plan mode")

	_, statErr := os.Stat(filepath.Join(workingDir, "new.txt"))
	require.True(t, os.IsNotExist(statErr), "file must not be created in plan mode")
}

func TestMultiEditToolBlockedInPlanMode(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	testFile := filepath.Join(workingDir, "existing.txt")
	require.NoError(t, os.WriteFile(testFile, []byte("line 1\nline 2\n"), 0o644))

	tool := NewMultiEditTool(nil, newPlanModePermissions(), &mockHistoryService{}, mockFileTrackerService{}, workingDir)

	input, err := json.Marshal(MultiEditParams{
		FilePath: "existing.txt",
		Edits:    []MultiEditOperation{{OldString: "line 1", NewString: "LINE 1"}},
	})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "c", Name: MultiEditToolName, Input: string(input)})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "Plan mode")

	b, readErr := os.ReadFile(testFile)
	require.NoError(t, readErr)
	require.Equal(t, "line 1\nline 2\n", string(b), "file must be unchanged in plan mode")
}
