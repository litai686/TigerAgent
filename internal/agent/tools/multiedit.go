package tools

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/diff"
	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	"github.com/tigerAgent/tigerAgent/internal/filetracker"
	"github.com/tigerAgent/tigerAgent/internal/fsext"
	"github.com/tigerAgent/tigerAgent/internal/history"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
)

type MultiEditOperation struct {
	OldString  string `json:"old_string" description:"The exact text to replace. Must match the file verbatim (including indentation) and appear EXACTLY ONCE — include several surrounding lines of context so it is unique, otherwise the edit is rejected as ambiguous."`
	NewString  string `json:"new_string" description:"The text to replace it with"`
	ReplaceAll bool   `json:"replace_all,omitempty" description:"Set true only to replace every occurrence of an identical old_string (default false)."`
}

type MultiEditParams struct {
	FilePath string               `json:"file_path" description:"The absolute path to the file to modify"`
	Edits    []MultiEditOperation `json:"edits" description:"Array of edit operations to perform sequentially on the file"`

	// Decode breadcrumbs, never part of the wire schema (unexported on
	// purpose): receivedFields names what the model actually sent so the
	// missing-edits error can be corrected in one step, and flatShorthand makes
	// the tool say it accepted the edit-shaped args.
	receivedFields []string
	flatShorthand  bool
}

// UnmarshalJSON accepts two deviations seen in real traffic on top of the
// canonical file_path + edits[] shape:
//
//   - edit-shaped flat args (file_path + old_string + new_string [+]
//     replace_all]) become a single edits entry. Models emit these when they
//     split one replacement per parallel call; a plain reject costs a retry
//     step, and three such failures end the turn (loop_detection.go).
//   - "edits" sent as one object instead of a one-element array.
//
// Flat args without new_string are NOT a deletion request: they stay
// unapplied so the error can ask for the missing field instead of silently
// wiping content. Both breadcrumbs are read by the tool's error/note text.
func (p *MultiEditParams) UnmarshalJSON(data []byte) error {
	var raw struct {
		FilePath   string          `json:"file_path"`
		Edits      json.RawMessage `json:"edits"`
		OldString  *string         `json:"old_string"`
		NewString  *string         `json:"new_string"`
		ReplaceAll *bool           `json:"replace_all"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	*p = MultiEditParams{FilePath: raw.FilePath, receivedFields: jsonObjectKeys(data)}

	edits := bytes.TrimSpace(raw.Edits)
	switch {
	case len(edits) == 0 || string(edits) == "null":
		// Fall through to the flat shorthand below.
	case edits[0] == '[':
		if err := json.Unmarshal(edits, &p.Edits); err != nil {
			return fmt.Errorf("edits must be an array of {old_string,new_string} objects: %w", err)
		}
	default:
		var single MultiEditOperation
		if err := json.Unmarshal(edits, &single); err != nil {
			return fmt.Errorf("edits must be an array of {old_string,new_string} objects: %w", err)
		}
		p.Edits = []MultiEditOperation{single}
	}

	if len(p.Edits) == 0 && raw.OldString != nil && raw.NewString != nil {
		op := MultiEditOperation{OldString: *raw.OldString, NewString: *raw.NewString}
		if raw.ReplaceAll != nil {
			op.ReplaceAll = *raw.ReplaceAll
		}
		p.Edits = []MultiEditOperation{op}
		p.flatShorthand = true
	}

	return nil
}

func jsonObjectKeys(data []byte) []string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil
	}
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

type MultiEditPermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

type FailedEdit struct {
	Index int                `json:"index"`
	Error string             `json:"error"`
	Edit  MultiEditOperation `json:"edit"`
}

type MultiEditResponseMetadata struct {
	Additions    int          `json:"additions"`
	Removals     int          `json:"removals"`
	OldContent   string       `json:"old_content,omitempty"`
	NewContent   string       `json:"new_content,omitempty"`
	EditsApplied int          `json:"edits_applied"`
	EditsFailed  []FailedEdit `json:"edits_failed,omitempty"`
}

const MultiEditToolName = "multiedit"

//go:embed multiedit.md
var multieditDescription string

func NewMultiEditTool(
	permissions permission.Service,
	files history.Service,
	filetracker filetracker.Service,
	workingDir string,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		MultiEditToolName,
		multieditDescription,
		func(ctx context.Context, params MultiEditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			if len(params.Edits) == 0 {
				return fantasy.NewTextErrorResponse(missingEditsMessage(params)), nil
			}

			params.FilePath = filepathext.SmartJoin(workingDir, params.FilePath)

			// Validate all edits before applying any
			if err := validateEdits(params.Edits); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			// Same preprocessing as the edit tool: CRLF→LF and no trailing
			// newlines in old_string, so staleness checks and matching see the
			// same text the model meant.
			for i := range params.Edits {
				params.Edits[i].OldString, params.Edits[i].NewString = sanitizeEditStrings(
					params.Edits[i].OldString, params.Edits[i].NewString)
			}

			// Serialize the read-check-write sequence against other sessions
			// writing the same file (parallel sessions / sub-agents); see
			// filelock.go and the mtime guard inside processMultiEdit*.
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
			// Handle file creation case (first edit has empty old_string)
			if len(params.Edits) > 0 && params.Edits[0].OldString == "" {
				response, err = processMultiEditWithCreation(editCtx, params, call)
			} else {
				response, err = processMultiEditExistingFile(editCtx, params, call)
			}

			if err != nil {
				return response, err
			}

			if response.IsError {
				return response, nil
			}

			filetracker.RecordWrite(sessionID, params.FilePath)

			text := fmt.Sprintf("<result>\n%s\n</result>\n", response.Content)
			text += parallelNote
			if params.flatShorthand {
				text += "\nNote: the flat old_string/new_string was interpreted as edits[0]; send an `edits` array next time.\n"
			}
			response.Content = text
			return response, nil
		},
	)
}

func missingEditsMessage(params MultiEditParams) string {
	got := "none"
	if len(params.receivedFields) > 0 {
		got = strings.Join(params.receivedFields, ", ")
	}
	return fmt.Sprintf(
		"multiedit needs an `edits` array: {\"file_path\":…,\"edits\":[{\"old_string\":…,\"new_string\":…}]}; got top-level fields: %s. "+
			"A single replacement may also be sent flat, but then both old_string and new_string are required (or use the edit tool).",
		got)
}

func validateEdits(edits []MultiEditOperation) error {
	for i, edit := range edits {
		// Only the first edit can have empty old_string (for file creation)
		if i > 0 && edit.OldString == "" {
			return fmt.Errorf("edit %d: only the first edit can have empty old_string (for file creation)", i+1)
		}
	}
	return nil
}

func processMultiEditWithCreation(edit editContext, params MultiEditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	// First edit creates the file
	firstEdit := params.Edits[0]
	if firstEdit.OldString != "" {
		return fantasy.NewTextErrorResponse("first edit must have empty old_string for file creation"), nil
	}

	// Check if file already exists
	if _, err := os.Stat(params.FilePath); err == nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("file already exists: %s", params.FilePath)), nil
	} else if !os.IsNotExist(err) {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to access file: %w", err)
	}

	// Create parent directories
	dir := filepath.Dir(params.FilePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to create parent directories: %w", err)
	}

	// Start with the content from the first edit
	currentContent := firstEdit.NewString

	// Apply remaining edits to the content, tracking failures
	var failedEdits []FailedEdit
	whitespaceTolerant := false
	for i := 1; i < len(params.Edits); i++ {
		edit := params.Edits[i]
		newContent, tolerant, err := applyEditToContent(currentContent, edit)
		if err != nil {
			failedEdits = append(failedEdits, FailedEdit{
				Index: i + 1,
				Error: err.Error(),
				Edit:  edit,
			})
			continue
		}
		whitespaceTolerant = whitespaceTolerant || tolerant
		currentContent = newContent
	}

	// Get session and message IDs
	sessionID := GetSessionFromContext(edit.ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for creating a new file")
	}

	// Check permissions
	_, additions, removals := diff.GenerateDiff("", currentContent, strings.TrimPrefix(params.FilePath, edit.workingDir))

	editsApplied := len(params.Edits) - len(failedEdits)
	var description string
	if len(failedEdits) > 0 {
		description = fmt.Sprintf("Create file %s with %d of %d edits (%d failed)", params.FilePath, editsApplied, len(params.Edits), len(failedEdits))
	} else {
		description = fmt.Sprintf("Create file %s with %d edits", params.FilePath, editsApplied)
	}
	p, err := edit.permissions.Request(edit.ctx, permission.CreatePermissionRequest{
		SessionID:   sessionID,
		Path:        fsext.PathOrPrefix(params.FilePath, edit.workingDir),
		ToolCallID:  call.ID,
		ToolName:    MultiEditToolName,
		Action:      "write",
		Description: description,
		Params: MultiEditPermissionsParams{
			FilePath:   params.FilePath,
			OldContent: "",
			NewContent: currentContent,
		},
	})
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, MultiEditResponseMetadata{
			OldContent:   "",
			NewContent:   currentContent,
			Additions:    additions,
			Removals:     removals,
			EditsApplied: editsApplied,
			EditsFailed:  failedEdits,
		})
		return resp, nil
	}

	// Write the file
	err = os.WriteFile(params.FilePath, []byte(currentContent), 0o644)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
	}

	// Update file history
	_, err = edit.files.Create(edit.ctx, sessionID, params.FilePath, "")
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
	}

	_, err = edit.files.CreateVersion(edit.ctx, sessionID, params.FilePath, currentContent)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	edit.filetracker.RecordReadCoverage(edit.ctx, sessionID, params.FilePath, contentHashString(currentContent), true)

	var message string
	if len(failedEdits) > 0 {
		message = fmt.Sprintf("File created with %d of %d edits: %s (%d edit(s) failed)", editsApplied, len(params.Edits), params.FilePath, len(failedEdits)) + failedEditSummary(failedEdits)
	} else {
		message = fmt.Sprintf("File created with %d edits: %s", len(params.Edits), params.FilePath)
	}
	message = withTolerantNote(message, whitespaceTolerant)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(message),
		MultiEditResponseMetadata{
			OldContent:   "",
			NewContent:   currentContent,
			Additions:    additions,
			Removals:     removals,
			EditsApplied: editsApplied,
			EditsFailed:  failedEdits,
		},
	), nil
}

func processMultiEditExistingFile(edit editContext, params MultiEditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	// Validate file exists and is readable
	fileInfo, err := os.Stat(params.FilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("file not found: %s", params.FilePath)), nil
		}
		return fantasy.ToolResponse{}, fmt.Errorf("failed to access file: %w", err)
	}

	if fileInfo.IsDir() {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", params.FilePath)), nil
	}

	sessionID := GetSessionFromContext(edit.ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for editing file")
	}

	// Check if file was read before editing
	lastRead := edit.filetracker.LastReadTime(edit.ctx, sessionID, params.FilePath)

	// Read current file content
	content, err := os.ReadFile(params.FilePath)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to read file: %w", err)
	}

	oldContent, isCrlf := fsext.ToUnixLineEndings(string(content))

	// The read record and the mtime are proxies; the batch's real precondition
	// is that every old_string identifies exactly the text to replace in the
	// current content. Verify that and apply even when the file was never read
	// in this session or moved on since the read, instead of spending a step on
	// view first. See staleread.go.
	unread := lastRead.IsZero()
	stale := detectStaleRead(fileInfo, lastRead)
	if !exactAnchorsStillFit(oldContent, params.Edits) {
		switch {
		case stale.changed:
			return staleReadRejection(edit.ctx, edit.filetracker, sessionID, params.FilePath, edit.workingDir, stale, oldContent), nil
		case unread:
			return mustReadRejection(edit.ctx, edit.filetracker, sessionID, params.FilePath, edit.workingDir, oldContent), nil
		}
	}

	currentContent := oldContent

	// Apply all edits sequentially, tracking failures
	var failedEdits []FailedEdit
	whitespaceTolerant := false
	for i, edit := range params.Edits {
		newContent, tolerant, err := applyEditToContent(currentContent, edit)
		if err != nil {
			failedEdits = append(failedEdits, FailedEdit{
				Index: i + 1,
				Error: err.Error(),
				Edit:  edit,
			})
			continue
		}
		whitespaceTolerant = whitespaceTolerant || tolerant
		currentContent = newContent
	}

	// Check if content actually changed
	if oldContent == currentContent {
		// If we have failed edits, report them
		if len(failedEdits) > 0 {
			return fantasy.WithResponseMetadata(
				fantasy.NewTextErrorResponse(noChangesMessage(failedEdits)),
				MultiEditResponseMetadata{
					EditsApplied: 0,
					EditsFailed:  failedEdits,
				},
			), nil
		}
		return fantasy.NewTextErrorResponse("no changes made - all edits resulted in identical content"), nil
	}

	// Generate diff and check permissions
	_, additions, removals := diff.GenerateDiff(oldContent, currentContent, strings.TrimPrefix(params.FilePath, edit.workingDir))

	editsApplied := len(params.Edits) - len(failedEdits)
	var description string
	if len(failedEdits) > 0 {
		description = fmt.Sprintf("Apply %d of %d edits to file %s (%d failed)", editsApplied, len(params.Edits), params.FilePath, len(failedEdits))
	} else {
		description = fmt.Sprintf("Apply %d edits to file %s", editsApplied, params.FilePath)
	}
	p, err := edit.permissions.Request(edit.ctx, permission.CreatePermissionRequest{
		SessionID:   sessionID,
		Path:        fsext.PathOrPrefix(params.FilePath, edit.workingDir),
		ToolCallID:  call.ID,
		ToolName:    MultiEditToolName,
		Action:      "write",
		Description: description,
		Params: MultiEditPermissionsParams{
			FilePath:   params.FilePath,
			OldContent: oldContent,
			NewContent: currentContent,
		},
	})
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, MultiEditResponseMetadata{
			OldContent:   oldContent,
			NewContent:   currentContent,
			Additions:    additions,
			Removals:     removals,
			EditsApplied: editsApplied,
			EditsFailed:  failedEdits,
		})
		return resp, nil
	}

	if isCrlf {
		currentContent, _ = fsext.ToWindowsLineEndings(currentContent)
	}

	// Write the updated content
	err = os.WriteFile(params.FilePath, []byte(currentContent), 0o644)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
	}

	// Update file history
	file, err := edit.files.GetByPathAndSession(edit.ctx, params.FilePath, sessionID)
	if err != nil {
		_, err = edit.files.Create(edit.ctx, sessionID, params.FilePath, oldContent)
		if err != nil {
			return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
		}
	}
	if file.Content != oldContent {
		// User manually changed the content, store an intermediate version
		_, err = edit.files.CreateVersion(edit.ctx, sessionID, params.FilePath, oldContent)
		if err != nil {
			slog.Error("Error creating file history version", "error", err)
		}
	}

	// Store the new version
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, params.FilePath, currentContent)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	recordEditCoverage(edit.ctx, edit.filetracker, sessionID, params.FilePath, contentHash(content), currentContent)

	var message string
	if len(failedEdits) > 0 {
		message = fmt.Sprintf("Applied %d of %d edits to file: %s (%d edit(s) failed)", editsApplied, len(params.Edits), params.FilePath, len(failedEdits)) + failedEditSummary(failedEdits)
	} else {
		message = fmt.Sprintf("Applied %d edits to file: %s", len(params.Edits), params.FilePath)
	}
	message = withTolerantNote(message, whitespaceTolerant)
	message += staleReadAppliedNote(params.FilePath, stale)
	message += unreadAppliedNote(params.FilePath, unread)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(message),
		MultiEditResponseMetadata{
			OldContent:   oldContent,
			NewContent:   currentContent,
			Additions:    additions,
			Removals:     removals,
			EditsApplied: editsApplied,
			EditsFailed:  failedEdits,
		},
	), nil
}

func applyEditToContent(content string, edit MultiEditOperation) (string, bool, error) {
	edit.OldString, edit.NewString = sanitizeEditStrings(edit.OldString, edit.NewString)

	if edit.OldString == "" && edit.NewString == "" {
		return content, false, nil
	}

	if edit.OldString == "" {
		return "", false, fmt.Errorf("old_string cannot be empty for content replacement")
	}

	// Resolve the substring to replace. Reuses the same tolerant matching as
	// the edit tool (exact → view-artifact strip → whitespace-tolerant →
	// fuzzy) so that small indentation/whitespace drift or a few character
	// typos from weaker local models still match. tolerant reports whether a
	// drift-tolerant fallback was used.
	matchOld, matchNew, tolerant, status := matchOldString(content, edit.OldString, edit.NewString, edit.ReplaceAll)
	switch status {
	case matchAmbiguous:
		// Reuse the edit tool's ambiguity report: it resolves the competing
		// occurrences to line numbers so the model can widen the anchor instead
		// of guessing.
		return "", false, fmt.Errorf("%s", buildOldStringAmbiguousError(content, edit.OldString).Content)
	case matchNotFound:
		msg := "old_string not found in content. Make sure it matches exactly, including whitespace and line breaks"
		if lines := candidateLines(content, edit.OldString, 1); len(lines) > 0 {
			if window, ok := contentWindowAround(content, lines[0], 3); ok {
				msg += fmt.Sprintf("; the closest match is near line %d:\n%s", lines[0], window)
			}
		}
		return "", false, fmt.Errorf("%s", msg)
	}

	var newContent string
	if edit.ReplaceAll {
		newContent = strings.ReplaceAll(content, matchOld, matchNew)
	} else {
		index := strings.Index(content, matchOld)
		newContent = content[:index] + matchNew + content[index+len(matchOld):]
	}

	return newContent, tolerant, nil
}

// noChangesMessage answers the only question the model can act on when every
// edit in a batch failed: why. Without the reason, "no changes made" leaves it
// guessing at the anchor instead of fixing it.
func noChangesMessage(failed []FailedEdit) string {
	if len(failed) == 1 {
		return fmt.Sprintf("no changes made - edit %d failed: %s", failed[0].Index, clipEditReason(failed[0].Error))
	}
	return fmt.Sprintf("no changes made - all %d edits failed%s", len(failed), failedEditSummary(failed))
}

// failedEditSummary renders the per-edit reasons for a partially applied batch.
// The metadata keeps the complete list; the text is capped because each reason
// may embed a content window and the result rides in every following request.
func failedEditSummary(failed []FailedEdit) string {
	const maxReasons = 3
	var b strings.Builder
	for i, f := range failed {
		if i >= maxReasons {
			fmt.Fprintf(&b, "; and %d more failed", len(failed)-maxReasons)
			break
		}
		fmt.Fprintf(&b, "; edit %d: %s", f.Index, clipEditReason(f.Error))
	}
	return b.String()
}

// clipEditReason bounds one reason (a not-found reason may embed a content
// window) so a failing batch cannot flood the context.
func clipEditReason(reason string) string {
	const maxRunes = 400
	r := []rune(reason)
	if len(r) <= maxRunes {
		return reason
	}
	return string(r[:maxRunes]) + "…"
}
