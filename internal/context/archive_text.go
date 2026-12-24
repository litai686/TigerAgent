package context

import (
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/tokencount"
)

// maxArchiveEntryTokens bounds one archived entry. Rail 3 is a searchable
// excerpt, not the transcript of record — the full message stays in tigerAgent.db
// — so a single 100k-token dump must not bloat rail3.db or every recall result.
const maxArchiveEntryTokens = 4000

// archiveToolCallArgTokens bounds one tool call's arguments inside an entry.
// The arguments carry the file path / command / edit target, which is the part
// recall needs; a giant edit payload is cut rather than stored whole.
const archiveToolCallArgTokens = 1200

// archiveTruncatedMarker closes an entry whose text exceeded the per-entry cap.
const archiveTruncatedMarker = "\n… [archived entry truncated; the full message remains in the session transcript] …"

// ArchiveText renders the searchable Rail 3 text of a message: its visible
// text plus a textual projection of tool calls and tool results. Summary
// messages are handled by the caller (their anchor/fact blocks are stripped and
// re-rendered separately), so this returns "" for them.
func ArchiveText(m message.Message) string {
	if m.IsSummaryMessage {
		return ""
	}
	var sb strings.Builder
	switch m.Role {
	case message.Tool:
		for _, tr := range m.ToolResults() {
			sb.WriteString("[tool result ")
			sb.WriteString(archiveName(tr.Name))
			if tr.IsError {
				sb.WriteString(" (error)")
			}
			sb.WriteString("]\n")
			if content := strings.TrimSpace(tr.Content); content != "" {
				sb.WriteString(content)
				sb.WriteString("\n")
			}
			if tr.Data != "" {
				sb.WriteString("[binary attachment omitted from the archive]\n")
			}
		}
	case message.Assistant:
		if text := strings.TrimSpace(m.Content().Text); text != "" {
			sb.WriteString(text)
			sb.WriteString("\n")
		}
		for _, tc := range m.ToolCalls() {
			sb.WriteString("[tool call ")
			sb.WriteString(archiveName(tc.Name))
			sb.WriteString("] ")
			sb.WriteString(tokencount.Truncate(compactOneLine(tc.Input), archiveToolCallArgTokens))
			sb.WriteString("\n")
		}
	default:
		sb.WriteString(m.Content().Text)
	}
	out := strings.TrimSpace(sb.String())
	if out == "" {
		return ""
	}
	if approxTokens(out) <= maxArchiveEntryTokens {
		return out
	}
	return tokencount.Truncate(out, maxArchiveEntryTokens) + archiveTruncatedMarker
}

func archiveName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "unknown"
	}
	return name
}

func compactOneLine(s string) string {
	if s == "" {
		return ""
	}
	return strings.Join(strings.Fields(s), " ")
}
