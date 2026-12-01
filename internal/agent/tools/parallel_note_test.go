package tools

import (
	"context"

	"encoding/json"
	"github.com/tigerAgent/tigerAgent/internal/filetracker"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// noteTracker is a file tracker stub that reports a fixed last writer and
// records the writes it is told about, so the parallel-session note and the
// RecordWrite wiring can be asserted without a database.
type noteTracker struct {
	mockFileTrackerService

	lastWriter string
	lastWrite  time.Time
	hasMark    bool
	recorded   []string
}

func (n *noteTracker) RecordWrite(sessionID, path string) {
	n.recorded = append(n.recorded, sessionID+" "+path)
}

func (n *noteTracker) LastWriteBy(path string) (string, time.Time, bool) {
	return n.lastWriter, n.lastWrite, n.hasMark
}

func TestParallelWriteNote(t *testing.T) {
	t.Parallel()

	recent := time.Now().Add(-10 * time.Second)
	other := &noteTracker{lastWriter: "session-1", lastWrite: recent, hasMark: true}
	note := parallelWriteNote(other, "session-2", "dir/file.go")
	require.Contains(t, note, "another session wrote")
	require.Contains(t, note, "file.go")

	// The session's own write is not a cross-session signal.
	require.Empty(t, parallelWriteNote(other, "session-1", "dir/file.go"))

	// Marks past the window are noise (and are not reported).
	stale := &noteTracker{lastWriter: "session-1", lastWrite: time.Now().Add(-time.Hour), hasMark: true}
	require.Empty(t, parallelWriteNote(stale, "session-2", "dir/file.go"))

	// Nothing recorded / no tracker / no session: no note.
	require.Empty(t, parallelWriteNote(&noteTracker{}, "session-2", "dir/file.go"))
	require.Empty(t, parallelWriteNote(nil, "session-2", "dir/file.go"))
	require.Empty(t, parallelWriteNote(other, "", "dir/file.go"))
}

// TestWriteToolNotesOtherSessionWrite covers the wiring end to end: the tool
// result carries the note and the tracker learns about this session's write
// (which is what lets the *next* session be warned).
func TestWriteToolNotesOtherSessionWrite(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "session-2")
	tracker := &noteTracker{
		lastWriter: "session-1",
		lastWrite:  time.Now().Add(-time.Second),
		hasMark:    true,
	}
	tool := NewWriteTool(&mockPermissionService{}, &mockHistoryService{}, tracker, workingDir, func(string) (string, bool) { return "", false })

	input, err := json.Marshal(WriteParams{FilePath: "shared.go", Content: "package main\n"})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call-1", Name: WriteToolName, Input: string(input)})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "another session wrote")

	abs, err := filepath.Abs(filepath.Join(workingDir, "shared.go"))
	require.NoError(t, err)
	require.Equal(t, []string{"session-2 " + filepath.Clean(abs)}, tracker.recorded,
		"the tool must record its own write so a later session sees it")
}

// TestEditToolRecordsWrite is the same contract for edit (which funnels its
// writes through createNewFile / replaceContent / deleteContent).
func TestEditToolRecordsWrite(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "session-1")
	tracker := &noteTracker{}
	tool := NewEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, workingDir)

	input, err := json.Marshal(EditParams{FilePath: "new.txt", NewString: "hello\n"})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call-1", Name: EditToolName, Input: string(input)})
	require.NoError(t, err)
	require.False(t, resp.IsError)

	require.Len(t, tracker.recorded, 1)
	require.True(t, strings.HasPrefix(tracker.recorded[0], "session-1 "), "recorded: %v", tracker.recorded)
	require.True(t, strings.HasSuffix(tracker.recorded[0], "new.txt"), "recorded: %v", tracker.recorded)
}

func (noteTracker) ForgetSession(string) {}

func (noteTracker) RecordReadCoverage(context.Context, string, string, string, bool) {}

func (noteTracker) ReadCoverage(context.Context, string, string) (filetracker.Coverage, bool) {
	return filetracker.Coverage{}, false
}
