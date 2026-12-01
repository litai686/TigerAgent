package tools

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/diff"
	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	"github.com/tigerAgent/tigerAgent/internal/filetracker"
	"github.com/tigerAgent/tigerAgent/internal/fsext"
	"github.com/tigerAgent/tigerAgent/internal/history"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"

	"github.com/tigerAgent/tigerAgent/internal/permission"
)

//go:embed write.md
var writeDescription string

type WriteParams struct {
	FilePath string `json:"file_path" description:"Path"`
	Content  string `json:"content" description:"Content"`
	// Overwrite authorises replacing a file view cannot show in full. It is
	// ignored for files view can render completely.
	Overwrite bool `json:"overwrite,omitempty" description:"Only for files view cannot show in full."`
}

type WritePermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

type WriteResponseMetadata struct {
	Diff      string `json:"diff"`
	Additions int    `json:"additions"`
	Removals  int    `json:"removals"`
}

const WriteToolName = "write"

func NewWriteTool(
	permissions permission.Service,
	files history.Service,
	filetracker filetracker.Service,
	workingDir string,
	injectedHash func(path string) (string, bool),
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		WriteToolName,
		writeDescription,
		func(ctx context.Context, params WriteParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session_id is required")
			}

			filePath := filepathext.SmartJoin(workingDir, params.FilePath)
			// Serialize the read-check-write sequence against other sessions
			// writing the same file (parallel sessions / sub-agents): the mtime
			// guard below is only meaningful if no sibling session can write
			// between our check and our write. See filelock.go.
			unlockFileWrite := lockFileWrite(filePath)
			defer unlockFileWrite()

			// Captured before this session's own write replaces the tracker mark
			// (see filetracker.RecordWrite below): soft heads-up when a sibling
			// session in the same working directory just wrote this file.
			parallelNote := parallelWriteNote(filetracker, sessionID, filePath)

			fileInfo, err := os.Stat(filePath)
			if err == nil {
				if fileInfo.IsDir() {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Path is a directory, not a file: %s", filePath)), nil
				}

				currentBytes, readErr := os.ReadFile(filePath)
				if readErr == nil && string(currentBytes) == params.Content {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("File %s already contains the exact content. No changes made.", filePath)), nil
				}

				// write replaces the whole file, so there is no anchor to verify
				// against. The guard's evidence is what the model has actually
				// seen: the coverage recorded by view/edit/write (full read plus
				// content hash), or the same bytes injected as project context in
				// the system prompt. See guardWrite.
				if readErr == nil {
					if rejection, rejected := guardWrite(ctx, filetracker, sessionID, filePath, workingDir, fileInfo, currentBytes, params.Overwrite, injectedHash); rejected {
						return rejection, nil
					}
				} else {
					// The current bytes could not be read, so nothing can be
					// verified: keep the previous read-record + mtime behaviour.
					lastRead := filetracker.LastReadTime(ctx, sessionID, filePath)
					if lastRead.IsZero() {
						return mustReadWriteRejection(ctx, filetracker, sessionID, filePath, workingDir, ""), nil
					}
					if stale := detectStaleRead(fileInfo, lastRead); stale.changed {
						return staleReadWriteRejection(ctx, filetracker, sessionID, filePath, workingDir, stale, ""), nil
					}
				}
			} else if !os.IsNotExist(err) {
				return fantasy.ToolResponse{}, fmt.Errorf("error checking file: %w", err)
			}

			dir := filepath.Dir(filePath)
			if err = os.MkdirAll(dir, 0o755); err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error creating directory: %w", err)
			}

			oldContent := ""
			if fileInfo != nil && !fileInfo.IsDir() {
				oldBytes, readErr := os.ReadFile(filePath)
				if readErr == nil {
					oldContent = string(oldBytes)
				}
			}

			diff, additions, removals := diff.GenerateDiff(
				oldContent,
				params.Content,
				strings.TrimPrefix(filePath, workingDir),
			)

			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   sessionID,
					Path:        fsext.PathOrPrefix(filePath, workingDir),
					ToolCallID:  call.ID,
					ToolName:    WriteToolName,
					Action:      "write",
					Description: fmt.Sprintf("Create file %s", filePath),
					Params: WritePermissionsParams{
						FilePath:   filePath,
						OldContent: oldContent,
						NewContent: params.Content,
					},
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				resp := NewPermissionDeniedResponse()
				resp = fantasy.WithResponseMetadata(resp, WriteResponseMetadata{
					Diff:      diff,
					Additions: additions,
					Removals:  removals,
				})
				return resp, nil
			}

			err = os.WriteFile(filePath, []byte(params.Content), 0o644)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error writing file: %w", err)
			}

			// Check if file exists in history
			file, err := files.GetByPathAndSession(ctx, filePath, sessionID)
			if err != nil {
				_, err = files.Create(ctx, sessionID, filePath, oldContent)
				if err != nil {
					// Log error but don't fail the operation
					return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
				}
			}
			if file.Content != oldContent {
				// User manually changed the content; store an intermediate version
				_, err = files.CreateVersion(ctx, sessionID, filePath, oldContent)
				if err != nil {
					slog.Error("Error creating file history version", "error", err)
				}
			}
			// Store the new version
			_, err = files.CreateVersion(ctx, sessionID, filePath, params.Content)
			if err != nil {
				slog.Error("Error creating file history version", "error", err)
			}

			// The tool just wrote the whole file, so the session has seen all of
			// it: record the new bytes as coverage for a later overwrite.
			filetracker.RecordReadCoverage(ctx, sessionID, filePath, contentHashString(params.Content), true)

			result := fmt.Sprintf("File successfully written: %s", filePath)
			result = fmt.Sprintf("<result>\n%s\n</result>", result)
			// parallelNote was captured before this write replaced the tracker
			// mark (see filetracker.RecordWrite below).
			result += parallelNote
			filetracker.RecordWrite(sessionID, filePath)
			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(result),
				WriteResponseMetadata{
					Diff:      diff,
					Additions: additions,
					Removals:  removals,
				},
			), nil
		},
	)
}

// guardWrite is the write-tool half of the read guard. write replaces the
// whole file, so there is no anchor to verify; what makes an overwrite safe is
// the evidence that the model has seen the bytes it is replacing:
//
//   - the session read the whole file and the content hash still matches what
//     was recorded (a full view, or the tool's own previous write);
//   - or the same bytes are injected as project context in the system prompt
//     (prompt.processFile reads those files in full);
//   - or the file cannot be shown in full at all and the caller passed the
//     explicit overwrite flag (the only escape hatch for such files);
//   - or no coverage exists at all (server restart, a read recorded by a tool
//     that predates coverage) and the old read-record + mtime rule passes.
//
// A partial read of a file view can render completely is refused: replacing
// the whole file would discard content the model never saw. It reports
// rejected = true with the response to return.
func guardWrite(
	ctx context.Context,
	ft filetracker.Service,
	sessionID, path, workingDir string,
	info os.FileInfo,
	currentBytes []byte,
	overwrite bool,
	injectedHash func(path string) (string, bool),
) (fantasy.ToolResponse, bool) {
	current, _ := fsext.ToUnixLineEndings(string(currentBytes))
	hash := contentHash(currentBytes)

	if injectedHash != nil {
		if injected, ok := injectedHash(path); ok && injected == hash {
			ft.RecordReadCoverage(ctx, sessionID, path, hash, true)
			return fantasy.ToolResponse{}, false
		}
	}

	coverage, hasCoverage := ft.ReadCoverage(ctx, sessionID, path)
	lastRead := ft.LastReadTime(ctx, sessionID, path)

	// Bytes that are still exactly what the session read cannot be lost to the
	// overwrite, no matter what the clock says.
	if hasCoverage && coverage.Full && coverage.Hash == hash {
		return fantasy.ToolResponse{}, false
	}

	// Some files cannot be rendered in full (a section over MaxViewSize, a line
	// over MaxLineLength), so demanding full coverage would dead-end the tool.
	// Replacing one is allowed only on an explicit overwrite: the caller states
	// it means a whole-file replacement; a partial view alone is not enough.
	if !viewableInFull(info, currentBytes) {
		if overwrite {
			ft.RecordRead(ctx, sessionID, path)
			return fantasy.ToolResponse{}, false
		}
		return unviewableWriteRejection(path), true
	}

	if hasCoverage {
		if !coverage.Full {
			return partialCoverageWriteRejection(ctx, ft, sessionID, path, workingDir, current, hash), true
		}
		// Full coverage, bytes changed since: treat it as stale even when the
		// mtime did not move. The hash is the evidence; mtime was the guess.
		stale := detectStaleRead(info, lastRead)
		if !stale.changed {
			wroteAt := time.Time{}
			if info != nil {
				wroteAt = info.ModTime()
			}
			stale = staleRead{changed: true, modTime: wroteAt.Truncate(time.Second), lastRead: lastRead}
		}
		recordQuotedCoverage(ctx, ft, sessionID, path, workingDir, current, hash)
		return staleReadWriteRejection(ctx, ft, sessionID, path, workingDir, stale, current), true
	}

	if lastRead.IsZero() {
		recordQuotedCoverage(ctx, ft, sessionID, path, workingDir, current, hash)
		return mustReadWriteRejection(ctx, ft, sessionID, path, workingDir, current), true
	}
	if stale := detectStaleRead(info, lastRead); stale.changed {
		recordQuotedCoverage(ctx, ft, sessionID, path, workingDir, current, hash)
		return staleReadWriteRejection(ctx, ft, sessionID, path, workingDir, stale, current), true
	}
	return fantasy.ToolResponse{}, false
}

// viewableInFull reports whether view can render the whole file: its sections
// fit MaxViewSize and no line exceeds MaxLineLength.
func viewableInFull(info os.FileInfo, content []byte) bool {
	if info != nil && info.Size() > MaxViewSize {
		return false
	}
	return !hasOverlongLine(content)
}

// unviewableWriteRejection refuses an overwrite of a file view cannot show in
// full. The model has no way to read every byte, so the only correct recovery
// is an explicit overwrite confirmation (or surgical edits).
func unviewableWriteRejection(path string) fantasy.ToolResponse {
	return fantasy.NewTextErrorResponse(fmt.Sprintf(
		"%sfile %s cannot be shown in full by view (larger than %d KB, or a line exceeds %d characters), so its current content cannot be fully verified; write replaces the whole file and there is no old_string to verify, so the write was NOT applied. If a whole-file replacement is intended, call write again with overwrite=true; otherwise inspect the regions you need with view (offset/limit) and use edit or multiedit.",
		mustReadPrefix, path, MaxViewSize/1024, MaxLineLength,
	))
}

// recordQuotedCoverage mirrors readGuardRejection's contract: when a refusal
// quotes the complete current file, the model has now seen every byte, so the
// retry must not be refused by the same check again. Outside the working
// directory the bytes are withheld and nothing is recorded, exactly as there.
func recordQuotedCoverage(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir, content, hash string) {
	if content == "" || hash == "" || !mayQuoteContent(path, workingDir) {
		return
	}
	if fileContentSnippet(content) != content {
		return
	}
	ft.RecordReadCoverage(ctx, sessionID, path, hash, true)
}

// partialCoverageWriteRejection refuses an overwrite after a read that covered
// only part of the file. A small file is quoted in full and recorded as
// covered so the retry lands; a larger one gets the exact view call that would
// cover it.
func partialCoverageWriteRejection(ctx context.Context, ft filetracker.Service, sessionID, path, workingDir, content, hash string) fantasy.ToolResponse {
	lead := fmt.Sprintf(
		"%sfile %s: this session has viewed only part of it, so its current content is not fully verified; write replaces the whole file and there is no old_string to verify, so the write was NOT applied.",
		mustReadPrefix, path,
	)
	if mayQuoteContent(path, workingDir) && content != "" && fileContentSnippet(content) == content {
		ft.RecordReadCoverage(ctx, sessionID, path, hash, true)
		return fantasy.NewTextErrorResponse(lead + fmt.Sprintf(
			"\n\n<actual_file_content>\n%s\n</actual_file_content>\n\nThe complete current file is shown above: no separate view is needed — retry against it.",
			content,
		))
	}
	lines := 0
	if content != "" {
		lines = strings.Count(content, "\n") + 1
	}
	return fantasy.NewTextErrorResponse(lead + fmt.Sprintf(
		"\n\nCall view with file_path=%q and limit=%d (no offset) to see the whole file, then retry.",
		path, lines,
	))
}
