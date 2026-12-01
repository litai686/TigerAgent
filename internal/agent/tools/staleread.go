package tools

// The "read before write" guard shared by edit, multiedit and write.
//
// It used to reject any file whose mtime was newer than the session's last
// tracked read. Writers that bypass the edit tools (gofmt -w launched through
// bash, an IDE save, a script) bump that mtime without the model doing
// anything wrong, so a perfectly applicable edit was refused, and recovering
// cost two extra steps (view, then retry). Every refusal also counted as a
// tool failure, so five of them ended the turn.
//
// The guard now runs on the content the tools read anyway, and treats the
// session's read record and the file's mtime as what they are — proxies:
//
//   - The file was never read in this session, or it changed after the read,
//     but the edit still matches exactly once: apply it, and tell the model
//     what it skipped. Matching stays exact (no whitespace-tolerant or fuzzy
//     fallback), so nothing is rewritten that the model did not name verbatim.
//   - The anchor no longer matches: reject with the current content spliced
//     in, so one retry can be correct instead of view followed by a guess.
//     Both rejections quote the current content — a session that never read
//     the file can recover from the rejection itself, without a view call.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/filetracker"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// staleReadPrefix marks a write rejected because the file changed on disk
// after the session's last tracked read. It is a stable classifier key: the
// agent loop keeps these out of the "flaky tool" failure breaker, and clients
// can label them as "re-read needed" instead of a generic error. Keep the text
// verbatim when rewording the message.
const staleReadPrefix = "stale_read: "

// mustReadPrefix marks a write rejected because the session never read the
// file and the edit could not be verified against its current content. Unlike
// a stale read this points at the model's own output (an anchor that does not
// exist), so it is counted like any other bad edit.
const mustReadPrefix = "must_read: "

// staleRead is the outcome of comparing a file's on-disk modification time
// with the session's last tracked read. The zero value means "unchanged".
type staleRead struct {
	changed  bool
	modTime  time.Time
	lastRead time.Time
}

// IsStaleReadError reports whether a tool result was produced by
// staleReadRejection.
func IsStaleReadError(content string) bool {
	return strings.HasPrefix(content, staleReadPrefix)
}

// IsMustReadError reports whether a tool result was produced by
// mustReadRejection.
func IsMustReadError(content string) bool {
	return strings.HasPrefix(content, mustReadPrefix)
}

// detectStaleRead reports whether fileInfo is newer than lastRead. Both sides
// are truncated to whole seconds because that is the precision read_files
// stores (read_at is a Unix timestamp); sub-second differences cannot be told
// apart and are treated as unchanged, exactly as before.
func detectStaleRead(fileInfo os.FileInfo, lastRead time.Time) staleRead {
	if fileInfo == nil || lastRead.IsZero() {
		return staleRead{}
	}
	modTime := fileInfo.ModTime().Truncate(time.Second)
	if !modTime.After(lastRead) {
		return staleRead{}
	}
	return staleRead{changed: true, modTime: modTime, lastRead: lastRead}
}

// staleReadRejection refuses an edit whose target moved on since the read.
func staleReadRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir string, st staleRead, content string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s changed on disk after your last read (mod time: %s, last read: %s), and the edit no longer matches it exactly, so the edit was NOT applied.",
		staleReadPrefix, path, st.modTime.Format(time.RFC3339), st.lastRead.Format(time.RFC3339),
	)
	return readGuardRejection(ctx, ft, sessionID, path, workingDir, content, lead)
}

// staleReadWriteRejection is the write variant: write replaces the whole file
// and has no anchor to re-verify, so a file that moved on since the read is
// refused until the model has seen the current bytes.
func staleReadWriteRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir string, st staleRead, content string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s changed on disk after your last read (mod time: %s, last read: %s); write replaces the whole file and there is no old_string to verify, so the write was NOT applied.",
		staleReadPrefix, path, st.modTime.Format(time.RFC3339), st.lastRead.Format(time.RFC3339),
	)
	return readGuardRejection(ctx, ft, sessionID, path, workingDir, content, lead)
}

// mustReadRejection refuses an edit whose target this session never read and
// whose anchor no longer matches. The wording keeps the "read it first"
// guidance that makes the error self-explanatory.
func mustReadRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir, content string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s has not been read in this session and the edit does not match its current content exactly, so the edit was NOT applied. Read it with the View tool first: only tools that open the file register a read (view, or a tool that rewrites it, e.g. write/edit/multiedit); grep/bash/LSP output, injected project context and earlier sessions do not count.",
		mustReadPrefix, path,
	)
	return readGuardRejection(ctx, ft, sessionID, path, workingDir, content, lead)
}

// mustReadWriteRejection is the write variant: there is no anchor, so an
// unread file cannot be verified at all and the whole-file overwrite is
// refused. The current content is handed back (and recorded as read when the
// whole file fits), so the retry lands without a separate view.
func mustReadWriteRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir, content string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s has not been read in this session; write replaces the whole file and there is no old_string to verify, so the write was NOT applied. Read it with the View tool first: only tools that open the file register a read (view, or a tool that rewrites it, e.g. write/edit/multiedit); grep/bash/LSP output, injected project context and earlier sessions do not count.",
		mustReadPrefix, path,
	)
	return readGuardRejection(ctx, ft, sessionID, path, workingDir, content, lead)
}

// readGuardRejection builds the shared body of both refusals. Inside the
// working directory the current content is spliced in, so one retry can be
// correct; handing it back also counts as a read (that is exactly what the
// guard asks for), so the retry is not rejected by this same check again.
// Outside the working directory the bytes are withheld: edit/multiedit/write
// run this guard before their own permission request, while view is the tool
// that asks for it, so quoting the file here would disclose a read the user
// never approved. Larger files are only partially quoted either way, so they
// still require a view.
func readGuardRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir, content, lead string) fantasy.ToolResponse {
	include := content != "" && mayQuoteContent(path, workingDir)

	var body string
	if !include {
		body = "\n\nRead the file with the View tool, then retry."
		return fantasy.NewTextErrorResponse(lead + body)
	}

	snippet := fileContentSnippet(content)
	if snippet == content {
		if ft != nil && sessionID != "" {
			ft.RecordRead(ctx, sessionID, path)
		}
		body = fmt.Sprintf("\n\n<actual_file_content>\n%s\n</actual_file_content>\n\nThis is the complete current file: no separate view is needed — retry the same call against it.", snippet)
	} else {
		body = fmt.Sprintf("\n\n<actual_file_content>\n%s\n</actual_file_content>\n\nThe file is larger than this snippet: call view on it, then retry.", snippet)
	}

	return fantasy.NewTextErrorResponse(lead + body)
}

// mayQuoteContent reports whether path lies inside workingDir, using the same
// boundary view uses before it asks for permission (symlinks resolved, ".."
// excluded). Only then may a refusal quote the file's bytes.
func mayQuoteContent(path, workingDir string) bool {
	if workingDir == "" || workingDir == "." {
		return false
	}
	absWorkingDir, err := filepath.Abs(workingDir)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(resolveForContainment(absWorkingDir), resolveForContainment(absPath))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// staleReadAppliedNote tells the model its edit was applied against content
// that changed after its last read, so anything else it assumed about the file
// may be stale too. Returns "" when the file had not moved on.
func staleReadAppliedNote(path string, st staleRead) string {
	if !st.changed {
		return ""
	}
	return fmt.Sprintf(
		"\nNote: %s changed on disk after your last read (mod time: %s, last read: %s). Your old_string still matched exactly, so the edit was applied to the current content; re-read any other region you intend to edit.",
		path, st.modTime.Format(time.RFC3339), st.lastRead.Format(time.RFC3339),
	)
}

// unreadAppliedNote tells the model that its edit was applied to a file this
// session had not read: the anchor matched, but anything else it assumes
// about the file is unverified.
func unreadAppliedNote(path string, unread bool) string {
	if !unread {
		return ""
	}
	return fmt.Sprintf(
		"\nNote: this session had not read %s; old_string matched its current content exactly once, so the edit was applied. Read the file before relying on anything else in it.",
		path,
	)
}

// exactAnchorStillFits reports whether oldString still identifies exactly the
// text the model meant. Only exact matches count: applying to "close enough"
// text in a file that moved under the model would rewrite a region it never
// saw, which is what the guard exists to prevent.
func exactAnchorStillFits(content, oldString string, replaceAll bool) bool {
	if oldString == "" {
		return false
	}
	if replaceAll {
		return strings.Contains(content, oldString)
	}
	return strings.Count(content, oldString) == 1
}

// exactAnchorsStillFit is the multiedit variant: the whole batch must still
// apply exactly, one edit after the other, to the current content. Anything
// less is reported as a rejection rather than applied partially, because the
// model asked for the batch as one unit.
func exactAnchorsStillFit(content string, edits []MultiEditOperation) bool {
	current := content
	for _, e := range edits {
		if e.OldString == "" || e.OldString == e.NewString {
			return false
		}
		if !exactAnchorStillFits(current, e.OldString, e.ReplaceAll) {
			return false
		}
		if e.ReplaceAll {
			current = strings.ReplaceAll(current, e.OldString, e.NewString)
			continue
		}
		current = strings.Replace(current, e.OldString, e.NewString, 1)
	}
	return true
}

// changedReadCheckLimit bounds how many recently read files a bash call
// re-stats. The list is ordered by read time (newest first), so the cap keeps
// long sessions cheap.
const changedReadCheckLimit = 20

// changedReadFiles lists files the session read whose mtime advanced after the
// read. This is how a write that bypasses the edit tools shows up (gofmt -w,
// sed -i, git checkout run through bash), and the edit tools will reject those
// files until they are read again.
func changedReadFiles(ctx context.Context, ft filetracker.Service, sessionID string) []string {
	if ft == nil || sessionID == "" {
		return nil
	}
	paths, err := ft.ListReadFiles(ctx, sessionID)
	if err != nil {
		return nil
	}
	var changed []string
	for i, path := range paths {
		if i >= changedReadCheckLimit {
			break
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			continue
		}
		lastRead := ft.LastReadTime(ctx, sessionID, path)
		if detectStaleRead(info, lastRead).changed {
			changed = append(changed, path)
		}
	}
	return changed
}

// changedReadFilesNote is appended to a bash result: it flags files the model
// believes it knows that a command just rewrote, at the step where it happened
// instead of at the next edit.
func changedReadFilesNote(ctx context.Context, ft filetracker.Service, sessionID string) string {
	changed := changedReadFiles(ctx, ft, sessionID)
	if len(changed) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n<read_files_changed>\n")
	b.WriteString("These files you read were modified after that read (typically by a formatter or script). Read them again before editing; edit/multiedit/write reject a stale edit.\n")
	for _, path := range changed {
		fmt.Fprintf(&b, "- %s\n", path)
	}
	b.WriteString("</read_files_changed>")
	return b.String()
}
