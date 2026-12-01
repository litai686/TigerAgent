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
	"github.com/tigerAgent/tigerAgent/internal/config"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
)

// staleTracker is a file tracker stub whose read records are chosen by the
// test, so the guard and the bash hint can be driven without a database.
type staleTracker struct {
	mockFileTrackerService

	reads    map[string]time.Time
	list     []string
	recorded []string
}

func (s *staleTracker) RecordRead(ctx context.Context, sessionID, path string) {
	if s.reads == nil {
		s.reads = map[string]time.Time{}
	}
	// A read record is what permits the next edit, so a real refresh must be
	// visible to LastReadTime or a retry loop would look correct in tests.
	s.reads[path] = time.Now().Truncate(time.Second)
	s.recorded = append(s.recorded, path)
}

func (s *staleTracker) LastReadTime(ctx context.Context, sessionID, path string) time.Time {
	return s.reads[path]
}

func (s *staleTracker) ListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	return s.list, nil
}

// writeStaleFile writes content and reports a read time older than the file's
// mtime: the "changed on disk after the last read" state under test.
func writeStaleFile(t *testing.T, dir, name, content string) (string, time.Time) {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path, time.Now().Add(-time.Hour).Truncate(time.Second)
}

func runTool(t *testing.T, tool fantasy.AgentTool, ctx context.Context, name string, input any) fantasy.ToolResponse {
	t.Helper()
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call-1", Name: name, Input: string(raw)})
	require.NoError(t, err)
	return resp
}

func TestDetectStaleRead(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "f.txt")
	require.NoError(t, os.WriteFile(path, []byte("x\n"), 0o644))
	info, err := os.Stat(path)
	require.NoError(t, err)
	now := time.Now().Truncate(time.Second)

	require.False(t, detectStaleRead(info, time.Time{}).changed, "no read record: nothing to compare")
	require.False(t, detectStaleRead(nil, now).changed, "missing stat: nothing to compare")
	require.False(t, detectStaleRead(info, info.ModTime()).changed, "same mtime: unchanged")
	require.False(t, detectStaleRead(info, now.Add(time.Minute)).changed, "read after the write: unchanged")
	require.True(t, detectStaleRead(info, now.Add(-time.Minute)).changed, "read before the write: changed")
}

func TestExactAnchorStillFits(t *testing.T) {
	t.Parallel()

	content := "a\nb\nc\n"
	require.True(t, exactAnchorStillFits(content, "a\nb", false))
	require.False(t, exactAnchorStillFits("a\nb\na\n", "a", false), "two matches is ambiguous, not applicable")
	require.False(t, exactAnchorStillFits(content, "zzz", false))
	require.False(t, exactAnchorStillFits(content, "", false), "empty anchor is a creation, not an edit")

	// Drift-tolerant matches must not count: the file moved under the model.
	require.False(t, exactAnchorStillFits(content, "  a\n b", false))
}

func TestExactAnchorsStillFit(t *testing.T) {
	t.Parallel()

	content := "one\ntwo\nthree\n"
	require.True(t, exactAnchorsStillFit(content, []MultiEditOperation{
		{OldString: "one", NewString: "ONE"},
		{OldString: "two", NewString: "TWO"},
	}), "sequential exact matches apply")

	require.False(t, exactAnchorsStillFit(content, []MultiEditOperation{
		{OldString: "one", NewString: "ONE"},
		{OldString: "missing", NewString: "X"},
	}), "one bad anchor rejects the batch")

	// The first edit rewrites the text the second one anchors on.
	require.False(t, exactAnchorsStillFit(content, []MultiEditOperation{
		{OldString: "two", NewString: "TWO"},
		{OldString: "two", NewString: "TWO"},
	}), "anchors are resolved against the running content")
}

// TestEditToolAppliesStaleMatchingEdit is the incident this guard rewrite
// comes from: gofumpt rewrote the file after the last read, and the model's
// revert still matched exactly. It must apply, not fail.
func TestEditToolAppliesStaleMatchingEdit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path, lastRead := writeStaleFile(t, dir, "a.go", "line1\nline2\n")
	tracker := &staleTracker{reads: map[string]time.Time{path: lastRead}}
	tool := NewEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "line2\n",
		NewString: "LINE2\n",
	})
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "changed on disk after your last read")
	require.Contains(t, resp.Content, "still matched exactly")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "line1\nLINE2\n", string(got))
}

// TestEditToolRejectsStaleMismatchedEdit covers the other half: the anchor is
// gone, so nothing is written and the rejection carries the current content
// plus a refreshed read record so the retry can succeed immediately.
func TestEditToolRejectsStaleMismatchedEdit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path, lastRead := writeStaleFile(t, dir, "b.go", "lineA\nlineB\n")
	tracker := &staleTracker{reads: map[string]time.Time{path: lastRead}}
	tool := NewEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "line1\n",
		NewString: "LINE1\n",
	})
	require.True(t, resp.IsError)
	require.True(t, IsStaleReadError(resp.Content), resp.Content)
	require.Contains(t, resp.Content, "<actual_file_content>")
	require.Contains(t, resp.Content, "lineA")
	require.Contains(t, resp.Content, "NOT applied")
	require.Contains(t, tracker.recorded, path, "a whole-file rejection must count as a read")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "lineA\nlineB\n", string(got), "a rejected edit must not touch the file")

	retry := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "lineB\n",
		NewString: "LINEB\n",
	})
	require.False(t, retry.IsError, retry.Content)
}

func TestMultiEditToolStaleBatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path, lastRead := writeStaleFile(t, dir, "c.go", "one\ntwo\nthree\n")
	tracker := &staleTracker{reads: map[string]time.Time{path: lastRead}}
	tool := NewMultiEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, MultiEditToolName, MultiEditParams{
		FilePath: path,
		Edits: []MultiEditOperation{
			{OldString: "one", NewString: "ONE"},
			{OldString: "missing", NewString: "X"},
		},
	})
	require.True(t, resp.IsError)
	require.True(t, IsStaleReadError(resp.Content), resp.Content)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "one\ntwo\nthree\n", string(got), "a rejected batch must apply nothing")
}

func TestMultiEditToolAppliesStaleMatchingBatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path, lastRead := writeStaleFile(t, dir, "c.go", "one\ntwo\nthree\n")
	tracker := &staleTracker{reads: map[string]time.Time{path: lastRead}}
	tool := NewMultiEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, MultiEditToolName, MultiEditParams{
		FilePath: path,
		Edits: []MultiEditOperation{
			{OldString: "one", NewString: "ONE"},
			{OldString: "two", NewString: "TWO"},
		},
	})
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "changed on disk after your last read")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "ONE\nTWO\nthree\n", string(got))
}

func TestWriteToolStaleRead(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path, lastRead := writeStaleFile(t, dir, "d.go", "package d\n")
	tracker := &staleTracker{reads: map[string]time.Time{path: lastRead}}
	tool := NewWriteTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir, func(string) (string, bool) { return "", false })
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, WriteToolName, WriteParams{FilePath: path, Content: "package d\n\nvar x = 1\n"})
	require.True(t, resp.IsError)
	require.True(t, IsStaleReadError(resp.Content), resp.Content)
	require.Contains(t, resp.Content, "write replaces the whole file")
	require.Contains(t, resp.Content, "package d")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "package d\n", string(got), "a rejected write must not touch the file")

	retry := runTool(t, tool, ctx, WriteToolName, WriteParams{FilePath: path, Content: "package d\n\nvar x = 1\n"})
	require.False(t, retry.IsError, retry.Content)
}

func TestWriteToolRequiresReadForExistingFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path, _ := writeStaleFile(t, dir, "e.go", "package e\n")
	tool := NewWriteTool(&mockPermissionService{}, &mockHistoryService{}, &staleTracker{}, dir, func(string) (string, bool) { return "", false })
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, WriteToolName, WriteParams{FilePath: path, Content: "package e\n\nvar y = 2\n"})
	require.True(t, resp.IsError)
	require.True(t, IsMustReadError(resp.Content), resp.Content)
	require.Contains(t, resp.Content, "View tool")
	require.Contains(t, resp.Content, "write replaces the whole file")
	require.NotContains(t, resp.Content, "the edit does not match", "write has no anchor: the rejection must not reuse the edit wording")
	require.Contains(t, resp.Content, "package e", "the rejection must quote the current content")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "package e\n", string(got), "a rejected write must not touch the file")

	retry := runTool(t, tool, ctx, WriteToolName, WriteParams{FilePath: path, Content: "package e\n\nvar y = 2\n"})
	require.False(t, retry.IsError, retry.Content)
}

// TestEditToolAppliesUnreadMatchingEdit is the grep-then-edit case: the
// session never opened the file, but old_string is verbatim present, so there
// is nothing a view could add.
func TestEditToolAppliesUnreadMatchingEdit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "f.go")
	require.NoError(t, os.WriteFile(path, []byte("line1\nline2\n"), 0o644))
	tracker := &staleTracker{}
	tool := NewEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "line2\n",
		NewString: "LINE2\n",
	})
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "this session had not read")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "line1\nLINE2\n", string(got))
}

// TestEditToolRejectsUnreadMismatchedEdit covers the refusal that remains: the
// anchor is not in the file, so the content comes back with the error and the
// retry needs no separate view.
func TestEditToolRejectsUnreadMismatchedEdit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "g.go")
	require.NoError(t, os.WriteFile(path, []byte("lineA\nlineB\n"), 0o644))
	tracker := &staleTracker{}
	tool := NewEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "line1\n",
		NewString: "LINE1\n",
	})
	require.True(t, resp.IsError)
	require.True(t, IsMustReadError(resp.Content), resp.Content)
	require.Contains(t, resp.Content, "<actual_file_content>")
	require.Contains(t, resp.Content, "lineA")
	require.Contains(t, tracker.recorded, path)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "lineA\nlineB\n", string(got), "a rejected edit must not touch the file")

	retry := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "lineB\n",
		NewString: "LINEB\n",
	})
	require.False(t, retry.IsError, retry.Content)
}

func TestMultiEditToolRejectsUnreadMismatchedBatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "h.go")
	require.NoError(t, os.WriteFile(path, []byte("one\ntwo\n"), 0o644))
	tool := NewMultiEditTool(&mockPermissionService{}, &mockHistoryService{}, &staleTracker{}, dir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, MultiEditToolName, MultiEditParams{
		FilePath: path,
		Edits: []MultiEditOperation{
			{OldString: "one", NewString: "ONE"},
			{OldString: "missing", NewString: "X"},
		},
	})
	require.True(t, resp.IsError)
	require.True(t, IsMustReadError(resp.Content), resp.Content)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "one\ntwo\n", string(got))

	resp = runTool(t, tool, ctx, MultiEditToolName, MultiEditParams{
		FilePath: path,
		Edits: []MultiEditOperation{
			{OldString: "one", NewString: "ONE"},
			{OldString: "two", NewString: "TWO"},
		},
	})
	require.False(t, resp.IsError, resp.Content)

	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "ONE\nTWO\n", string(got), "the retry after the quoted content must land")
}

// TestGuardWithholdsContentOutsideWorkingDir: a refusal may only quote the file
// when it lives inside the working directory. Outside it, view is the tool that
// asks for permission, and edit/multiedit/write run the guard before their own
// permission request, so quoting the bytes would disclose an unapproved read.
func TestGuardWithholdsContentOutsideWorkingDir(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	path, lastRead := writeStaleFile(t, t.TempDir(), "secret.go", "TOP_SECRET=1\n")
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	unread := &staleTracker{}
	tool := NewEditTool(&mockPermissionService{}, &mockHistoryService{}, unread, workingDir)
	resp := runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "not-there\n",
		NewString: "x\n",
	})
	require.True(t, resp.IsError)
	require.True(t, IsMustReadError(resp.Content), resp.Content)
	require.NotContains(t, resp.Content, "TOP_SECRET")
	require.NotContains(t, resp.Content, "<actual_file_content>")
	require.Empty(t, unread.recorded, "an outside path must not be registered as read")

	stale := &staleTracker{reads: map[string]time.Time{path: lastRead}}
	tool = NewEditTool(&mockPermissionService{}, &mockHistoryService{}, stale, workingDir)
	resp = runTool(t, tool, ctx, EditToolName, EditParams{
		FilePath:  path,
		OldString: "not-there\n",
		NewString: "x\n",
	})
	require.True(t, resp.IsError)
	require.True(t, IsStaleReadError(resp.Content), resp.Content)
	require.NotContains(t, resp.Content, "TOP_SECRET")
	require.NotContains(t, resp.Content, "<actual_file_content>")
	require.Empty(t, stale.recorded, "an outside path must not be registered as read")

	writeTool := NewWriteTool(&mockPermissionService{}, &mockHistoryService{}, &staleTracker{}, workingDir, func(string) (string, bool) { return "", false })
	resp = runTool(t, writeTool, ctx, WriteToolName, WriteParams{FilePath: path, Content: "x\n"})
	require.True(t, resp.IsError)
	require.NotContains(t, resp.Content, "TOP_SECRET")
	require.NotContains(t, resp.Content, "<actual_file_content>")
}

// TestChangedReadFilesNote covers the bash wiring: only files the session read
// and that changed afterwards are reported.
func TestChangedReadFilesNote(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	changed, lastRead := writeStaleFile(t, dir, "changed.go", "x\n")
	untouched := filepath.Join(dir, "untouched.go")
	require.NoError(t, os.WriteFile(untouched, []byte("y\n"), 0o644))

	tracker := &staleTracker{
		reads: map[string]time.Time{changed: lastRead, untouched: time.Now()},
		list:  []string{changed, untouched},
	}
	note := changedReadFilesNote(context.Background(), tracker, "s1")
	require.Contains(t, note, changed)
	require.NotContains(t, note, untouched)

	require.Empty(t, changedReadFilesNote(context.Background(), nil, "s1"), "no tracker: no note")
	require.Empty(t, changedReadFilesNote(context.Background(), tracker, ""), "no session: no note")
}

func TestBashToolNotesChangedReadFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "fmt.go")
	require.NoError(t, os.WriteFile(target, []byte("before\n"), 0o644))
	lastRead := time.Now().Add(-time.Hour).Truncate(time.Second)
	tracker := &staleTracker{
		reads: map[string]time.Time{target: lastRead},
		list:  []string{target},
	}

	perms := &mockBashPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	tool := NewBashTool(perms, dir, &config.Attribution{TrailerStyle: config.TrailerStyleNone}, "test-model", false, tracker)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "s1")

	resp := runTool(t, tool, ctx, BashToolName, BashParams{Description: "rewrite", Command: "echo after > fmt.go"})
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "<read_files_changed>")
	require.Contains(t, resp.Content, "fmt.go")
}

func (staleTracker) ForgetSession(string) {}

func (staleTracker) RecordReadCoverage(context.Context, string, string, string, bool) {}

func (staleTracker) ReadCoverage(context.Context, string, string) (filetracker.Coverage, bool) {
	return filetracker.Coverage{}, false
}
