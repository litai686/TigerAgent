// Rail 3 archive projection: what a message contributes to the retrieval
// archive when summarization compresses it away.
//
// The original implementation archived msg.Content().Text only, which silently
// dropped the two things a coding session actually needs to be able to recall:
// tool results (they live in ToolResult parts) and tool-call arguments (they
// live in ToolCall.Input). Every tool-role message therefore had an empty text
// and was skipped by the archive loop, so "recall" could only return narration.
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

// archiveName keeps the entry readable when a tool call/results carries no
// name (a provider-specific or malformed part).
func archiveName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "unknown"
	}
	return name
}

// compactOneLine collapses a tool call's JSON input onto one line so the entry
// stays line-oriented (the facts extractor and keyword tokenizer both work
// better on short lines) and a pretty-printed edit payload does not multiply
// the entry size with whitespace.
func compactOneLine(s string) string {
	if s == "" {
		return ""
	}
	return strings.Join(strings.Fields(s), " ")
}
