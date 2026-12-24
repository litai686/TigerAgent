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

	"github.com/tigerAgent/tigerAgent/internal/diff"
	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	"github.com/tigerAgent/tigerAgent/internal/filetracker"
	"github.com/tigerAgent/tigerAgent/internal/fsext"
	"github.com/tigerAgent/tigerAgent/internal/history"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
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

func sanitizeEditStrings(oldString, newString string) (string, string) {
	oldString, _ = fsext.ToUnixLineEndings(oldString)
	newString, _ = fsext.ToUnixLineEndings(newString)
	return oldString, newString
}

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
			params.OldString, params.NewString = sanitizeEditStrings(params.OldString, params.NewString)
			unlockFileWrite := lockFileWrite(params.FilePath)
			defer unlockFileWrite()

			var response fantasy.ToolResponse
			var err error

			editCtx := editContext{ctx, permissions, files, filetracker, workingDir}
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
				return response, nil
			}

			filetracker.RecordWrite(sessionID, params.FilePath)

			text := fmt.Sprintf("<result>\n%s\n</result>\n", response.Content)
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

	_, err = edit.files.Create(edit.ctx, sessionID, filePath, "")
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
	}

	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, content)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	edit.filetracker.RecordReadCoverage(edit.ctx, sessionID, filePath, contentHashString(content), true)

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

	matchOld, _, _, status := matchOldString(oldContent, oldString, "", replaceAll)
	switch status {
	case matchAmbiguous:
		return buildOldStringAmbiguousError(oldContent, oldString), nil
	case matchNotFound:
		return buildOldStringNotFoundError(oldContent, oldString), nil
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

	file, err := edit.files.GetByPathAndSession(edit.ctx, filePath, sessionID)
	if err != nil {
		_, err = edit.files.Create(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
		}
	}
	if file.Content != oldContent {
		_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			slog.Error("Error creating file history version", "error", err)
		}
	}
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, newContent)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	recordEditCoverage(edit.ctx, edit.filetracker, sessionID, filePath, contentHash(content), newContent)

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

	if oldString == newString {
		return fantasy.NewTextErrorResponse("old_string and new_string are identical: the edit would not change the file. No changes made — verify the current content with view/grep; skip the edit if it already matches, otherwise send the actually different new text."), nil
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

	matchOld, matchNew, tolerant, status := matchOldString(oldContent, oldString, newString, replaceAll)
	switch status {
	case matchAmbiguous:
		return buildOldStringAmbiguousError(oldContent, oldString), nil
	case matchNotFound:
		return buildOldStringNotFoundError(oldContent, oldString), nil
	}

	var newContent string
	if replaceAll {
		newContent = strings.ReplaceAll(oldContent, matchOld, matchNew)
	} else {
		index := strings.Index(oldContent, matchOld)
		newContent = oldContent[:index] + matchNew + oldContent[index+len(matchOld):]
	}

	if oldContent == newContent {
		return fantasy.NewTextErrorResponse("the file already contains new_string at the matched location, so the edit would not change anything; this usually means it was already applied. No changes made — verify with view/grep instead of retrying the same edit."), nil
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

	file, err := edit.files.GetByPathAndSession(edit.ctx, filePath, sessionID)
	if err != nil {
		_, err = edit.files.Create(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
		}
	}
	if file.Content != oldContent {
		_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			slog.Debug("Error creating file history version", "error", err)
		}
	}
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, newContent)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	recordEditCoverage(edit.ctx, edit.filetracker, sessionID, filePath, contentHash(content), newContent)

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

const tolerantMatchNote = "Note: old_string did not match exactly; a whitespace/typo-tolerant match was used. Verify the result."

func withTolerantNote(message string, tolerant bool) string {
	if !tolerant {
		return message
	}
	return message + "\n" + tolerantMatchNote
}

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

func recordEditCoverage(ctx context.Context, ft filetracker.Service, sessionID, path, preEditHash, written string) {
	coverage, ok := ft.ReadCoverage(ctx, sessionID, path)
	if ok && coverage.Full && coverage.Hash == preEditHash {
		ft.RecordReadCoverage(ctx, sessionID, path, contentHashString(written), true)
		return
	}
	ft.RecordReadCoverage(ctx, sessionID, path, "", false)
}

func buildOldStringNotFoundError(oldContent, oldString string) fantasy.ToolResponse {
	snippet := fileContentSnippet(oldContent)
	hint := ""
	if lines := candidateLines(oldContent, oldString, 1); len(lines) > 0 {
		if window, ok := contentWindowAround(oldContent, lines[0], 8); ok {
			snippet = window
			hint = fmt.Sprintf(" The closest match appears near line %d:", lines[0])
		}
	}
	msg := fmt.Sprintf(
		"old_string not found in file. Make sure it matches exactly, including whitespace and line breaks."+
			"%s\n\n<actual_file_content>\n%s\n</actual_file_content>",
		hint, snippet,
	)
	return fantasy.NewTextErrorResponse(msg)
}

func candidateLines(content, oldString string, max int) []int {
	ngrams := buildUniqueTrigrams(oldString)
	if len(ngrams) < 3 {
		return nil
	}
	type scored struct{ idx, score int }
	var cands []scored
	best := 0
	for i, ln := range strings.Split(content, "\n") {
		score := countSharedTrigrams(ln, ngrams)
		if score < 3 {
			continue
		}
		if score > best {
			best = score
		}
		cands = append(cands, scored{i, score})
	}
	if best == 0 {
		return nil
	}
	var out []int
	for _, c := range cands {
		if float64(c.score) < float64(best)*0.6 {
			continue
		}
		out = append(out, c.idx+1)
		if len(out) >= max {
			break
		}
	}
	return out
}

func contentWindowAround(content string, lineNo, pad int) (string, bool) {
	lines := strings.Split(content, "\n")
	idx := lineNo - 1
	if idx < 0 || idx >= len(lines) {
		return "", false
	}
	start := imax(0, idx-pad)
	end := min(len(lines), idx+pad+1)
	var b strings.Builder
	for i := start; i < end; i++ {
		fmt.Fprintf(&b, "%6d|%s", i+1, lines[i])
		if i+1 < end {
			b.WriteString("\n")
		}
	}
	return b.String(), true
}

func buildOldStringAmbiguousError(oldContent, oldString string) fantasy.ToolResponse {
	lines := matchLineNumbers(oldContent, oldString)
	if len(lines) < 2 {
		if anchor := firstNonEmptyLine(oldString); anchor != "" {
			lines = anchorLineNumbers(oldContent, anchor)
		}
	}
	if len(lines) < 2 {
		lines = candidateLines(oldContent, oldString, 5)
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

func firstNonEmptyLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			return t
		}
	}
	return ""
}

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

type matchStatus int

const (
	matchOK matchStatus = iota
	matchAmbiguous
	matchNotFound
)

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

	nlWant := trailingNewlines(oldString)
	for _, v := range oldStringVariants(oldString) {
		if v.text != oldString {
			switch c := strings.Count(content, v.text); {
			case c == 1:
				return extendTrailingNewlines(content, v.text, nlWant), v.replacement(newString), false, matchOK
			case c > 1:
				return "", "", false, matchAmbiguous
			}
		}
		if m, ambiguous, ok := locateNormalizedSubstring(content, v.text); ok {
			return finalizeTolerant(content, m, ambiguous, v, newString, nlWant, "whitespace-insensitive-substring")
		}
		if m, ambiguous, ok := locateWhitespaceTolerant(content, v.text); ok {
			return finalizeTolerant(content, m, ambiguous, v, newString, nlWant, "whitespace-tolerant")
		}
		if m, ok := locateFuzzy(content, v.text); ok {
			return finalizeTolerant(content, m, false, v, newString, nlWant, "fuzzy")
		}
		if m, ambiguous, ok := locateNgramFallback(content, v.text); ok {
			return finalizeTolerant(content, m, ambiguous, v, newString, nlWant, "ngram")
		}
	}
	return "", "", false, matchNotFound
}

type oldVariant struct {
	text         string
	strippedView bool
}

func (v oldVariant) replacement(newString string) string {
	if v.strippedView {
		return stripViewArtifacts(newString)
	}
	return newString
}

func oldStringVariants(oldString string) []oldVariant {
	var out []oldVariant
	seen := make(map[string]bool, 4)
	add := func(text string, strippedView bool) {
		if text == "" || seen[text] {
			return
		}
		seen[text] = true
		out = append(out, oldVariant{text: text, strippedView: strippedView})
	}
	trimmed := strings.TrimRight(oldString, "\n")
	add(oldString, false)
	add(trimmed, false)
	if s := stripViewArtifacts(oldString); s != oldString {
		add(s, true)
	}
	if s := stripViewArtifacts(trimmed); s != trimmed {
		add(s, true)
	}
	return out
}

func finalizeTolerant(content, matched string, ambiguous bool, v oldVariant, newString string, nlWant int, strategy string) (string, string, bool, matchStatus) {
	matched = extendTrailingNewlines(content, matched, nlWant)
	if ambiguous || matched == "" || !uniqueMatch(content, matched) {
		return "", "", false, matchAmbiguous
	}
	slog.Debug("Edit matched via tolerant fallback", "strategy", strategy)
	return matched, v.replacement(newString), true, matchOK
}

func trailingNewlines(s string) int {
	return len(s) - len(strings.TrimRight(s, "\n"))
}

func extendTrailingNewlines(content, matched string, want int) string {
	if matched == "" || want <= 0 {
		return matched
	}
	have := trailingNewlines(matched)
	if have >= want {
		return matched
	}
	idx := strings.Index(content, matched)
	if idx < 0 {
		return matched
	}
	end := idx + len(matched)
	for have < want && end < len(content) && content[end] == '\n' {
		end++
		have++
	}
	return content[idx:end]
}

func uniqueMatch(content, matched string) bool {
	return strings.Count(content, matched) == 1
}

func locateNormalizedSubstring(content, oldString string) (matched string, ambiguous, ok bool) {
	normOld, _ := normalizeMatchText(oldString)
	normOld = strings.TrimRight(normOld, " ")
	if normOld == "" || strings.TrimSpace(normOld) == "" {
		return "", false, false
	}
	normContent, pos := normalizeMatchText(content)

	var starts []int
	for from := 0; from+len(normOld) <= len(normContent); {
		i := strings.Index(normContent[from:], normOld)
		if i < 0 {
			break
		}
		starts = append(starts, from+i)
		if len(starts) > 1 {
			return "", true, true
		}
		from += i + len(normOld)
	}
	if len(starts) == 0 {
		return "", false, false
	}

	start := pos[starts[0]]
	last := pos[starts[0]+len(normOld)-1]
	_, size := utf8.DecodeRuneInString(content[last:])
	return content[start : last+size], false, true
}

func normalizeMatchText(s string) (string, []int) {
	var b strings.Builder
	b.Grow(len(s))
	pos := make([]int, 0, len(s))
	inRun := false
	for i := 0; i < len(s); {
		if isASCIIWhitespace(s[i]) {
			if !inRun {
				b.WriteByte(' ')
				pos = append(pos, i)
				inRun = true
			}
			i++
			continue
		}
		inRun = false
		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+size])
		for k := 0; k < size; k++ {
			pos = append(pos, i)
		}
		i += size
	}
	return b.String(), pos
}

func isASCIIWhitespace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	}
	return false
}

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
	origLines := strings.Split(content, "\n")
	matched = strings.Join(origLines[starts[0]:starts[0]+len(oldLines)], "\n")
	return matched, false, true
}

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
	origLines := strings.Split(content, "\n")
	block := strings.Join(origLines[bestStart:bestStart+len(oldLines)], "\n")
	return block, true
}

func locateNgramFallback(content, oldString string) (matched string, ambiguous, ok bool) {
	oldRunes := utf8.RuneCountInString(oldString)
	if oldRunes < 6 || oldRunes > 4000 {
		return "", false, false
	}
	ngrams := buildUniqueTrigrams(oldString)
	if len(ngrams) < 5 {
		return "", false, false
	}
	oldLines := strings.Split(oldString, "\n")
	contentLines := strings.Split(content, "\n")
	if len(oldLines) == 0 || len(oldLines) > len(contentLines) {
		return "", false, false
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
		return "", false, false
	}
	if secondBest > 0 && float64(secondBest) >= float64(ngTotal)*0.60 {
		return "", true, true
	}
	return strings.Join(contentLines[bestStart:bestStart+len(oldLines)], "\n"), false, true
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

func normalizeWhitespace(s string) string {
	s, _ = fsext.ToUnixLineEndings(s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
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
