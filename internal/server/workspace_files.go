package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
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
		if backend.IsDotGitName(name) || backend.IsProjectDataDirName(name) {
			// .git 是仓库内部；.tigerAgent 是 tigerAgent 自己的数据目录
			// （配置快照/会话库/撤销快照），两者都不进项目文件树。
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

// handlePostWorkspaceFileRename renames one file or directory in place
// (same parent directory, basename only). The workspace root cannot be
// renamed and `.git` names stay forbidden.
//
//	@Summary		Rename workspace entry
//	@Tags			files
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string					true	"Workspace ID"
//	@Param			request	body		proto.FileRenameRequest	true	"Relative path and new name"
//	@Success		200		{object}	proto.FileRenameResult
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		409		{object}	proto.Error
//	@Router			/workspaces/{id}/files/rename [post]
func (c *controllerV1) handlePostWorkspaceFileRename(w http.ResponseWriter, r *http.Request) {
	ws, err := c.backend.GetWorkspace(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	var req proto.FileRenameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "请求体格式非法")
		return
	}
	rel, err := backend.CleanWorkspaceRel(req.Path)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	if rel == "" {
		jsonError(w, http.StatusBadRequest, "不能重命名项目根目录")
		return
	}
	name := strings.TrimSpace(req.Name)
	if err := validateNewWorkspaceEntryName(name); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, backend.ErrPathOutsideWorkspace) {
			status = http.StatusForbidden
		}
		jsonError(w, status, err.Error())
		return
	}
	parent := ""
	if idx := strings.LastIndex(rel, "/"); idx >= 0 {
		parent = rel[:idx]
	}
	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
		return
	}
	// Resolve the parent (never the entry itself): renaming a symlink must
	// move the link, not its target.
	parentAbs, err := backend.ResolveWorkspacePath(root, parent)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	srcAbs := filepath.Join(parentAbs, path.Base(rel))
	srcInfo, err := os.Lstat(srcAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			jsonError(w, http.StatusNotFound, "文件或目录不存在")
			return
		}
		jsonError(w, http.StatusBadRequest, "读取目标失败: "+err.Error())
		return
	}
	dstRel := backend.JoinLogicalPath(parent, name)
	if dstRel == rel {
		jsonEncode(w, proto.FileRenameResult{Path: rel, Name: name})
		return
	}
	dstAbs := filepath.Join(parentAbs, name)
	if dstInfo, statErr := os.Lstat(dstAbs); statErr == nil {
		// A case-only rename on a case-insensitive filesystem stats the same
		// entry; anything else is a real collision.
		if !os.SameFile(srcInfo, dstInfo) {
			jsonError(w, http.StatusConflict, "同名文件或目录已存在")
			return
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		jsonError(w, http.StatusBadRequest, "读取目标位置失败: "+statErr.Error())
		return
	}
	if err := os.Rename(srcAbs, dstAbs); err != nil {
		jsonError(w, http.StatusBadRequest, "重命名失败: "+err.Error())
		return
	}
	jsonEncode(w, proto.FileRenameResult{Path: dstRel, Name: name})
}

// validateWorkspaceEntryName rejects names that cannot be a single path
// segment on the server host.
func validateWorkspaceEntryName(name string) error {
	switch name {
	case "":
		return errors.New("名称不能为空")
	case ".", "..":
		return errors.New("名称非法")
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return errors.New("名称不能包含路径分隔符")
	}
	for _, r := range name {
		if r < 0x20 {
			return errors.New("名称包含控制字符")
		}
	}
	if runtime.GOOS == "windows" {
		// Windows strips trailing dots/spaces and rejects these characters;
		// failing early gives a readable message instead of a raw os.Rename
		// error and avoids surprising normalization to another entry.
		if strings.ContainsAny(name, `<>:"|?*`) || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
			return errors.New("Windows 文件名不能包含 <>:\"|?*，也不能以点或空格结尾")
		}
	}
	return nil
}

// handlePutWorkspaceFileContent overwrites the text content of an existing
// workspace file. It is the write counterpart of files/content and keeps the
// original UTF-8 BOM when the file had one.
//
//	@Summary		Write workspace file content
//	@Tags			files
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string					true	"Workspace ID"
//	@Param			request	body		proto.FileWriteRequest	true	"Relative path and new content"
//	@Success		200		{object}	proto.FileWriteResult
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		409		{object}	proto.Error
//	@Router			/workspaces/{id}/files/content [put]
func (c *controllerV1) handlePutWorkspaceFileContent(w http.ResponseWriter, r *http.Request) {
	ws, err := c.backend.GetWorkspace(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(maxFileMaxBytes)*2+(1<<20))
	var req proto.FileWriteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "请求体格式非法")
		return
	}
	relPath := strings.TrimSpace(req.Path)
	if relPath == "" {
		jsonError(w, http.StatusBadRequest, "缺少 path 参数")
		return
	}
	cleaned, err := backend.CleanWorkspaceRel(relPath)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	if cleaned == "" {
		jsonError(w, http.StatusBadRequest, "目标是目录")
		return
	}
	if strings.ContainsRune(req.Content, 0) {
		jsonError(w, http.StatusBadRequest, "内容包含 NUL 字节，无法作为文本保存")
		return
	}
	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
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
	if !info.Mode().IsRegular() {
		jsonError(w, http.StatusBadRequest, "目标不是普通文件")
		return
	}
	if req.ExpectedMTime != nil && *req.ExpectedMTime != info.ModTime().Unix() {
		jsonError(w, http.StatusConflict, "文件已在服务端被修改，请刷新后重试")
		return
	}
	if req.ExpectedSize != nil && *req.ExpectedSize != info.Size() {
		jsonError(w, http.StatusConflict, "文件已在服务端被修改，请刷新后重试")
		return
	}
	data := []byte(req.Content)
	if bytes.HasPrefix(readFilePrefix(abs, 3), utf8BOMBytes) && !bytes.HasPrefix(data, utf8BOMBytes) {
		data = append(append([]byte(nil), utf8BOMBytes...), data...)
	}
	if len(data) > maxFileMaxBytes {
		jsonError(w, http.StatusBadRequest, "内容过大，最多 8 MiB")
		return
	}
	if err := writeFileAtomic(abs, data, info.Mode()); err != nil {
		jsonError(w, http.StatusBadRequest, "保存文件失败: "+err.Error())
		return
	}
	newInfo, err := os.Stat(abs)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "保存后读取文件失败: "+err.Error())
		return
	}
	jsonEncode(w, proto.FileWriteResult{Path: cleaned, Size: newInfo.Size(), ModTime: newInfo.ModTime().Unix()})
}

// handlePostWorkspaceFileDelete deletes one workspace entry. Directories are
// removed together with their whole subtree and the workspace root itself may
// be deleted (the client asks for it explicitly with an empty path). The entry
// is unlinked with Lstat semantics, so deleting a symlink removes the link and
// never its target.
//
//	@Summary		Delete workspace entry
//	@Description	Deletes a file, a directory subtree, or the workspace root.
//	@Tags			files
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string					true	"Workspace ID"
//	@Param			request	body		proto.FileDeleteRequest	true	"Relative path (empty = workspace root)"
//	@Success		200		{object}	proto.FileDeleteResult
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Router			/workspaces/{id}/files/delete [post]
func (c *controllerV1) handlePostWorkspaceFileDelete(w http.ResponseWriter, r *http.Request) {
	ws, err := c.backend.GetWorkspace(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	var req proto.FileDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "请求体格式非法")
		return
	}
	rel, err := backend.CleanWorkspaceRel(req.Path)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
		return
	}
	target := root
	if rel == "" {
		if err := guardWorkspaceRootDeletion(root); err != nil {
			jsonError(w, http.StatusForbidden, err.Error())
			return
		}
	} else {
		parent := ""
		if idx := strings.LastIndex(rel, "/"); idx >= 0 {
			parent = rel[:idx]
		}
		// Resolve the parent (never the entry itself): deleting a symlink
		// must unlink the link, not its target.
		parentAbs, err := backend.ResolveWorkspacePath(root, parent)
		if err != nil {
			jsonError(w, http.StatusForbidden, err.Error())
			return
		}
		target = filepath.Join(parentAbs, path.Base(rel))
	}
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			jsonError(w, http.StatusNotFound, "文件或目录不存在")
			return
		}
		jsonError(w, http.StatusBadRequest, "读取目标失败: "+err.Error())
		return
	}
	if err := os.RemoveAll(target); err != nil {
		jsonError(w, http.StatusBadRequest, "删除失败: "+err.Error())
		return
	}
	jsonEncode(w, proto.FileDeleteResult{Path: rel, Name: filepath.Base(target), IsDir: info.IsDir()})
}

// validateNewWorkspaceEntryName rejects names that cannot become a new
// workspace entry: path-invalid segments plus the reserved Git metadata and
// tigerAgent data directory names.
func validateNewWorkspaceEntryName(name string) error {
	if err := validateWorkspaceEntryName(name); err != nil {
		return err
	}
	if backend.IsDotGitName(name) || backend.IsProjectDataDirName(name) {
		return backend.ErrPathOutsideWorkspace
	}
	return nil
}

// handlePostWorkspaceFileCreate creates one empty file or one directory under
// an existing workspace directory.
//
//	@Summary		Create workspace entry
//	@Description	Creates an empty file or a directory under path.
//	@Tags			files
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string					true	"Workspace ID"
//	@Param			request	body		proto.FileCreateRequest	true	"Parent directory, name and kind"
//	@Success		200		{object}	proto.FileCreateResult
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		409		{object}	proto.Error
//	@Router			/workspaces/{id}/files/create [post]
func (c *controllerV1) handlePostWorkspaceFileCreate(w http.ResponseWriter, r *http.Request) {
	ws, err := c.backend.GetWorkspace(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	var req proto.FileCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "请求体格式非法")
		return
	}
	name := strings.TrimSpace(req.Name)
	if err := validateNewWorkspaceEntryName(name); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, backend.ErrPathOutsideWorkspace) {
			status = http.StatusForbidden
		}
		jsonError(w, status, err.Error())
		return
	}
	rel, err := backend.CleanWorkspaceRel(req.Path)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
		return
	}
	parentAbs, err := backend.ResolveWorkspacePath(root, rel)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	info, err := os.Stat(parentAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			jsonError(w, http.StatusNotFound, "目录不存在")
			return
		}
		jsonError(w, http.StatusBadRequest, "读取目录失败: "+err.Error())
		return
	}
	if !info.IsDir() {
		jsonError(w, http.StatusBadRequest, "目标不是目录")
		return
	}
	target := filepath.Join(parentAbs, name)
	if _, err := os.Lstat(target); err == nil {
		jsonError(w, http.StatusConflict, "同名文件或目录已存在")
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		jsonError(w, http.StatusBadRequest, "读取目标位置失败: "+err.Error())
		return
	}
	if req.IsDir {
		err = os.Mkdir(target, 0o755)
	} else {
		file, createErr := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if createErr != nil {
			err = createErr
		} else {
			err = file.Close()
		}
	}
	if err != nil {
		jsonError(w, http.StatusBadRequest, "创建失败: "+err.Error())
		return
	}
	jsonEncode(w, proto.FileCreateResult{Path: backend.JoinLogicalPath(rel, name), Name: name, IsDir: req.IsDir})
}

// handlePostWorkspaceFileUpload writes one uploaded file into a workspace
// directory. The request body is the raw file content; query parameters carry
// the target directory and basename so no multipart parsing is needed. The body
// is streamed to a temp file and renamed into place, so uploads are bounded by
// the server disk rather than by memory.
//
//	@Summary		Upload workspace file
//	@Description	Streams the raw request body into a file inside path (temp file + atomic rename).
//	@Tags			files
//	@Accept			octet-stream
//	@Produce		json
//	@Param			id			path		string	true	"Workspace ID"
//	@Param			path			query		string	false	"Workspace relative target directory (default root)"
//	@Param			name			query		string	true	"Target file name"
//	@Param			overwrite	query		string	false	"Set 1 to replace an existing file"
//	@Success		200			{object}	proto.FileUploadResult
//	@Failure		400			{object}	proto.Error
//	@Failure		403			{object}	proto.Error
//	@Failure		404			{object}	proto.Error
//	@Failure		409			{object}	proto.Error
//	@Router			/workspaces/{id}/files/upload [post]
func (c *controllerV1) handlePostWorkspaceFileUpload(w http.ResponseWriter, r *http.Request) {
	ws, err := c.backend.GetWorkspace(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if err := validateNewWorkspaceEntryName(name); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, backend.ErrPathOutsideWorkspace) {
			status = http.StatusForbidden
		}
		jsonError(w, status, err.Error())
		return
	}
	rel, err := backend.CleanWorkspaceRel(r.URL.Query().Get("path"))
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
		return
	}
	parentAbs, err := backend.ResolveWorkspacePath(root, rel)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	info, err := os.Stat(parentAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			jsonError(w, http.StatusNotFound, "目录不存在")
			return
		}
		jsonError(w, http.StatusBadRequest, "读取目录失败: "+err.Error())
		return
	}
	if !info.IsDir() {
		jsonError(w, http.StatusBadRequest, "目标不是目录")
		return
	}
	target := filepath.Join(parentAbs, name)
	mode := os.FileMode(0o644)
	if existing, statErr := os.Lstat(target); statErr == nil {
		if existing.IsDir() {
			jsonError(w, http.StatusBadRequest, "目标是目录")
			return
		}
		if r.URL.Query().Get("overwrite") != "1" {
			jsonError(w, http.StatusConflict, "同名文件已存在")
			return
		}
		if existing.Mode().IsRegular() {
			mode = existing.Mode().Perm()
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		jsonError(w, http.StatusBadRequest, "读取目标位置失败: "+statErr.Error())
		return
	}

	// The body goes straight to a temp file next to the target: uploads are
	// bounded by disk space, not by the server's in-memory body cap.
	if _, err := writeFileAtomicFrom(target, r.Body, mode); err != nil {
		jsonError(w, http.StatusBadRequest, "保存文件失败: "+err.Error())
		return
	}
	newInfo, err := os.Stat(target)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "保存后读取文件失败: "+err.Error())
		return
	}
	jsonEncode(w, proto.FileUploadResult{
		Path:    backend.JoinLogicalPath(rel, name),
		Name:    name,
		Size:    newInfo.Size(),
		ModTime: newInfo.ModTime().Unix(),
	})
}

// guardWorkspaceRootDeletion refuses the two directories that are almost
// certainly configured as a workspace by mistake and whose removal cannot be
// undone: a filesystem root and the server user's home directory.
func guardWorkspaceRootDeletion(root string) error {
	clean := filepath.Clean(root)
	if filepath.Dir(clean) == clean {
		return errors.New("不能删除文件系统根目录")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.EqualFold(filepath.Clean(home), clean) {
		return errors.New("不能删除用户主目录")
	}
	return nil
}

var utf8BOMBytes = []byte{0xEF, 0xBB, 0xBF}

// readFilePrefix returns at most n leading bytes, or nil when the file
// cannot be read.
func readFilePrefix(name string, n int) []byte {
	file, err := os.Open(name)
	if err != nil {
		return nil
	}
	defer file.Close()
	buf := make([]byte, n)
	read, _ := io.ReadFull(file, buf)
	return buf[:read]
}

// writeFileAtomic writes data through a temp file in the same directory and
// renames it over path, so concurrent readers never observe a half-written
// file.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tigeragent-save-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, mode.Perm()); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// writeFileAtomicFrom streams src into a temp file in path's directory and
// renames it over path. Unlike writeFileAtomic it never buffers the payload in
// memory, so the upload endpoint can accept files larger than RAM; a failed or
// interrupted copy leaves neither the old file nor a partial replacement.
func writeFileAtomicFrom(path string, src io.Reader, mode os.FileMode) (int64, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tigeragent-upload-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	written, err := io.Copy(tmp, src)
	if err != nil {
		_ = tmp.Close()
		return written, err
	}
	if err := tmp.Close(); err != nil {
		return written, err
	}
	if err := os.Chmod(tmpName, mode.Perm()); err != nil {
		return written, err
	}
	return written, os.Rename(tmpName, path)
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
