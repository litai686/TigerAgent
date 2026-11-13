package context

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

func TestArchiveTextIncludesToolResults(t *testing.T) {
	m := message.Message{
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: "c1", Name: "bash", Content: "go test ./...\nok  pkg"},
		},
	}
	got := ArchiveText(m)
	require.Contains(t, got, "[tool result bash]")
	require.Contains(t, got, "go test ./...")
}

func TestArchiveTextMarksToolErrors(t *testing.T) {
	m := message.Message{
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: "c1", Name: "bash", Content: "exit status 1", IsError: true},
		},
	}
	require.Contains(t, ArchiveText(m), "[tool result bash (error)]")
}

func TestArchiveTextIncludesToolCallArguments(t *testing.T) {
	m := message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: "editing the file"},
			message.ToolCall{ID: "c1", Name: "edit", Input: "{\n  \"file_path\": \"src/a.go\"\n}"},
		},
	}
	got := ArchiveText(m)
	require.Contains(t, got, "editing the file")
	require.Contains(t, got, "[tool call edit]")
	require.Contains(t, got, `"file_path": "src/a.go"`)
}

func TestArchiveTextCapsEntry(t *testing.T) {
	big := strings.Repeat("x", (maxArchiveEntryTokens*4)*2)
	m := message.Message{
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: "c1", Name: "bash", Content: big},
		},
	}
	got := ArchiveText(m)
	require.Contains(t, got, "[archived entry truncated")
	require.LessOrEqual(t, approxTokens(got), int64(maxArchiveEntryTokens+40))
}

func TestArchiveTextSkipsSummaryMessages(t *testing.T) {
	m := message.Message{
		Role:             message.Assistant,
		IsSummaryMessage: true,
		Parts:            []message.ContentPart{message.TextContent{Text: "summary prose"}},
	}
	require.Empty(t, ArchiveText(m))
}

// TestCompactArchivesToolMessages pins the gap ArchiveText closes: a tool
// result must be recallable after compaction, not silently dropped because the
// message carries no TextContent.
func TestCompactArchivesToolMessages(t *testing.T) {
	m := NewManager()
	m.CompactWithBudget("s", []message.Message{
		textMsg("u0", message.User, "start the task"),
		{
			ID:   "t1",
			Role: message.Tool,
			Parts: []message.ContentPart{
				message.ToolResult{ToolCallID: "c1", Name: "view", Content: "package main\nfunc main() {}"},
			},
		},
	}, 0, map[string]int{"u0": 0, "t1": 1})

	got := m.RecallByIndex("s", []int{1}, 0, 0)
	require.Len(t, got.Entries, 1)
	require.Contains(t, got.Entries[0].Text, "package main")
	require.Contains(t, got.Entries[0].Text, "[tool result view]")
}

// TestArchiveOriginalIsQueryableButNotAddressable verifies the outlier path's
// archive entry: it must be findable by query and must not invent a #N.
func TestArchiveOriginalIsQueryableButNotAddressable(t *testing.T) {
	m := NewManager()
	m.ArchiveOriginal("s", "m1", "the original oversized grep output about frobnicate")

	got := m.Recall("s", "frobnicate", 3)
	require.NotEmpty(t, got)

	byTurn := m.RecallByIndex("s", []int{0, -1}, 0, 0)
	require.Empty(t, byTurn.Entries)
}
