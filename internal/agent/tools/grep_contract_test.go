package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

func runGrepTool(t *testing.T, tool fantasy.AgentTool, params GrepParams) fantasy.ToolResponse {
	t.Helper()
	input, err := json.Marshal(params)
	require.NoError(t, err)
	resp, err := tool.Run(context.Background(), fantasy.ToolCall{
		ID:    "test-grep",
		Name:  GrepToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	return resp
}

func grepMetadata(t *testing.T, resp fantasy.ToolResponse) GrepResponseMetadata {
	t.Helper()
	var meta GrepResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	return meta
}

func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestGrepToolReportsCompleteness(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		writeTestFile(t, dir, name, "needle\n")
	}

	limit := 2
	tool := NewGrepTool(dir, config.ToolGrep{MaxResults: &limit})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "needle"})

	meta := grepMetadata(t, resp)
	require.True(t, meta.Truncated)
	require.False(t, meta.Exhaustive, "a capped list must not be advertised as complete")
	require.Equal(t, 2, meta.NumberOfMatches)
	require.Equal(t, 2, meta.NumberOfFiles)
	require.Equal(t, grepEngineGoRegex, meta.Engine)
	require.Equal(t, grepSortMTime, meta.Sort)
	require.Contains(t, resp.Content, "NOT an exhaustive list")
}

func TestGrepToolReportsExhaustiveWhenComplete(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "only.txt", "needle\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "needle"})

	meta := grepMetadata(t, resp)
	require.False(t, meta.Truncated)
	require.True(t, meta.Exhaustive)
	require.NotContains(t, resp.Content, "NOT an exhaustive list")
}

func TestGrepToolReturnsEveryMatchPerFileAndLine(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "multi.txt", "alpha alpha\nbeta\nalpha\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "alpha"})

	meta := grepMetadata(t, resp)
	require.Equal(t, 3, meta.NumberOfMatches, "two hits on line 1 and one on line 3 must all be reported")
	require.Equal(t, 1, meta.NumberOfFiles)
	require.Contains(t, resp.Content, "multi.txt (3 matches)")
	require.Contains(t, resp.Content, "L1")
	require.Contains(t, resp.Content, "L3")
}

func TestGrepToolMaxPerFileCapsAndFlags(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "noisy.txt", "hit\nhit\nhit\nhit\nhit\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "hit", MaxPerFile: 2})

	meta := grepMetadata(t, resp)
	require.Equal(t, 2, meta.NumberOfMatches)
	require.False(t, meta.Exhaustive)
	require.Contains(t, resp.Content, "Some files show only the first 2 matches")
}

func TestGrepToolMaxPerFileCountsOccurrences(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "multi.txt", "alpha alpha\nalpha\nalpha\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "alpha", MaxPerFile: 2})

	meta := grepMetadata(t, resp)
	require.Equal(t, 2, meta.NumberOfMatches, "the cap counts occurrences, so a two-hit line fills it")
	require.False(t, meta.Exhaustive)
	require.Contains(t, resp.Content, "Some files show only the first 2 matches")
}

func TestGrepToolContextLines(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "ctx.txt", "one\ntwo\nthree\nfour\nfive\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "three", Context: 1})

	require.Contains(t, resp.Content, "L3:")
	require.Contains(t, resp.Content, "2  two")
	require.Contains(t, resp.Content, "3> three")
	require.Contains(t, resp.Content, "4  four")
}

func TestGrepToolPathsPreviewHidesMatchText(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "secret.txt", "unique-payload-text\n")
	writeTestFile(t, dir, "other.txt", "unique-payload-text\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "unique-payload-text", Preview: "paths"})

	require.Contains(t, resp.Content, "secret.txt (1)")
	require.Contains(t, resp.Content, "other.txt (1)")
	require.NotContains(t, resp.Content, "unique-payload-text (1)")
	require.NotContains(t, resp.Content, "col ")
}

func TestGrepToolFullPreviewKeepsLongLines(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	longLine := strings.Repeat("x", 600) + " needle"
	writeTestFile(t, dir, "long.txt", longLine+"\n")

	tool := NewGrepTool(dir, config.ToolGrep{})

	truncatedPreview := runGrepTool(t, tool, GrepParams{Pattern: "needle"})
	require.Contains(t, truncatedPreview.Content, "...")
	require.NotContains(t, truncatedPreview.Content, longLine)

	fullPreview := runGrepTool(t, tool, GrepParams{Pattern: "needle", Preview: "full"})
	require.Contains(t, fullPreview.Content, longLine)
}

func TestGrepToolSortByPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// Create in reverse order so mtime sorting would disagree with path sort.
	writeTestFile(t, dir, "z.txt", "needle\n")
	writeTestFile(t, dir, "a.txt", "needle\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "needle", Sort: "path"})

	require.Less(t,
		strings.Index(resp.Content, "a.txt"),
		strings.Index(resp.Content, "z.txt"),
		"sort=path must order results by path")
	require.Equal(t, grepSortPath, grepMetadata(t, resp).Sort)
}

func TestGrepToolRejectsInvalidOptions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "a.txt", "needle\n")
	tool := NewGrepTool(dir, config.ToolGrep{})

	require.Contains(t, runGrepTool(t, tool, GrepParams{Pattern: "needle", Sort: "size"}).Content, "invalid sort")
	require.Contains(t, runGrepTool(t, tool, GrepParams{Pattern: "needle", ModifiedAfter: "yesterday-ish"}).Content, "invalid modified_after")
	require.Contains(t, runGrepTool(t, tool, GrepParams{Pattern: "needle", FileTypes: []string{"cobol"}}).Content, "unknown file_types")
}

// TestGrepToolFallsBackOnUnknownPreview locks the fix for previews borrowed from
// other grep tools ("content"): a presentation-only flag must never fail the
// whole search or feed the consecutive-failure breaker.
func TestGrepToolFallsBackOnUnknownPreview(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "a.txt", "needle\n")
	tool := NewGrepTool(dir, config.ToolGrep{})

	for _, preview := range []string{"content", "chunks"} {
		resp := runGrepTool(t, tool, GrepParams{Pattern: "needle", Preview: preview})
		require.False(t, resp.IsError, "preview %q must fall back instead of failing", preview)
		require.Contains(t, resp.Content, "needle")
		require.Contains(t, resp.Content, fmt.Sprintf("preview %q mapped to %q", preview, grepPreviewLines))
	}

	aliased := runGrepTool(t, tool, GrepParams{Pattern: "needle", Preview: "files_with_matches"})
	require.False(t, aliased.IsError)
	require.Contains(t, aliased.Content, "a.txt")
	require.NotContains(t, aliased.Content, "needle", "paths alias must render paths only")
}

func TestGrepToolClampsContext(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	var lines strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&lines, "line%02d\n", i)
	}
	writeTestFile(t, dir, "ctx.txt", lines.String())

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "line15", Context: 20})

	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "context 20 clamped to 10")
	require.Contains(t, resp.Content, "15> line15")
	require.Contains(t, resp.Content, "5  line05", "the clamp keeps exactly ten context lines")
	require.NotContains(t, resp.Content, "4  line04", "a requested 20 must not widen the window")

	paths := runGrepTool(t, tool, GrepParams{Pattern: "line15", Context: 20, Preview: "paths"})
	require.NotContains(t, paths.Content, "clamped", "paths preview renders no context, so it needs no note")
}

func TestGrepToolContextSchemaBounds(t *testing.T) {
	t.Parallel()

	tool := NewGrepTool(t.TempDir(), config.ToolGrep{})
	contextParam, ok := tool.Info().Parameters["context"].(map[string]any)
	require.True(t, ok, "context must be advertised as a schema property")
	require.Equal(t, float64(0), contextParam["minimum"])
	require.Equal(t, float64(10), contextParam["maximum"])
}

// TestGrepToolAdvertisesEnums keeps the allowed values machine-readable in the
// wire schema: with only prose descriptions, models guess values like
// preview="content" and burn a step.
func TestGrepToolAdvertisesEnums(t *testing.T) {
	t.Parallel()

	tool := NewGrepTool(t.TempDir(), config.ToolGrep{})
	info := tool.Info()

	preview, ok := info.Parameters["preview"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{grepPreviewLines, grepPreviewPaths, grepPreviewFull}, preview["enum"])

	sortParam, ok := info.Parameters["sort"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{grepSortMTime, grepSortPath}, sortParam["enum"])
}

func TestGrepToolFileTypesWithoutRipgrep(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "main.go", "needle\n")
	writeTestFile(t, dir, "notes.txt", "needle\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "needle", FileTypes: []string{"go"}})

	meta := grepMetadata(t, resp)
	require.Equal(t, 1, meta.NumberOfMatches)
	require.Contains(t, resp.Content, "main.go")
	require.NotContains(t, resp.Content, "notes.txt")
}

func TestGrepToolModifiedAfterFiltersOldFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	oldPath := writeTestFile(t, dir, "old.txt", "needle\n")
	writeTestFile(t, dir, "new.txt", "needle\n")

	old := time.Now().Add(-72 * time.Hour)
	require.NoError(t, os.Chtimes(oldPath, old, old))

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "needle", ModifiedAfter: "24h"})

	require.Contains(t, resp.Content, "new.txt")
	require.NotContains(t, resp.Content, "old.txt")
}

func TestParseModifiedAfter(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		raw     string
		wantErr bool
		wantAgo time.Duration
	}{
		{name: "empty", raw: ""},
		{name: "hours", raw: "24h", wantAgo: 24 * time.Hour},
		{name: "days", raw: "7d", wantAgo: 7 * 24 * time.Hour},
		{name: "weeks", raw: "2w", wantAgo: 14 * 24 * time.Hour},
		{name: "date", raw: "2024-01-02"},
		{name: "invalid", raw: "soon", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseModifiedAfter(tc.raw)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.raw == "" {
				require.True(t, got.IsZero())
				return
			}
			if tc.wantAgo > 0 {
				require.WithinDuration(t, time.Now().Add(-tc.wantAgo), got, time.Minute)
			}
		})
	}
}

func TestSearchFilesWithOptionsDoesNotWalkAfterCancellation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "a.txt", "needle\n")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := searchFilesWithOptions(ctx, "needle", dir, grepOptions{}.normalized(), 100)
	require.NoError(t, err)
	require.True(t, result.timedOut, "a cancelled search must be flagged instead of restarting on the slow fallback")
	require.Empty(t, result.matches)
}

func TestGlobToolReportsEngineAndSort(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "a.txt", "x")
	writeTestFile(t, dir, "b.go", "x")

	tool := NewGlobTool(dir, config.ToolGlob{})
	input, err := json.Marshal(GlobParams{Pattern: "*.txt"})
	require.NoError(t, err)
	resp, err := tool.Run(context.Background(), fantasy.ToolCall{ID: "test-glob", Name: GlobToolName, Input: string(input)})
	require.NoError(t, err)

	var meta GlobResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Equal(t, globEngineDoublestar, meta.Engine)
	require.Equal(t, globSortPath, meta.Sort)
	require.Equal(t, 1, meta.NumberOfFiles)
	require.Contains(t, resp.Content, "sort: path")

	badInput, err := json.Marshal(GlobParams{Pattern: "*.txt", Sort: "size"})
	require.NoError(t, err)
	badResp, err := tool.Run(context.Background(), fantasy.ToolCall{ID: "test-glob-bad", Name: GlobToolName, Input: string(badInput)})
	require.NoError(t, err)
	require.Contains(t, badResp.Content, "invalid sort")
}

func TestGrepToolReportsEachMatchingLineOnce(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "multi.txt", "alpha alpha\n")

	tool := NewGrepTool(dir, config.ToolGrep{})
	resp := runGrepTool(t, tool, GrepParams{Pattern: "alpha"})

	require.Equal(t, 2, grepMetadata(t, resp).NumberOfMatches)
	require.Equal(t, 1, strings.Count(resp.Content, "alpha alpha"), "a line with two hits must be printed once")
}

func TestAttachGrepContextIgnoresStaleLineNumbers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := writeTestFile(t, dir, "shrink.txt", "one\ntwo\n")

	matches := []grepMatch{{path: path, lineNum: 50, lineText: "gone"}}
	require.NotPanics(t, func() { attachGrepContext(matches, 2) }, "a line number past the end must not panic")
	require.Empty(t, matches[0].contextBefore)
	require.Empty(t, matches[0].contextAfter)
}

func TestGrepPathSkippedKeepsExplicitRoot(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "build")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))

	require.False(t, grepPathSkipped(root, filepath.Join(root, "sub", "a.go")), "an explicitly requested build directory must stay searchable")
	require.True(t, grepPathSkipped(root, filepath.Join(root, "build", "a.go")), "a nested build directory stays invisible")
}

func TestGlobToolPathSortIgnoresMtimeOrder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, dir, "z.txt", "x")
	time.Sleep(10 * time.Millisecond)
	writeTestFile(t, dir, "a.txt", "x")

	tool := NewGlobTool(dir, config.ToolGlob{})
	input, err := json.Marshal(GlobParams{Pattern: "*.txt"})
	require.NoError(t, err)
	resp, err := tool.Run(context.Background(), fantasy.ToolCall{ID: "test-glob-sort", Name: GlobToolName, Input: string(input)})
	require.NoError(t, err)

	require.Less(t, strings.Index(resp.Content, "a.txt"), strings.Index(resp.Content, "z.txt"),
		"sort=path must not leak the walker's newest-first order")
}
