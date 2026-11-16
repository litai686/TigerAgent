package tools

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/admAgent/admAgent/internal/diff"
	"github.com/admAgent/admAgent/internal/filepathext"
	"github.com/admAgent/admAgent/internal/filetracker"
	"github.com/admAgent/admAgent/internal/fsext"
	"github.com/admAgent/admAgent/internal/history"
	fantasy "github.com/admAgent/admAgent/internal/llm/agent"

	"github.com/admAgent/admAgent/internal/lsp"
	"github.com/admAgent/admAgent/internal/permission"
)

type EditParams struct {
	FilePath   string `json:"file_path" description:"The absolute path to the file to modify"`
	OldString  string `json:"old_string" description:"The exact text to replace. Must match the file verbatim (including indentation) and appear EXACTLY ONCE — include several surrounding lines of context so it is unique, otherwise the edit is rejected as ambiguous."`
	NewString  string `json:"new_string" description:"The text to replace it with"`
	ReplaceAll bool   `json:"replace_all,omitempty" description:"Set true only to replace every occurrence of an identical old_string (default false)"`
}

type EditPermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

type EditResponseMetadata struct {
	Additions  int    `json:"additions"`
	Removals   int    `json:"removals"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

const EditToolName = "edit"

var oldStringMultipleMatchesErr = fantasy.NewTextErrorResponse("old_string appears multiple times in the file. Please provide more context to ensure a unique match, or set replace_all to true")

//go:embed edit.md
var editDescription string

type editContext struct {
	ctx         context.Context
	permissions permission.Service
	files       history.Service
	filetracker filetracker.Service
	workingDir  string
}

func NewEditTool(
	lspManager *lsp.Manager,
	permissions permission.Service,
	files history.Service,
	filetracker filetracker.Service,
	workingDir string,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		EditToolName,
		editDescription,
		func(ctx context.Context, params EditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			params.FilePath = filepathext.SmartJoin(workingDir, params.FilePath)
			// Serialize the read-check-write sequence against other sessions
			// writing the same file (parallel sessions / sub-agents): the mtime
			// guard below is only meaningful if no sibling session can write
			// between our check and our write. See filelock.go.
			unlockFileWrite := lockFileWrite(params.FilePath)
			defer unlockFileWrite()

			var response fantasy.ToolResponse
			var err error

			editCtx := editContext{ctx, permissions, files, filetracker, workingDir}
			// Captured before this session's own write replaces the tracker mark
			// (see filetracker.RecordWrite below): soft heads-up when a sibling
			// session in the same working directory just wrote this file.
			sessionID := GetSessionFromContext(ctx)
			parallelNote := parallelWriteNote(filetracker, sessionID, params.FilePath)

			if params.OldString == "" {
				response, err = createNewFile(editCtx, params.FilePath, params.NewString, call)
			} else if params.NewString == "" {
				response, err = deleteContent(editCtx, params.FilePath, params.OldString, params.ReplaceAll, call)
			} else {
				response, err = replaceContent(editCtx, params.FilePath, params.OldString, params.NewString, params.ReplaceAll, call)
			}

			if err != nil {
				return response, err
			}
			if response.IsError {
				// Return early if there was an error during content replacement
				// This prevents unnecessary LSP diagnostics processing
				return response, nil
			}

			filetracker.RecordWrite(sessionID, params.FilePath)

			notifyLSPs(ctx, lspManager, params.FilePath)

			text := fmt.Sprintf("<result>\n%s\n</result>\n", response.Content)
			text += getDiagnostics(params.FilePath, lspManager)
			text += parallelNote
			response.Content = text
			return response, nil
		},
	)
}

func createNewFile(edit editContext, filePath, content string, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	fileInfo, err := os.Stat(filePath)
	if err == nil {
		if fileInfo.IsDir() {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", filePath)), nil
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf("file already exists: %s", filePath)), nil
	} else if !os.IsNotExist(err) {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to access file: %w", err)
	}

	dir := filepath.Dir(filePath)
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to create parent directories: %w", err)
	}

	sessionID := GetSessionFromContext(edit.ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for creating a new file")
	}

	_, additions, removals := diff.GenerateDiff(
		"",
		content,
		strings.TrimPrefix(filePath, edit.workingDir),
	)
	p, err := edit.permissions.Request(
		edit.ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(filePath, edit.workingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Create file %s", filePath),
			Params: EditPermissionsParams{
				FilePath:   filePath,
				OldContent: "",
				NewContent: content,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: "",
			NewContent: content,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	err = os.WriteFile(filePath, []byte(content), 0o644)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
	}

	// File can't be in the history so we create a new file history
	_, err = edit.files.Create(edit.ctx, sessionID, filePath, "")
	if err != nil {
		// Log error but don't fail the operation
		return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
	}

	// Add the new content to the file history
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, content)
	if err != nil {
		// Log error but don't fail the operation
		slog.Error("Error creating file history version", "error", err)
	}

	edit.filetracker.RecordRead(edit.ctx, sessionID, filePath)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse("File created: "+filePath),
		EditResponseMetadata{
			OldContent: "",
			NewContent: content,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}

func deleteContent(edit editContext, filePath, oldString string, replaceAll bool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("file not found: %s", filePath)), nil
		}
		return fantasy.ToolResponse{}, fmt.Errorf("failed to access file: %w", err)
	}

	if fileInfo.IsDir() {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", filePath)), nil
	}

	sessionID := GetSessionFromContext(edit.ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for deleting content")
	}

	lastRead := edit.filetracker.LastReadTime(edit.ctx, sessionID, filePath)

	content, err := os.ReadFile(filePath)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to read file: %w", err)
	}

	oldContent, isCrlf := fsext.ToUnixLineEndings(string(content))

	// The read record and the mtime are proxies; the edit's real precondition
	// is that old_string identifies exactly the text to replace in the current
	// content. Verify that and apply even when the file was never read in this
	// session or moved on since the read, instead of spending a step on view
	// first. See staleread.go.
	unread := lastRead.IsZero()
	stale := detectStaleRead(fileInfo, lastRead)
	if !exactAnchorStillFits(oldContent, oldString, replaceAll) {
		switch {
		case stale.changed:
			return staleReadRejection(edit.ctx, edit.filetracker, sessionID, filePath, edit.workingDir, stale, oldContent), nil
		case unread:
			return mustReadRejection(edit.ctx, edit.filetracker, sessionID, filePath, edit.workingDir, oldContent), nil
		}
	}

	// Resolve the substring to replace. Tries progressively looser strategies
	// (exact → view-artifact strip → whitespace-tolerant → fuzzy) so that small
	// indentation/whitespace drift or a few character typos from weaker local
	// models still match instead of failing outright.
	matchOld, _, _, status := matchOldString(oldContent, oldString, "", replaceAll)
	switch status {
	case matchAmbiguous:
		return buildOldStringAmbiguousError(oldContent, oldString), nil
	case matchNotFound:
		return buildOldStringNotFoundError(oldContent), nil
	}

	var newContent string
	if replaceAll {
		newContent = strings.ReplaceAll(oldContent, matchOld, "")
	} else {
		index := strings.Index(oldContent, matchOld)
		newContent = oldContent[:index] + oldContent[index+len(matchOld):]
	}

	_, additions, removals := diff.GenerateDiff(
		oldContent,
		newContent,
		strings.TrimPrefix(filePath, edit.workingDir),
	)

	p, err := edit.permissions.Request(
		edit.ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(filePath, edit.workingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Delete content from file %s", filePath),
			Params: EditPermissionsParams{
				FilePath:   filePath,
				OldContent: oldContent,
				NewContent: newContent,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	if isCrlf {
		newContent, _ = fsext.ToWindowsLineEndings(newContent)
	}

	err = os.WriteFile(filePath, []byte(newContent), 0o644)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
	}

	// Check if file exists in history
	file, err := edit.files.GetByPathAndSession(edit.ctx, filePath, sessionID)
	if err != nil {
		_, err = edit.files.Create(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			// Log error but don't fail the operation
			return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
		}
	}
	if file.Content != oldContent {
		// User manually changed the content; store an intermediate version
		_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			slog.Error("Error creating file history version", "error", err)
		}
	}
	// Store the new version
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, newContent)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	edit.filetracker.RecordRead(edit.ctx, sessionID, filePath)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse("Content deleted from file: "+filePath+staleReadAppliedNote(filePath, stale)+unreadAppliedNote(filePath, unread)),
		EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}

func replaceContent(edit editContext, filePath, oldString, newString string, replaceAll bool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("file not found: %s", filePath)), nil
		}
		return fantasy.ToolResponse{}, fmt.Errorf("failed to access file: %w", err)
	}

	if fileInfo.IsDir() {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", filePath)), nil
	}

	sessionID := GetSessionFromContext(edit.ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for edit a file")
	}

	lastRead := edit.filetracker.LastReadTime(edit.ctx, sessionID, filePath)

	content, err := os.ReadFile(filePath)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to read file: %w", err)
	}

	oldContent, isCrlf := fsext.ToUnixLineEndings(string(content))

	// The read record and the mtime are proxies; the edit's real precondition
	// is that old_string identifies exactly the text to replace in the current
	// content. Verify that and apply even when the file was never read in this
	// session or moved on since the read, instead of spending a step on view
	// first. See staleread.go.
	unread := lastRead.IsZero()
	stale := detectStaleRead(fileInfo, lastRead)
	if !exactAnchorStillFits(oldContent, oldString, replaceAll) {
		switch {
		case stale.changed:
			return staleReadRejection(edit.ctx, edit.filetracker, sessionID, filePath, edit.workingDir, stale, oldContent), nil
		case unread:
			return mustReadRejection(edit.ctx, edit.filetracker, sessionID, filePath, edit.workingDir, oldContent), nil
		}
	}

	// Resolve the substring to replace. Tries progressively looser strategies
	// (exact → view-artifact strip → whitespace-tolerant → fuzzy) so that small
	// indentation/whitespace drift or a few character typos from weaker local
	// models still match instead of failing outright.
	matchOld, matchNew, tolerant, status := matchOldString(oldContent, oldString, newString, replaceAll)
	switch status {
	case matchAmbiguous:
		return buildOldStringAmbiguousError(oldContent, oldString), nil
	case matchNotFound:
		return buildOldStringNotFoundError(oldContent), nil
	}

	var newContent string
	if replaceAll {
		newContent = strings.ReplaceAll(oldContent, matchOld, matchNew)
	} else {
		index := strings.Index(oldContent, matchOld)
		newContent = oldContent[:index] + matchNew + oldContent[index+len(matchOld):]
	}

	if oldContent == newContent {
		return fantasy.NewTextErrorResponse("new content is the same as old content. No changes made."), nil
	}
	_, additions, removals := diff.GenerateDiff(
		oldContent,
		newContent,
		strings.TrimPrefix(filePath, edit.workingDir),
	)

	p, err := edit.permissions.Request(
		edit.ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(filePath, edit.workingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Replace content in file %s", filePath),
			Params: EditPermissionsParams{
				FilePath:   filePath,
				OldContent: oldContent,
				NewContent: newContent,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	if isCrlf {
		newContent, _ = fsext.ToWindowsLineEndings(newContent)
	}

	err = os.WriteFile(filePath, []byte(newContent), 0o644)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
	}

	// Check if file exists in history
	file, err := edit.files.GetByPathAndSession(edit.ctx, filePath, sessionID)
	if err != nil {
		_, err = edit.files.Create(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			// Log error but don't fail the operation
			return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
		}
	}
	if file.Content != oldContent {
		// User manually changed the content; store an intermediate version
		_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			slog.Debug("Error creating file history version", "error", err)
		}
	}
	// Store the new version
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, newContent)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	edit.filetracker.RecordRead(edit.ctx, sessionID, filePath)

	message := withTolerantNote("Content replaced in file: "+filePath, tolerant)
	message += staleReadAppliedNote(filePath, stale)
	message += unreadAppliedNote(filePath, unread)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(message),
		EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}

// tolerantMatchNote tells the model that old_string did not match
// byte-for-byte and a drift-tolerant strategy located the block, so the
// result should be verified.
const tolerantMatchNote = "Note: old_string did not match exactly; a whitespace/typo-tolerant match was used. Verify the result."

// withTolerantNote appends the tolerant-match note to a success message when
// the edit relied on a drift-tolerant match instead of an exact one.
func withTolerantNote(message string, tolerant bool) string {
	if !tolerant {
		return message
	}
	return message + "\n" + tolerantMatchNote
}

// --- View artifact auto-correction helpers ---

// stripViewLineNumbers removes view-tool line number prefixes from text.
// The view tool formats lines as "     1|content" (right-aligned to 6 chars).
// If ALL non-empty lines in s have this prefix, it is stripped from all lines.
// If only some lines have it, s is returned unchanged to avoid false positives.
func stripViewLineNumbers(s string) string {
	lines := strings.Split(s, "\n")
	nonEmptyCount := 0
	matchCount := 0
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		nonEmptyCount++
		if hasViewLineNumberPrefix(line) {
			matchCount++
		}
	}
	if nonEmptyCount == 0 || matchCount != nonEmptyCount {
		return s
	}
	result := make([]string, len(lines))
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			result[i] = line
			continue
		}
		result[i] = stripLineNumberPrefix(line)
	}
	return strings.Join(result, "\n")
}

// hasViewLineNumberPrefix checks if a line starts with a view-tool line
// number prefix: optional whitespace, followed by digits, followed by '|'.
func hasViewLineNumberPrefix(line string) bool {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] < '0' || line[i] > '9' {
		return false
	}
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	return i < len(line) && line[i] == '|'
}

// stripLineNumberPrefix removes the leading "number|" prefix from a line.
func stripLineNumberPrefix(line string) string {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i < len(line) && line[i] == '|' {
		return line[i+1:]
	}
	return line
}

// stripViewArtifacts removes view-tool formatting artifacts from text:
// <file>/</file> wrapper lines, "(File has more lines...)" messages, and
// line number prefixes. This helps when the model copies content directly
// from view output into edit's old_string.
func stripViewArtifacts(s string) string {
	lines := strings.Split(s, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "<file>" || trimmed == "</file>" {
			continue
		}
		if strings.HasPrefix(trimmed, "(File has more lines.") {
			continue
		}
		filtered = append(filtered, line)
	}
	return stripViewLineNumbers(strings.Join(filtered, "\n"))
}

// fileContentSnippet returns a portion of the file content suitable for
// inclusion in an error response. It caps the output to avoid flooding
// the context window.
func fileContentSnippet(content string) string {
	const maxLines = 50
	const maxBytes = 5000

	lines := strings.Split(content, "\n")
	if len(lines) <= maxLines && len(content) <= maxBytes {
		return content
	}

	var selected []string
	totalBytes := 0
	for i, line := range lines {
		if i >= maxLines || totalBytes+len(line)+1 > maxBytes {
			remaining := len(lines) - i
			return strings.Join(selected, "\n") +
				fmt.Sprintf("\n\n... (%d more lines)", remaining)
		}
		selected = append(selected, line)
		totalBytes += len(line) + 1
	}
	return strings.Join(selected, "\n")
}

// buildOldStringNotFoundError returns an error response that includes a
// snippet of the actual file content, helping the model self-correct.
func buildOldStringNotFoundError(oldContent string) fantasy.ToolResponse {
	snippet := fileContentSnippet(oldContent)
	msg := fmt.Sprintf(
		"old_string not found in file. Make sure it matches exactly, including whitespace and line breaks.\n\n"+
			"<actual_file_content>\n%s\n</actual_file_content>",
		snippet,
	)
	return fantasy.NewTextErrorResponse(msg)
}

// buildOldStringAmbiguousError reports the line numbers where old_string
// matches so the model can add surrounding context to disambiguate instead
// of blindly guessing which occurrence to expand. oldContent is the file
// (already normalized to \n line endings); oldString is the search text.
// Falls back to the static guidance message when line numbers can't be
// determined (e.g. a whitespace-tolerant match with no exact anchor).
func buildOldStringAmbiguousError(oldContent, oldString string) fantasy.ToolResponse {
	lines := matchLineNumbers(oldContent, oldString)
	if len(lines) < 2 {
		// Exact search found <2 hits (the match was whitespace-tolerant or
		// fuzzy): anchor on the first non-empty line of old_string instead.
		if anchor := firstNonEmptyLine(oldString); anchor != "" {
			lines = anchorLineNumbers(oldContent, anchor)
		}
	}
	if len(lines) < 2 {
		return oldStringMultipleMatchesErr
	}
	return fantasy.NewTextErrorResponse(fmt.Sprintf(
		"old_string appears multiple times in the file (matches near lines %s). "+
			"Add several surrounding lines of context so it identifies exactly one location, or set replace_all to true to change every occurrence.",
		formatLineList(lines),
	))
}

// matchLineNumbers returns the 1-based starting line of each exact
// occurrence of needle in content (capped for safety).
func matchLineNumbers(content, needle string) []int {
	if needle == "" {
		return nil
	}
	var lines []int
	from := 0
	for from <= len(content) {
		i := strings.Index(content[from:], needle)
		if i < 0 {
			break
		}
		off := from + i
		lines = append(lines, 1+strings.Count(content[:off], "\n"))
		from = off + len(needle)
		if len(lines) >= 20 {
			break
		}
	}
	return lines
}

// anchorLineNumbers returns the 1-based line numbers whose trimmed content
// equals anchor (used when the exact old_string didn't match verbatim).
func anchorLineNumbers(content, anchor string) []int {
	var lines []int
	for i, ln := range strings.Split(content, "\n") {
		if strings.TrimSpace(ln) == anchor {
			lines = append(lines, i+1)
			if len(lines) >= 20 {
				break
			}
		}
	}
	return lines
}

// firstNonEmptyLine returns the first non-blank line of s, trimmed.
func firstNonEmptyLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			return t
		}
	}
	return ""
}

// formatLineList renders line numbers as "12, 45, 78", capping the list so a
// pathological match count can't flood the error message.
func formatLineList(lines []int) string {
	const maxShown = 10
	parts := make([]string, 0, maxShown+1)
	for i, ln := range lines {
		if i >= maxShown {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, strconv.Itoa(ln))
	}
	return strings.Join(parts, ", ")
}


// --- Tolerant old_string matching (local-model robustness) ---

// matchStatus describes the outcome of trying to locate oldString in content.
type matchStatus int

const (
	matchOK matchStatus = iota
	matchAmbiguous
	matchNotFound
)

// matchOldString locates the substring in content that oldString refers to,
// trying progressively looser strategies so that small indentation/whitespace
// drift or a few character typos from weaker local models still resolve:
//
//  1. exact substring match
//  2. view-artifact stripped match (existing behavior)
//  3. whitespace-insensitive line-block match
//  4. fuzzy (Levenshtein) single-candidate line-window match
//  5. N-gram (trigram) overlap line-block match
//
// It returns the verbatim content block to replace (matchOld) and the
// corresponding replacement (matchNew; may be view-artifact stripped).
// tolerant is true when a drift-tolerant strategy (whitespace/fuzzy/ngram)
// located the block instead of an exact match, so the caller can ask the
// model to verify the result. status reports whether the match was unique
// (matchOK), ambiguous (matchAmbiguous), or absent (matchNotFound).
//
// replaceAll uses only the exact/strip strategies: drift fallbacks apply to a
// single occurrence where uniqueness can be guaranteed.
func matchOldString(content, oldString, newString string, replaceAll bool) (string, string, bool, matchStatus) {
	if replaceAll {
		if strings.Count(content, oldString) > 0 {
			return oldString, newString, false, matchOK
		}
		if s := stripViewArtifacts(oldString); s != oldString && s != "" && strings.Count(content, s) > 0 {
			return s, stripViewArtifacts(newString), false, matchOK
		}
		return "", "", false, matchNotFound
	}

	c := strings.Count(content, oldString)
	if c == 1 {
		return oldString, newString, false, matchOK
	}
	if c > 1 {
		return "", "", false, matchAmbiguous
	}

	// Exact and view-strip both missed: try drift-tolerant strategies.
	candidates := []string{oldString}
	if s := stripViewArtifacts(oldString); s != oldString && s != "" {
		candidates = append(candidates, s)
	}
	for _, o := range candidates {
		useStrippedNew := o != oldString
		if m, ambiguous, ok := locateWhitespaceTolerant(content, o); ok {
			if ambiguous || !uniqueMatch(content, m) {
				return "", "", false, matchAmbiguous
			}
			slog.Debug("Edit matched via whitespace-tolerant fallback")
			if useStrippedNew {
				return m, stripViewArtifacts(newString), true, matchOK
			}
			return m, newString, true, matchOK
		}
		if m, ok := locateFuzzy(content, o); ok {
			if !uniqueMatch(content, m) {
				return "", "", false, matchAmbiguous
			}
			slog.Debug("Edit matched via fuzzy fallback")
			if useStrippedNew {
				return m, stripViewArtifacts(newString), true, matchOK
			}
			return m, newString, true, matchOK
		}
		if m, ok := locateNgramFallback(content, o); ok {
			if !uniqueMatch(content, m) {
				return "", "", false, matchAmbiguous
			}
			slog.Debug("Edit matched via ngram fallback")
			if useStrippedNew {
				return m, stripViewArtifacts(newString), true, matchOK
			}
			return m, newString, true, matchOK
		}
	}
	return "", "", false, matchNotFound
}

// uniqueMatch reports whether the drift-tolerant locators' result occurs
// exactly once in content. Those locators return the block they picked but
// not where it was, and every caller then re-finds it with strings.Index —
// which silently takes the first occurrence. A block that appears more than
// once therefore has to be reported as ambiguous, or the edit lands in an
// unrelated region and still reports success.
func uniqueMatch(content, matched string) bool {
	return strings.Count(content, matched) == 1
}

// locateWhitespaceTolerant finds oldString within content after normalizing
// per-line leading/trailing whitespace. It returns the verbatim content block
// (original whitespace preserved) to replace. ambiguous is true when the
// normalized block occurs more than once.
func locateWhitespaceTolerant(content, oldString string) (matched string, ambiguous, ok bool) {
	normOld := normalizeWhitespace(oldString)
	if normOld == "" {
		return "", false, false
	}
	normContent := normalizeWhitespace(content)
	oldLines := strings.Split(normOld, "\n")
	contentLines := strings.Split(normContent, "\n")
	if len(oldLines) == 0 || len(oldLines) > len(contentLines) {
		return "", false, false
	}
	var starts []int
	for i := 0; i+len(oldLines) <= len(contentLines); i++ {
		if sliceEqual(contentLines[i:i+len(oldLines)], oldLines) {
			starts = append(starts, i)
		}
	}
	if len(starts) == 0 {
		return "", false, false
	}
	if len(starts) > 1 {
		return "", true, true
	}
	// Reconstruct the verbatim block (original whitespace preserved, without a
	// trailing newline) by joining the original content lines.
	origLines := strings.Split(content, "\n")
	matched = strings.Join(origLines[starts[0]:starts[0]+len(oldLines)], "\n")
	return matched, false, true
}

// locateFuzzy finds the single best line-window in content that matches
// oldString within a small edit-distance budget. It anchors on the first line
// (cheap filter) then scores full blocks with Levenshtein. It returns the
// verbatim content block to replace, or ("", false) if no candidate is close
// enough.
func locateFuzzy(content, oldString string) (string, bool) {
	oldRunes := utf8.RuneCountInString(oldString)
	if oldRunes == 0 || oldRunes > 4000 {
		return "", false
	}
	oldLines := strings.Split(oldString, "\n")
	contentLines := strings.Split(content, "\n")
	if len(oldLines) == 0 || len(oldLines) > len(contentLines) {
		return "", false
	}
	firstOld := strings.TrimSpace(oldLines[0])
	if firstOld == "" {
		return "", false
	}
	firstOldRunes := utf8.RuneCountInString(firstOld)
	firstThresh := imax(1, firstOldRunes/8)

	type candidate struct{ start int }
	var cands []candidate
	for i := 0; i+len(oldLines) <= len(contentLines); i++ {
		d := levenshtein(strings.TrimSpace(contentLines[i]), firstOld)
		if d <= firstThresh {
			cands = append(cands, candidate{start: i})
		}
		if len(cands) >= 30 {
			break
		}
	}
	if len(cands) == 0 {
		return "", false
	}

	thresh := imax(5, oldRunes/6)
	const absCap = 400
	if thresh > absCap {
		thresh = absCap
	}
	bestStart := -1
	bestDist := -1
	for _, c := range cands {
		block := strings.Join(contentLines[c.start:c.start+len(oldLines)], "\n")
		d := levenshtein(block, oldString)
		if bestStart == -1 || d < bestDist {
			bestDist = d
			bestStart = c.start
		}
	}
	if bestDist > thresh {
		return "", false
	}
	// Reconstruct the verbatim block (original whitespace preserved, without a
	// trailing newline) by joining the original content lines.
	origLines := strings.Split(content, "\n")
	block := strings.Join(origLines[bestStart:bestStart+len(oldLines)], "\n")
	return block, true
}

// --- N-gram (trigram) overlap fallback ---
//
// locateNgramFallback is the last-resort strategy for when whitespace-tolerant
// and Levenshtein fuzzy matching both miss. It builds a set of unique 3-grams
// (trigrams) from oldString and slides a same-length window over the content
// by line blocks. A window must share at least 75 % of the target's trigrams
// and the best candidate must be significantly better than the next best (at
// least 15 % gap) to guarantee uniqueness. This handles larger drift —
// indentation changes, reformatting, a few mangled characters — that the
// edit-distance budget cannot absorb.
func locateNgramFallback(content, oldString string) (string, bool) {
	oldRunes := utf8.RuneCountInString(oldString)
	if oldRunes < 6 || oldRunes > 4000 {
		return "", false
	}
	ngrams := buildUniqueTrigrams(oldString)
	if len(ngrams) < 5 {
		return "", false
	}
	oldLines := strings.Split(oldString, "\n")
	contentLines := strings.Split(content, "\n")
	if len(oldLines) == 0 || len(oldLines) > len(contentLines) {
		return "", false
	}
	ngTotal := len(ngrams)
	bestOverlap := 0
	bestStart := -1
	secondBest := 0
	for i := 0; i+len(oldLines) <= len(contentLines); i++ {
		block := strings.Join(contentLines[i:i+len(oldLines)], "\n")
		overlap := countSharedTrigrams(block, ngrams)
		if overlap > bestOverlap {
			secondBest = bestOverlap
			bestOverlap = overlap
			bestStart = i
		} else if overlap > secondBest {
			secondBest = overlap
		}
	}
	if bestStart < 0 || float64(bestOverlap) < float64(ngTotal)*0.75 {
		return "", false
	}
	if secondBest > 0 && float64(secondBest) >= float64(ngTotal)*0.60 {
		return "", false
	}
	return strings.Join(contentLines[bestStart:bestStart+len(oldLines)], "\n"), true
}

func buildUniqueTrigrams(s string) map[string]struct{} {
	runes := []rune(s)
	if len(runes) < 3 {
		return nil
	}
	set := make(map[string]struct{}, len(runes)-2)
	for i := 0; i+3 <= len(runes); i++ {
		set[string(runes[i:i+3])] = struct{}{}
	}
	return set
}

func countSharedTrigrams(s string, target map[string]struct{}) int {
	runes := []rune(s)
	count := 0
	seen := make(map[string]bool, len(runes))
	for i := 0; i+3 <= len(runes); i++ {
		key := string(runes[i : i+3])
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, ok := target[key]; ok {
			count++
		}
	}
	return count
}

// normalizeWhitespace returns s with Unix line endings and per-line leading
// and trailing whitespace removed, so indentation/whitespace drift does not
// prevent a block from matching.
func normalizeWhitespace(s string) string {
	s, _ = fsext.ToUnixLineEndings(s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	// Drop a single trailing empty line produced by a trailing newline so that
	// "a\nb" and "a\nb\n" normalize identically and block matching is not
	// thrown off by a dangling empty line element.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func sliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func imax(a, b int) int {
	if a > b {
		return a
	}
	return b
}
