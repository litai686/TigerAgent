package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/admAgent/admAgent/internal/history"
	"github.com/admAgent/admAgent/internal/permission"
	"github.com/admAgent/admAgent/internal/pubsub"
	"github.com/stretchr/testify/require"
)

type mockPermissionService struct {
	*pubsub.Broker[permission.PermissionRequest]
}

func (m *mockPermissionService) Request(ctx context.Context, req permission.CreatePermissionRequest) (bool, error) {
	return true, nil
}

func (m *mockPermissionService) Grant(req permission.PermissionRequest) bool { return true }

func (m *mockPermissionService) Deny(req permission.PermissionRequest) bool { return true }

func (m *mockPermissionService) GrantPersistent(req permission.PermissionRequest) bool {
	return true
}

func (m *mockPermissionService) AutoApproveSession(sessionID string) {}

func (m *mockPermissionService) SetSkipRequests(skip bool) {}

func (m *mockPermissionService) SetPlanMode(plan bool) {}

func (m *mockPermissionService) PlanMode() bool {
	return false
}

func (m *mockPermissionService) SkipRequests() bool {
	return false
}

func (m *mockPermissionService) SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[permission.PermissionNotification] {
	return make(<-chan pubsub.Event[permission.PermissionNotification])
}

type mockHistoryService struct {
	*pubsub.Broker[history.File]
}

func (m *mockHistoryService) Create(ctx context.Context, sessionID, path, content string) (history.File, error) {
	return history.File{Path: path, Content: content}, nil
}

func (m *mockHistoryService) CreateVersion(ctx context.Context, sessionID, path, content string) (history.File, error) {
	return history.File{}, nil
}

func (m *mockHistoryService) GetByPathAndSession(ctx context.Context, path, sessionID string) (history.File, error) {
	return history.File{Path: path, Content: ""}, nil
}

func (m *mockHistoryService) Get(ctx context.Context, id string) (history.File, error) {
	return history.File{}, nil
}

func (m *mockHistoryService) ListBySession(ctx context.Context, sessionID string) ([]history.File, error) {
	return nil, nil
}

func (m *mockHistoryService) ListLatestSessionFiles(ctx context.Context, sessionID string) ([]history.File, error) {
	return nil, nil
}

func (m *mockHistoryService) Delete(ctx context.Context, id string) error {
	return nil
}

func (m *mockHistoryService) DeleteSessionFiles(ctx context.Context, sessionID string) error {
	return nil
}

func TestApplyEditToContentPartialSuccess(t *testing.T) {
	t.Parallel()

	content := "line 1\nline 2\nline 3\n"

	// Test successful edit.
	newContent, _, err := applyEditToContent(content, MultiEditOperation{
		OldString: "line 1",
		NewString: "LINE 1",
	})
	require.NoError(t, err)
	require.Contains(t, newContent, "LINE 1")
	require.Contains(t, newContent, "line 2")

	// Test failed edit (string not found).
	_, _, err = applyEditToContent(content, MultiEditOperation{
		OldString: "line 99",
		NewString: "LINE 99",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

func TestMultiEditSequentialApplication(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")

	// Create test file.
	content := "line 1\nline 2\nline 3\nline 4\n"
	err := os.WriteFile(testFile, []byte(content), 0o644)
	require.NoError(t, err)

	// Manually test the sequential application logic.
	currentContent := content

	// Apply edits sequentially, tracking failures.
	edits := []MultiEditOperation{
		{OldString: "line 1", NewString: "LINE 1"},   // Should succeed
		{OldString: "line 99", NewString: "LINE 99"}, // Should fail - doesn't exist
		{OldString: "line 3", NewString: "LINE 3"},   // Should succeed
		{OldString: "line 2", NewString: "LINE 2"},   // Should succeed - still exists
	}

	var failedEdits []FailedEdit
	successCount := 0

	for i, edit := range edits {
		newContent, _, err := applyEditToContent(currentContent, edit)
		if err != nil {
			failedEdits = append(failedEdits, FailedEdit{
				Index: i + 1,
				Error: err.Error(),
				Edit:  edit,
			})
			continue
		}
		currentContent = newContent
		successCount++
	}

	// Verify results.
	require.Equal(t, 3, successCount, "Expected 3 successful edits")
	require.Len(t, failedEdits, 1, "Expected 1 failed edit")

	// Check failed edit details.
	require.Equal(t, 2, failedEdits[0].Index)
	require.Contains(t, failedEdits[0].Error, "not found")

	// Verify content changes.
	require.Contains(t, currentContent, "LINE 1")
	require.Contains(t, currentContent, "LINE 2")
	require.Contains(t, currentContent, "LINE 3")
	require.Contains(t, currentContent, "line 4") // Original unchanged
	require.NotContains(t, currentContent, "LINE 99")
}

func TestMultiEditAllEditsSucceed(t *testing.T) {
	t.Parallel()

	content := "line 1\nline 2\nline 3\n"

	edits := []MultiEditOperation{
		{OldString: "line 1", NewString: "LINE 1"},
		{OldString: "line 2", NewString: "LINE 2"},
		{OldString: "line 3", NewString: "LINE 3"},
	}

	currentContent := content
	successCount := 0

	for _, edit := range edits {
		newContent, _, err := applyEditToContent(currentContent, edit)
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		currentContent = newContent
		successCount++
	}

	require.Equal(t, 3, successCount)
	require.Contains(t, currentContent, "LINE 1")
	require.Contains(t, currentContent, "LINE 2")
	require.Contains(t, currentContent, "LINE 3")
}

func TestMultiEditAllEditsFail(t *testing.T) {
	t.Parallel()

	content := "line 1\nline 2\n"

	edits := []MultiEditOperation{
		{OldString: "line 99", NewString: "LINE 99"},
		{OldString: "line 100", NewString: "LINE 100"},
	}

	currentContent := content
	var failedEdits []FailedEdit

	for i, edit := range edits {
		newContent, _, err := applyEditToContent(currentContent, edit)
		if err != nil {
			failedEdits = append(failedEdits, FailedEdit{
				Index: i + 1,
				Error: err.Error(),
				Edit:  edit,
			})
			continue
		}
		currentContent = newContent
	}

	require.Len(t, failedEdits, 2)
	require.Equal(t, content, currentContent, "Content should be unchanged")
}

func TestApplyEditToContentViewLineNumbersAutoStripped(t *testing.T) {
	t.Parallel()

	content := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n"

	// Simulate old_string copied from view output with line number prefixes.
	oldStringWithLineNumbers := "     1|package main\n     2|\n     3|import \"fmt\""
	newStringWithLineNumbers := "     1|package main\n     2|\n     3|import \"fmt\"\n     4|import \"os\""

	newContent, _, err := applyEditToContent(content, MultiEditOperation{
		OldString:  oldStringWithLineNumbers,
		NewString:  newStringWithLineNumbers,
		ReplaceAll: false,
	})
	require.NoError(t, err)
	require.Contains(t, newContent, "import \"os\"")
	require.Contains(t, newContent, "import \"fmt\"")
}

func TestApplyEditToContentViewArtifactsStripped(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\n"

	// Simulate old_string copied from view output with <file> tags and line numbers.
	oldStringWithArtifacts := "<file>\n     1|alpha\n     2|beta\n</file>"
	newStringWithArtifacts := "<file>\n     1|alpha\n     2|BETA\n</file>"

	newContent, _, err := applyEditToContent(content, MultiEditOperation{
		OldString:  oldStringWithArtifacts,
		NewString:  newStringWithArtifacts,
		ReplaceAll: false,
	})
	require.NoError(t, err)
	require.Contains(t, newContent, "BETA")
	require.NotContains(t, newContent, "<file>")
}

func TestApplyEditToContentNoStrippingWhenOnlySomeLinesHaveNumbers(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\n"

	// Only some lines have line number prefixes — should NOT strip.
	oldStringMixed := "     1|alpha\nbeta\n"

	_, _, err := applyEditToContent(content, MultiEditOperation{
		OldString:  oldStringMixed,
		NewString:  "ALPHA\nbeta\n",
		ReplaceAll: false,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

func TestApplyEditToContentReplaceAllWithLineNumbers(t *testing.T) {
	t.Parallel()

	content := "foo\nbar\nfoo\nbaz\n"

	// All lines have line number prefixes.
	oldStringWithLineNumbers := "     1|foo\n     2|bar\n     3|foo"
	newStringWithLineNumbers := "     1|FOO\n     2|bar\n     3|FOO"

	newContent, _, err := applyEditToContent(content, MultiEditOperation{
		OldString:  oldStringWithLineNumbers,
		NewString:  newStringWithLineNumbers,
		ReplaceAll: false,
	})
	require.NoError(t, err)
	require.Contains(t, newContent, "FOO\nbar\nFOO")
}

func TestStripViewLineNumbersAllLinesHavePrefix(t *testing.T) {
	t.Parallel()

	input := "     1|alpha\n     2|beta\n     3|gamma"
	result := stripViewLineNumbers(input)
	require.Equal(t, "alpha\nbeta\ngamma", result)
}

func TestStripViewLineNumbersSomeLinesHavePrefix(t *testing.T) {
	t.Parallel()

	input := "     1|alpha\nbeta\n"
	result := stripViewLineNumbers(input)
	require.Equal(t, input, result, "should not strip when only some lines have prefix")
}

func TestStripViewArtifactsRemovesFileTags(t *testing.T) {
	t.Parallel()

	input := "<file>\n     1|alpha\n     2|beta\n</file>\n\n(File has more lines. Use 'offset' parameter to read beyond line 2)"
	result := stripViewArtifacts(input)
	require.Equal(t, "alpha\nbeta\n", result)
}

func TestBuildOldStringNotFoundErrorIncludesContent(t *testing.T) {
	t.Parallel()

	content := "package main\n\nfunc main() {}\n"
	resp := buildOldStringNotFoundError(content)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "old_string not found")
	require.Contains(t, resp.Content, "<actual_file_content>")
	require.Contains(t, resp.Content, "package main")
	require.Contains(t, resp.Content, "func main()")
}

func TestFileContentSnippetShortFile(t *testing.T) {
	t.Parallel()

	content := "short\nfile\n"
	snippet := fileContentSnippet(content)
	require.Equal(t, content, snippet)
}

func TestFileContentSnippetLongFile(t *testing.T) {
	t.Parallel()

	var lines []string
	for i := 0; i < 100; i++ {
		lines = append(lines, "line "+string(rune('A'+i%26)))
	}
	content := joinLines(lines)

	snippet := fileContentSnippet(content)
	require.Contains(t, snippet, "more lines")
	require.Less(t, len(snippet), len(content))
}

func joinLines(lines []string) string {
	result := ""
	for i, line := range lines {
		if i > 0 {
			result += "\n"
		}
		result += line
	}
	return result
}
