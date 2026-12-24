package tools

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

const staleReadPrefix = "stale_read: "

const mustReadPrefix = "must_read: "

type staleRead struct {
	changed  bool
	modTime  time.Time
	lastRead time.Time
}

func IsStaleReadError(content string) bool {
	return strings.HasPrefix(content, staleReadPrefix)
}

func IsMustReadError(content string) bool {
	return strings.HasPrefix(content, mustReadPrefix)
}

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

func staleReadRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir string, st staleRead, content string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s changed on disk after your last read (mod time: %s, last read: %s), and the edit no longer matches it exactly, so the edit was NOT applied.",
		staleReadPrefix, path, st.modTime.Format(time.RFC3339), st.lastRead.Format(time.RFC3339),
	)
	return readGuardRejection(ctx, ft, sessionID, path, workingDir, content, lead)
}

func staleReadWriteRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir string, st staleRead, content string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s changed on disk after your last read (mod time: %s, last read: %s); write replaces the whole file and there is no old_string to verify, so the write was NOT applied.",
		staleReadPrefix, path, st.modTime.Format(time.RFC3339), st.lastRead.Format(time.RFC3339),
	)
	return readGuardRejection(ctx, ft, sessionID, path, workingDir, content, lead)
}

func mustReadRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir, content string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s has not been read in this session and the edit does not match its current content exactly, so the edit was NOT applied. Read it with the View tool first: only tools that open the file register a read (view, or a tool that rewrites it, e.g. write/edit/multiedit); grep/bash/LSP output, injected project context and earlier sessions do not count.",
		mustReadPrefix, path,
	)
	return readGuardRejection(ctx, ft, sessionID, path, workingDir, content, lead)
}

func mustReadWriteRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir, content string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s has not been read in this session; write replaces the whole file and there is no old_string to verify, so the write was NOT applied. Read it with the View tool first: only tools that open the file register a read (view, or a tool that rewrites it, e.g. write/edit/multiedit); grep/bash/LSP output, injected project context and earlier sessions do not count.",
		mustReadPrefix, path,
	)
	return readGuardRejection(ctx, ft, sessionID, path, workingDir, content, lead)
}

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

func staleReadAppliedNote(path string, st staleRead) string {
	if !st.changed {
		return ""
	}
	return fmt.Sprintf(
		"\nNote: %s changed on disk after your last read (mod time: %s, last read: %s). Your old_string still matched exactly, so the edit was applied to the current content; re-read any other region you intend to edit.",
		path, st.modTime.Format(time.RFC3339), st.lastRead.Format(time.RFC3339),
	)
}

func unreadAppliedNote(path string, unread bool) string {
	if !unread {
		return ""
	}
	return fmt.Sprintf(
		"\nNote: this session had not read %s; old_string matched its current content exactly once, so the edit was applied. Read the file before relying on anything else in it.",
		path,
	)
}

func exactAnchorStillFits(content, oldString string, replaceAll bool) bool {
	if oldString == "" {
		return false
	}
	if replaceAll {
		return strings.Contains(content, oldString)
	}
	return strings.Count(content, oldString) == 1
}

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

const changedReadCheckLimit = 20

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
