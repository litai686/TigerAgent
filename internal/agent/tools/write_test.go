package tools

import (
	"context"

	"encoding/json"
	"github.com/tigerAgent/tigerAgent/internal/filetracker"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

type mockFileTrackerService struct{}

func (m mockFileTrackerService) RecordRead(ctx context.Context, sessionID, path string) {}

func (m mockFileTrackerService) LastReadTime(ctx context.Context, sessionID, path string) time.Time {
	return time.Now()
}

func (m mockFileTrackerService) ListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	return nil, nil
}

func (m mockFileTrackerService) RecordWrite(sessionID, path string) {}

func (m mockFileTrackerService) LastWriteBy(path string) (string, time.Time, bool) {
	return "", time.Time{}, false
}

func TestWriteToolWritesEmptyNewFile(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	tool := NewWriteTool(&mockPermissionService{}, &mockHistoryService{}, mockFileTrackerService{}, workingDir, func(string) (string, bool) { return "", false })

	input, err := json.Marshal(WriteParams{FilePath: "empty.txt", Content: ""})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "test-call",
		Name:  WriteToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	require.False(t, resp.IsError)

	b, err := os.ReadFile(filepath.Join(workingDir, "empty.txt"))
	require.NoError(t, err)
	require.Equal(t, "", string(b))
}

func (mockFileTrackerService) ForgetSession(string) {}

func (mockFileTrackerService) RecordReadCoverage(context.Context, string, string, string, bool) {}

func (mockFileTrackerService) ReadCoverage(context.Context, string, string) (filetracker.Coverage, bool) {
	return filetracker.Coverage{}, false
}
