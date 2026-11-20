package server

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tigerAgent/tigerAgent/internal/backend"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

const (
	// workspaceDirMaxEntries mirrors /v1/fs/list: one directory page is
	// capped so a pathological folder cannot flood the IPC pipe.
	workspaceDirMaxEntries = 2000

	defaultFileMaxBytes = 1 << 20
	minFileMaxBytes     = 4096
	maxFileMaxBytes     = 8 << 20
)

// handleGetWorkspaceFiles lists one directory of a workspace. The path is
// workspace relative; the response always echoes logical paths so the file
// tree keys never jump to a resolved target.
//
//	@Summary		List workspace directory
//	@Tags			files
//	@Produce		json
//	@Param			id			path		string	true	"Workspace ID"
//	@Param			path		query		string	false	"Workspace relative directory (default root)"
//	@Param			show_hidden	query		string	false	"Set 0 to filter dot entries (default 1)"
//	@Success		200			{object}	proto.DirListing
//	@Failure		400			{object}	proto.Error
//	@Failure		403			{object}	proto.Error
//	@Failure		404			{object}	proto.Error
//	@Router			/workspaces/{id}/files [get]
func (c *controllerV1) handleGetWorkspaceFiles(w http.ResponseWriter, r *http.Request) {
	ws, err := c.backend.GetWorkspace(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
		return
	}
	if stat, statErr := os.Stat(root); statErr != nil || !stat.IsDir() {
		jsonError(w, http.StatusNotFound, "项目目录不存在")
		return
	}

	relPath := r.URL.Query().Get("path")
	if relPath == "." {
		relPath = ""
	}
	dirAbs, err := backend.ResolveWorkspacePath(root, relPath)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	logicalDir, err := backend.CleanWorkspaceRel(relPath)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	entries, err := os.ReadDir(dirAbs)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "读取目录失败: "+err.Error())
		return
	}

	showHidden := r.URL.Query().Get("show_hidden") != "0"
	out := make([]proto.DirEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if backend.IsDotGitName(name) {
			continue
		}
		hidden := strings.HasPrefix(name, ".")
		if hidden && !showHidden {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		item := proto.DirEntry{
			Name:    name,
			Path:    backend.JoinLogicalPath(logicalDir, name),
			IsDir:   entry.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
			Symlink: entry.Type()&os.ModeSymlink != 0,
			Hidden:  hidden,
		}
		if item.Symlink {
			target, linkErr := filepath.EvalSymlinks(filepath.Join(dirAbs, name))
			switch {
			case linkErr != nil:
				item.External = true
			case !backend.PathWithin(target, root):
				item.External = true
			default:
				if targetInfo, err := os.Stat(target); err == nil {
					item.IsDir = targetInfo.IsDir()
					item.Size = targetInfo.Size()
					item.ModTime = targetInfo.ModTime().Unix()
				}
			}
		}
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].Name < out[j].Name
	})
	truncated := false
	if len(out) > workspaceDirMaxEntries {
		out = out[:workspaceDirMaxEntries]
		truncated = true
	}
	jsonEncode(w, proto.DirListing{Path: logicalDir, Entries: out, Truncated: truncated})
}

// handleGetWorkspaceFileContent reads a text file of a workspace. Binary
// files (invalid UTF-8, same rule as the agent view tool) return
// binary=true with empty content.
//
//	@Summary		Read workspace file
//	@Tags			files
//	@Produce		json
//	@Param			id			path		string	true	"Workspace ID"
//	@Param			path		query		string	true	"Workspace relative file path"
//	@Param			max_bytes	query		int		false	"Read limit (default 1 MiB, 4 KiB..8 MiB)"
//	@Success		200			{object}	proto.FileContent
//	@Failure		400			{object}	proto.Error
//	@Failure		403			{object}	proto.Error
//	@Failure		404			{object}	proto.Error
//	@Router			/workspaces/{id}/files/content [get]
func (c *controllerV1) handleGetWorkspaceFileContent(w http.ResponseWriter, r *http.Request) {
	ws, err := c.backend.GetWorkspace(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	relPath := r.URL.Query().Get("path")
	if strings.TrimSpace(relPath) == "" {
		jsonError(w, http.StatusBadRequest, "缺少 path 参数")
		return
	}
	maxBytes := defaultFileMaxBytes
	if raw := r.URL.Query().Get("max_bytes"); raw != "" {
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil {
			jsonError(w, http.StatusBadRequest, "max_bytes 非法")
			return
		}
		maxBytes = n
		if maxBytes < minFileMaxBytes {
			maxBytes = minFileMaxBytes
		}
		if maxBytes > maxFileMaxBytes {
			maxBytes = maxFileMaxBytes
		}
	}

	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
		return
	}
	cleaned, err := backend.CleanWorkspaceRel(relPath)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	abs, err := backend.ResolveWorkspacePath(root, cleaned)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			jsonError(w, http.StatusNotFound, "文件不存在")
			return
		}
		jsonError(w, http.StatusBadRequest, "读取文件失败: "+err.Error())
		return
	}
	if info.IsDir() {
		jsonError(w, http.StatusBadRequest, "目标是目录")
		return
	}

	file, err := os.Open(abs)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "读取文件失败: "+err.Error())
		return
	}
	defer file.Close()

	buf := make([]byte, maxBytes+1)
	n, readErr := io.ReadFull(file, buf)
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		jsonError(w, http.StatusBadRequest, "读取文件失败: "+readErr.Error())
		return
	}
	data := buf[:n]
	result := proto.FileContent{
		Path:    cleaned,
		Size:    info.Size(),
		ModTime: info.ModTime().Unix(),
	}
	result.Truncated = n > maxBytes
	if result.Truncated {
		data = data[:maxBytes]
		// The cut may split a multi-byte rune; back off to the last valid
		// boundary before deciding binary vs text, otherwise a perfectly
		// normal UTF-8 file would be misclassified as binary.
		data = validUTF8Prefix(data)
	}
	if !utf8.Valid(data) {
		result.Binary = true
		jsonEncode(w, result)
		return
	}
	result.Encoding = "utf-8"
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		result.Encoding = "utf-8-bom"
	}
	result.LineCount = bytes.Count(data, []byte("\n"))
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		result.LineCount++
	}
	result.Content = string(data)
	jsonEncode(w, result)
}

// handleGetWorkspaceFileRaw streams one workspace file as-is with an
// attachment disposition, backing the desktop client's "download to local"
// action. Unlike files/content there is no size cap and no UTF-8 check:
// the bytes must arrive intact, including binary and oversized files.
//
//	@Summary		Download workspace file
//	@Description	Raw file bytes as an attachment (no size cap, binary-safe).
//	@Tags			files
//	@Produce		octet-stream
//	@Param			id		path	string	true	"Workspace ID"
//	@Param			path	query	string	true	"Workspace relative file path"
//	@Success		200		{string}	string
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Router			/workspaces/{id}/files/raw [get]
func (c *controllerV1) handleGetWorkspaceFileRaw(w http.ResponseWriter, r *http.Request) {
	ws, err := c.backend.GetWorkspace(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	relPath := r.URL.Query().Get("path")
	if strings.TrimSpace(relPath) == "" {
		jsonError(w, http.StatusBadRequest, "缺少 path 参数")
		return
	}
	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
		return
	}
	cleaned, err := backend.CleanWorkspaceRel(relPath)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	abs, err := backend.ResolveWorkspacePath(root, cleaned)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			jsonError(w, http.StatusNotFound, "文件不存在")
			return
		}
		jsonError(w, http.StatusBadRequest, "读取文件失败: "+err.Error())
		return
	}
	if info.IsDir() {
		jsonError(w, http.StatusBadRequest, "目标是目录")
		return
	}
	file, err := os.Open(abs)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "读取文件失败: "+err.Error())
		return
	}
	defer file.Close()

	// cleaned is a slash-separated logical path; strip characters that
	// would break the quoted header value.
	name := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r < 0x20 {
			return -1
		}
		return r
	}, path.Base(cleaned))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

// validUTF8Prefix trims a byte slice that was cut in the middle of a
// multi-byte rune back to the last valid UTF-8 boundary.
func validUTF8Prefix(data []byte) []byte {
	for i := len(data); i > 0 && i > len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i-1]) {
			if utf8.Valid(data[:i]) {
				return data[:i]
			}
			return data[:i-1]
		}
	}
	return data
}
