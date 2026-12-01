package tools

import (
	"bufio"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	"github.com/tigerAgent/tigerAgent/internal/filetracker"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
	"github.com/tigerAgent/tigerAgent/internal/skills"
	"github.com/tigerAgent/tigerAgent/internal/vision"
)

//go:embed view.md.tpl
var viewDescriptionTmpl []byte

var viewDescriptionTpl = template.Must(
	template.New("viewDescription").
		Parse(string(viewDescriptionTmpl)),
)

type viewDescriptionData struct {
	DefaultReadLimit int
	MaxViewSizeKB    int
}

func viewDescription() string {
	return renderTemplate(viewDescriptionTpl, viewDescriptionData{
		DefaultReadLimit: DefaultReadLimit,
		MaxViewSizeKB:    MaxViewSize / 1024,
	})
}

type ViewParams struct {
	FilePath string `json:"file_path" description:"The path to the file to read"`
	Offset   int    `json:"offset,omitempty" description:"The line number to start reading from (0-based)"`
	Limit    int    `json:"limit,omitempty" description:"The number of lines to read (defaults to 200)"`
}

type ViewPermissionsParams struct {
	FilePath string `json:"file_path"`
	Offset   int    `json:"offset"`
	Limit    int    `json:"limit"`
}

type ViewResourceType string

const (
	ViewResourceUnset ViewResourceType = ""
	ViewResourceSkill ViewResourceType = "skill"
)

type ViewResponseMetadata struct {
	FilePath            string           `json:"file_path"`
	Content             string           `json:"content"`
	ResourceType        ViewResourceType `json:"resource_type,omitempty"`
	ResourceName        string           `json:"resource_name,omitempty"`
	ResourceDescription string           `json:"resource_description,omitempty"`
}

const (
	ViewToolName     = "view"
	MaxViewSize      = 200 * 1024 // 200KB
	DefaultReadLimit = 200
	MaxLineLength    = 2000
)

type contentTooLargeError struct {
	Size int
	Max  int
}

func (e contentTooLargeError) Error() string {
	return fmt.Sprintf("content section is too large (%d bytes). Maximum size is %d bytes", e.Size, e.Max)
}

// imageViewResponse hands an image file to the model, splitting on the main
// model's capabilities the same way attachment ingest does:
//
//   - vision-capable main model: return the raw bytes as a media tool result;
//     the agent loop converts it into a user message file part for providers
//     that reject media inside tool results.
//   - text-only main model: describe the image through the vision bridge and
//     return that text, so the turn does not burn itself on an image part the
//     model cannot decode.
func imageViewResponse(
	ctx context.Context,
	supportsImages bool,
	describeImage ImageDescriber,
	targetPath, mime string,
	size int64,
) (fantasy.ToolResponse, error) {
	if size > vision.MaxImageBytes {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("Image file is too large (%d bytes). Maximum size is %d bytes",
			size, vision.MaxImageBytes)), nil
	}

	if supportsImages {
		data, readErr := os.ReadFile(targetPath)
		if readErr != nil {
			return fantasy.ToolResponse{}, fmt.Errorf("error reading image: %w", readErr)
		}
		// Trust the bytes over the extension: providers that validate the media
		// type against the base64 magic (e.g. Anthropic) reject a .png holding
		// JPEG data with a 400.
		sniffed := sniffImageMimeType(data, mime)
		// The text part is not decoration: the tool-role message on the wire
		// must carry some content, and several providers reject an empty one.
		return fantasy.ToolResponse{
			Type:      "image",
			Content:   fmt.Sprintf("Image %s (%s) attached below.", filepath.ToSlash(targetPath), sniffed),
			Data:      data,
			MediaType: sniffed,
		}, nil
	}

	if describeImage == nil {
		describeImage = func(ctx context.Context, path, hint string) (string, error) {
			return vision.Describe(ctx, nil, path, hint)
		}
	}

	description, describeErr := describeImage(ctx, targetPath, "")
	if describeErr != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Image cannot be read as text: the active model does not support images and the vision bridge failed: %s",
			describeErr.Error())), nil
	}

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse("<file>\n"+description+"\n</file>\n"),
		ViewResponseMetadata{FilePath: targetPath, Content: description},
	), nil
}

// ImageDescriber turns an image file into text for models that cannot consume
// image bytes themselves (the vision bridge).
type ImageDescriber func(ctx context.Context, imagePath, hint string) (string, error)

func NewViewTool(
	permissions permission.Service,
	filetracker filetracker.Service,
	skillTracker *skills.Tracker,
	workingDir string,
	supportsImages bool,
	describeImage ImageDescriber,
	skillsPaths ...string,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		ViewToolName,
		viewDescription(),
		func(ctx context.Context, params ViewParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			// Handle builtin skill files (tigerAgent: prefix).
			if strings.HasPrefix(params.FilePath, skills.BuiltinPrefix) {
				resp, err := readBuiltinFile(params, skillTracker)
				return resp, err
			}

			// Handle relative paths
			filePath := filepathext.SmartJoin(workingDir, params.FilePath)

			// Check if file is outside working directory and request permission if needed
			absWorkingDir, err := filepath.Abs(workingDir)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error resolving working directory: %w", err)
			}
			absWorkingDir = resolveForContainment(absWorkingDir)

			absFilePath, err := filepath.Abs(filePath)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error resolving file path: %w", err)
			}

			// Compare resolved paths: a symlink inside the working directory
			// that points outside it is a lexical child but a real escape, and
			// reading through it must still ask for permission.
			resolvedFilePath := resolveForContainment(absFilePath)
			relPath, err := filepath.Rel(absWorkingDir, resolvedFilePath)
			isOutsideWorkDir := err != nil ||
				relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator))
			isSkillFile := isInSkillsPath(absFilePath, skillsPaths)

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for accessing files outside working directory")
			}

			// Request permission for files outside working directory, unless it's a skill file.
			if isOutsideWorkDir && !isSkillFile {
				granted, permReqErr := permissions.Request(
					ctx,
					permission.CreatePermissionRequest{
						SessionID:   sessionID,
						Path:        absFilePath,
						ToolCallID:  call.ID,
						ToolName:    ViewToolName,
						Action:      "read",
						Description: fmt.Sprintf("Read file outside working directory: %s", absFilePath),
						Params:      ViewPermissionsParams(params),
					},
				)
				if permReqErr != nil {
					return fantasy.ToolResponse{}, permReqErr
				}
				if !granted {
					return NewPermissionDeniedResponse(), nil
				}
			}

			// readVerifiedFile reads an already-existing file and returns its
			// rendered content. The optional note is prepended when we
			// auto-corrected a wrong path, so the model understands why
			// different content appeared.
			readVerifiedFile := func(targetPath, note string) (fantasy.ToolResponse, error) {
				fi, statErr := os.Stat(targetPath)
				if statErr != nil {
					return fantasy.ToolResponse{}, fmt.Errorf("error accessing file: %w", statErr)
				}
				if fi.IsDir() {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Path is a directory, not a file: %s", targetPath)), nil
				}

				limit := params.Limit
				if limit <= 0 {
					if isSkillFile {
						limit = 1000000
					} else {
						limit = DefaultReadLimit
					}
				}

				isSupportedImage, imageMime := getImageMimeType(targetPath)
				if isSupportedImage {
					return imageViewResponse(ctx, supportsImages, describeImage, targetPath, imageMime, fi.Size())
				}

				maxContentSize := MaxViewSize
				if isSkillFile {
					maxContentSize = 0
				}
				read, readErr := readTextFileHashed(targetPath, params.Offset, limit, maxContentSize)
				if readErr != nil {
					var tooLarge contentTooLargeError
					if errors.As(readErr, &tooLarge) {
						return fantasy.NewTextErrorResponse(fmt.Sprintf("Content section is too large (%d bytes). Maximum size is %d bytes",
							tooLarge.Size, tooLarge.Max)), nil
					}
					return fantasy.ToolResponse{}, fmt.Errorf("error reading file: %w", readErr)
				}
				content, hasMore := read.Content, read.HasMore
				if !utf8.ValidString(content) {
					return fantasy.NewTextErrorResponse("File content is not valid UTF-8"), nil
				}

				output := note + "<file>\n"
				output += addLineNumbers(content, params.Offset+1)
				if hasMore {
					output += fmt.Sprintf("\n\n(File has more lines. Use 'offset' parameter to read beyond line %d)",
						params.Offset+len(strings.Split(content, "\n")))
				}
				output += "\n</file>\n"
				// full coverage is what authorises a later whole-file overwrite:
				// offset 0, every line rendered without clipping, no size cap hit
				// (the cap returns above). A clipped offset/limit or an overlong
				// line leaves Full false on purpose: the model has not seen those
				// bytes, so a whole-file write needs an explicit overwrite.
				full := params.Offset == 0 && !hasMore && !read.Clipped
				hash := ""
				if full {
					hash = read.Hash
				}
				filetracker.RecordReadCoverage(ctx, sessionID, targetPath, hash, full)

				meta := ViewResponseMetadata{
					FilePath: targetPath,
					Content:  content,
				}
				if isSkillFile {
					if skill, sErr := skills.Parse(targetPath); sErr == nil {
						meta.ResourceType = ViewResourceSkill
						meta.ResourceName = skill.Name
						meta.ResourceDescription = skill.Description
						skillTracker.MarkLoaded(skill.Name)
					}
				}
				return fantasy.WithResponseMetadata(
					fantasy.NewTextResponse(output),
					meta,
				), nil
			}

			// closestFile returns the single best real file in the same
			// directory as the (missing) target, ranked by edit distance. It
			// is used to auto-correct plausible-but-wrong filenames that weak
			// local models sometimes guess (e.g. "sesion.go" -> "session.go").
			closestFile := func() (string, bool) {
				dir := filepath.Dir(filePath)
				base := filepath.Base(filePath)
				want := strings.TrimSuffix(strings.ToLower(base), filepath.Ext(base))
				entries, readErr := os.ReadDir(dir)
				if readErr != nil {
					return "", false
				}
				threshold := 3
				if len(entries) <= 10 {
					threshold = 4
				}
				best := ""
				bestDist := 0
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					got := strings.TrimSuffix(strings.ToLower(e.Name()), filepath.Ext(e.Name()))
					if d := levenshtein(want, got); d > 0 && d <= threshold && (best == "" || d < bestDist) {
						best = filepath.Join(dir, e.Name())
						bestDist = d
					}
				}
				return best, best != ""
			}

			// Check if file exists
			fileInfo, err := os.Stat(filePath)
			if err != nil {
				if os.IsNotExist(err) {
					// Auto-correct: a weak model guessed a wrong-but-similar
					// filename. Read the closest real file directly so the
					// agent keeps making progress instead of dead-ending on a
					// "File not found" error.
					if corrected, ok := closestFile(); ok {
						note := fmt.Sprintf("Note: the requested path %q does not exist. The closest file in that directory is %q; its contents are shown below.\n\n", filePath, corrected)
						if resp, rerr := readVerifiedFile(corrected, note); rerr == nil {
							return resp, nil
						}
					}
					dir := filepath.Dir(filePath)
					base := filepath.Base(filePath)

					dirEntries, dirErr := os.ReadDir(dir)
					if dirErr == nil {
						// 1) Substring match (existing behaviour).
						var suggestions []string
						for _, entry := range dirEntries {
							name := entry.Name()
							if strings.Contains(strings.ToLower(name), strings.ToLower(base)) ||
								strings.Contains(strings.ToLower(base), strings.ToLower(name)) {
								suggestions = append(suggestions, filepath.Join(dir, name))
								if len(suggestions) >= 3 {
									break
								}
							}
						}

						// 2) Fuzzy match: weak local models often guess a
						//    plausible-but-wrong filename (e.g. lsp.go vs
						//    client.go, service.go vs session.go). Rank the
						//    directory's files by edit distance and offer the
						//    closest few so the model can self-correct.
						if len(suggestions) == 0 {
							want := strings.TrimSuffix(strings.ToLower(base), filepath.Ext(base))
							type cand struct {
								path string
								dist int
							}
							var cands []cand
							for _, entry := range dirEntries {
								if entry.IsDir() {
									continue
								}
								name := entry.Name()
								got := strings.TrimSuffix(strings.ToLower(name), filepath.Ext(name))
								if d := levenshtein(want, got); d > 0 && d <= 4 {
									cands = append(cands, cand{filepath.Join(dir, name), d})
								}
							}
							slices.SortFunc(cands, func(a, b cand) int { return a.dist - b.dist })
							for _, c := range cands {
								suggestions = append(suggestions, c.path)
								if len(suggestions) >= 3 {
									break
								}
							}
						}

						if len(suggestions) > 0 {
							return fantasy.NewTextErrorResponse(fmt.Sprintf("File not found: %s\n\nDid you mean one of these?\n%s",
								filePath, strings.Join(suggestions, "\n"))), nil
						}

						// 3) Last resort: list the real files in that directory
						//    so the model can see the actual names and retry
						//    with the correct path.
						var names []string
						for _, entry := range dirEntries {
							names = append(names, entry.Name())
						}
						if len(names) > 0 {
							return fantasy.NewTextErrorResponse(fmt.Sprintf("File not found: %s\n\nFiles actually present in %s:\n%s",
								filePath, dir, strings.Join(names, "\n"))), nil
						}
					}

					return fantasy.NewTextErrorResponse(fmt.Sprintf("File not found: %s", filePath)), nil
				}
				return fantasy.ToolResponse{}, fmt.Errorf("error accessing file: %w", err)
			}

			// Check if it's a directory
			if fileInfo.IsDir() {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Path is a directory, not a file: %s", filePath)), nil
			}

			// Set default limit if not provided (no limit for SKILL.md files)
			if params.Limit <= 0 {
				if isSkillFile {
					params.Limit = 1000000 // Effectively no limit for skill files
				} else {
					params.Limit = DefaultReadLimit
				}
			}

			isSupportedImage, imageMime := getImageMimeType(filePath)
			if isSupportedImage {
				return imageViewResponse(ctx, supportsImages, describeImage, filePath, imageMime, fileInfo.Size())
			}

			// Read the file content
			maxContentSize := MaxViewSize
			if isSkillFile {
				maxContentSize = 0
			}
			read, err := readTextFileHashed(filePath, params.Offset, params.Limit, maxContentSize)
			if err != nil {
				var tooLarge contentTooLargeError
				if errors.As(err, &tooLarge) {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Content section is too large (%d bytes). Maximum size is %d bytes",
						tooLarge.Size, tooLarge.Max)), nil
				}
				return fantasy.ToolResponse{}, fmt.Errorf("error reading file: %w", err)
			}
			content, hasMore := read.Content, read.HasMore
			if !utf8.ValidString(content) {
				// 错误矩阵 #4：非 UTF-8 文本 → 分类提示（图片已在上方单独处理）
				return fantasy.NewTextErrorResponse("File content is not valid UTF-8 text and cannot be read with view: this binary format is not supported. Tell the user it cannot be read as text."), nil
			}

			output := "<file>\n"
			output += addLineNumbers(content, params.Offset+1)

			if hasMore {
				output += fmt.Sprintf("\n\n(File has more lines. Use 'offset' parameter to read beyond line %d)",
					params.Offset+len(strings.Split(content, "\n")))
			}
			output += "\n</file>\n"
			full := params.Offset == 0 && !hasMore && !read.Clipped
			hash := ""
			if full {
				hash = read.Hash
			}
			filetracker.RecordReadCoverage(ctx, sessionID, filePath, hash, full)

			meta := ViewResponseMetadata{
				FilePath: filePath,
				Content:  content,
			}
			if isSkillFile {
				if skill, err := skills.Parse(filePath); err == nil {
					meta.ResourceType = ViewResourceSkill
					meta.ResourceName = skill.Name
					meta.ResourceDescription = skill.Description
					skillTracker.MarkLoaded(skill.Name)
				}
			}

			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(output),
				meta,
			), nil
		},
	)
}

// levenshtein returns the edit distance between two strings. It is used to
// suggest the closest real filename when a (weak) local model guesses a
// wrong-but-plausible one, so the agentic loop can self-correct path typos.
func levenshtein(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min3(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[lb]
}

func min3(a, b, c int) int {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}

func addLineNumbers(content string, startLine int) string {
	if content == "" {
		return ""
	}

	lines := strings.Split(content, "\n")

	var result []string
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")

		lineNum := i + startLine
		numStr := fmt.Sprintf("%d", lineNum)

		if len(numStr) >= 6 {
			result = append(result, fmt.Sprintf("%s|%s", numStr, line))
		} else {
			paddedNum := fmt.Sprintf("%6s", numStr)
			result = append(result, fmt.Sprintf("%s|%s", paddedNum, line))
		}
	}

	return strings.Join(result, "\n")
}

func readTextFile(filePath string, offset, limit, maxContentSize int) (string, bool, error) {
	read, err := readTextFileHashed(filePath, offset, limit, maxContentSize)
	return read.Content, read.HasMore, err
}

// textFileRead is one text read: the rendered content, whether more lines were
// left over, the SHA-256 of the bytes read, and whether any line had to be
// clipped at MaxLineLength.
//
// Hash is only set for a read from the start of the file that reached EOF; then
// it covers every byte as it was at read time, which is what the write guard
// compares before an overwrite. Clipped reports that a line was shortened for
// display, so the read did not show every byte even though it reached EOF.
type textFileRead struct {
	Content string
	HasMore bool
	Hash    string
	Clipped bool
}

func readTextFileHashed(filePath string, offset, limit, maxContentSize int) (textFileRead, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return textFileRead{}, err
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	sum := sha256.New()
	hashing := offset == 0
	skipped := 0
	for skipped < offset {
		_, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				return textFileRead{}, nil
			}
			return textFileRead{}, err
		}
		skipped++
	}

	lines := make([]string, 0, min(limit, DefaultReadLimit))
	contentSize := 0
	clipped := false

	for len(lines) < limit {
		lineText, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return textFileRead{}, err
		}
		if hashing {
			sum.Write([]byte(lineText))
		}
		lineText = strings.TrimSuffix(lineText, "\n")
		lineText = strings.TrimSuffix(lineText, "\r")
		if len(lineText) > MaxLineLength {
			// Truncate at a rune boundary to avoid splitting
			// multi-byte characters.
			lineText = strings.ToValidUTF8(lineText[:MaxLineLength], "") + "..."
			clipped = true
		}
		projectedSize := contentSize + len(lineText)
		if len(lines) > 0 {
			projectedSize++
		}
		if maxContentSize > 0 && projectedSize > maxContentSize {
			return textFileRead{}, contentTooLargeError{Size: projectedSize, Max: maxContentSize}
		}
		contentSize = projectedSize
		lines = append(lines, lineText)
		if err == io.EOF {
			break
		}
	}

	// Peek one more line only when we filled the limit.
	hasMore := false
	if len(lines) == limit {
		lineText, peekErr := reader.ReadString('\n')
		if hashing {
			sum.Write([]byte(lineText))
		}
		hasMore = len(lineText) > 0 || peekErr == nil
	}

	read := textFileRead{Content: strings.Join(lines, "\n"), HasMore: hasMore, Clipped: clipped}
	if hashing && !hasMore {
		read.Hash = hex.EncodeToString(sum.Sum(nil))
	}
	return read, nil
}

func getImageMimeType(filePath string) (bool, string) {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".jpg", ".jpeg":
		return true, "image/jpeg"
	case ".png":
		return true, "image/png"
	case ".gif":
		return true, "image/gif"
	case ".webp":
		return true, "image/webp"
	case ".bmp":
		return true, "image/bmp"
	default:
		return false, ""
	}
}

// sniffImageMimeType returns the content-sniffed MIME type when it identifies
// a supported image format. Otherwise it returns the provided fallback, which
// is usually the extension-derived type. Providers that validate the image
// media type against the base64 magic bytes (e.g. Anthropic) reject mismatched
// requests with a 400, so trusting the filename alone is unsafe.
func sniffImageMimeType(data []byte, fallback string) string {
	sniffed := http.DetectContentType(data)
	// http.DetectContentType may return the MIME with a ";" parameter
	// (e.g. "image/svg+xml; charset=utf-8") although current image sniffers
	// return bare types; strip defensively.
	if i := strings.IndexByte(sniffed, ';'); i >= 0 {
		sniffed = strings.TrimSpace(sniffed[:i])
	}
	switch sniffed {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return sniffed
	}
	return fallback
}

// resolveForContainment resolves symlinks in p so a workspace containment
// check compares real locations instead of lexical ones. When p itself does
// not exist yet (or is a broken link) the containing directory is resolved
// instead, which is enough to catch a symlinked parent that escapes.
func resolveForContainment(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	dir, base := filepath.Split(p)
	if dir == "" {
		return p
	}
	if resolvedDir, err := filepath.EvalSymlinks(filepath.Clean(dir)); err == nil {
		return filepath.Join(resolvedDir, base)
	}
	return p
}

// isInSkillsPath checks if filePath is within any of the configured skills
// directories. Returns true for files that can be read without permission
// prompts and without size limits.
//
// Note that symlinks are resolved to prevent path traversal attacks via
// symbolic links.
func isInSkillsPath(filePath string, skillsPaths []string) bool {
	if len(skillsPaths) == 0 {
		return false
	}

	absFilePath, err := filepath.Abs(filePath)
	if err != nil {
		return false
	}

	evalFilePath, err := filepath.EvalSymlinks(absFilePath)
	if err != nil {
		return false
	}

	for _, skillsPath := range skillsPaths {
		absSkillsPath, err := filepath.Abs(skillsPath)
		if err != nil {
			continue
		}

		evalSkillsPath, err := filepath.EvalSymlinks(absSkillsPath)
		if err != nil {
			continue
		}

		relPath, err := filepath.Rel(evalSkillsPath, evalFilePath)
		if err == nil && !strings.HasPrefix(relPath, "..") {
			return true
		}
	}

	return false
}

// readBuiltinFile reads a file from the embedded builtin skills filesystem.
func readBuiltinFile(params ViewParams, skillTracker *skills.Tracker) (fantasy.ToolResponse, error) {
	embeddedPath := "builtin/" + strings.TrimPrefix(params.FilePath, skills.BuiltinPrefix)
	builtinFS := skills.BuiltinFS()

	data, err := fs.ReadFile(builtinFS, embeddedPath)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("Builtin file not found: %s", params.FilePath)), nil
	}

	content := string(data)
	if !utf8.ValidString(content) {
		return fantasy.NewTextErrorResponse("File content is not valid UTF-8"), nil
	}

	limit := params.Limit
	if limit <= 0 {
		limit = 1000000 // Effectively no limit for skill files.
	}

	lines := strings.Split(content, "\n")
	offset := max(0, min(params.Offset, len(lines)))
	lines = lines[offset:]

	hasMore := len(lines) > limit
	if hasMore {
		lines = lines[:limit]
	}

	output := "<file>\n"
	output += addLineNumbers(strings.Join(lines, "\n"), offset+1)
	if hasMore {
		output += fmt.Sprintf("\n\n(File has more lines. Use 'offset' parameter to read beyond line %d)",
			offset+len(lines))
	}
	output += "\n</file>\n"

	meta := ViewResponseMetadata{
		FilePath: params.FilePath,
		Content:  strings.Join(lines, "\n"),
	}
	if skill, err := skills.ParseContent(data); err == nil {
		meta.ResourceType = ViewResourceSkill
		meta.ResourceName = skill.Name
		meta.ResourceDescription = skill.Description
		skillTracker.MarkLoaded(skill.Name)
	}

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(output),
		meta,
	), nil
}
