package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// fsEntry is one directory entry returned by GET /v1/fs/list.
type fsEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime"`
}

// handleGetFSList lists a directory on the server host. The desktop workdir
// picker uses it because a remote client cannot open its own folders.
//
//	@Summary		List server directory
//	@Tags			fs
//	@Produce		json
//	@Param			path	query	string	false	"Directory to list (defaults to the user home directory)"
//	@Success		200		{object}	object
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Router			/fs/list [get]
func (c *controllerV1) handleGetFSList(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			jsonError(w, http.StatusInternalServerError, "无法确定服务端用户主目录")
			return
		}
		path = home
	}
	resolved, err := c.resolveAllowedPath(path)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "读取目录失败: "+err.Error())
		return
	}
	out := make([]fsEntry, 0, len(entries))
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		out = append(out, fsEntry{
			Name:    entry.Name(),
			Path:    filepath.Join(resolved, entry.Name()),
			IsDir:   entry.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	if len(out) > 2000 {
		out = out[:2000]
	}
	jsonEncode(w, map[string]any{"path": resolved, "entries": out})
}

// handlePostFSValidate checks whether the given paths exist, are directories
// and are writable on the server host.
//
//	@Summary		Validate server paths
//	@Tags			fs
//	@Accept			json
//	@Param			request	body	object	true	"Paths to validate"
//	@Success		200		{array}	object
//	@Router			/fs/validate [post]
func (c *controllerV1) handlePostFSValidate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	results := make([]map[string]any, 0, len(req.Paths))
	for _, path := range req.Paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		resolved, err := c.resolveAllowedPath(path)
		if err != nil {
			results = append(results, map[string]any{
				"path": path, "exists": false, "is_dir": false, "writable": false, "error": err.Error(),
			})
			continue
		}
		info, statErr := os.Stat(resolved)
		if statErr != nil {
			results = append(results, map[string]any{
				"path": resolved, "exists": false, "is_dir": false, "writable": false,
			})
			continue
		}
		results = append(results, map[string]any{
			"path":     resolved,
			"exists":   true,
			"is_dir":   info.IsDir(),
			"writable": info.IsDir() && dirWritable(resolved),
		})
	}
	jsonEncode(w, map[string]any{"results": results})
}

// handlePostFSMkdir creates a folder under the server user home directory and
// returns its absolute path. The desktop "add work directory" dialog only asks
// for a name because the client cannot create folders on a remote host.
//
//	@Summary		Create a folder under the server home directory
//	@Tags			fs
//	@Accept			json
//	@Produce		json
//	@Param			request	body	object	true	"Folder name"
//	@Success		200		{object}	object
//	@Failure		400		{object}	proto.Error
//	@Router			/fs/mkdir [post]
func (c *controllerV1) handlePostFSMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		jsonError(w, http.StatusBadRequest, "工作目录名称不能为空")
		return
	}
	// Only a single path segment is accepted: the folder is always created
	// directly under the user home directory, never somewhere else.
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		jsonError(w, http.StatusBadRequest, "工作目录名称不能包含路径分隔符")
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "无法确定服务端用户主目录")
		return
	}
	target := filepath.Join(home, name)
	if info, statErr := os.Stat(target); statErr == nil {
		if !info.IsDir() {
			jsonError(w, http.StatusBadRequest, "服务端主目录下已存在同名文件: "+name)
			return
		}
		jsonEncode(w, map[string]any{"path": target, "name": name, "created": false})
		return
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		jsonError(w, http.StatusBadRequest, "创建目录失败: "+err.Error())
		return
	}
	jsonEncode(w, map[string]any{"path": target, "name": name, "created": true})
}

// resolveAllowedPath normalises path and rejects anything outside the roots a
// remote client may browse: the user home directory, the server working
// directory and the configured work directories. Symlinks are resolved first
// so a link inside an allowed root cannot escape it.
func (c *controllerV1) resolveAllowedPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// Non-existent paths cannot escape anything; validate/list will
		// report the stat error instead.
		resolved = abs
	}
	roots := c.allowedFSRoots()
	for _, root := range roots {
		if pathWithinRoot(resolved, root) {
			return resolved, nil
		}
	}
	return "", &fsPathError{path: resolved}
}

type fsPathError struct{ path string }

func (e *fsPathError) Error() string {
	return "路径不在服务端允许访问的范围内: " + e.path
}

func (c *controllerV1) allowedFSRoots() []string {
	var roots []string
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, home)
	}
	if cfg := c.backend.Config(); cfg != nil {
		if wd := cfg.WorkingDir(); wd != "" {
			roots = append(roots, wd)
		}
		for _, dir := range cfg.Config().WorkDirectories {
			roots = append(roots, dir.Path)
		}
	}
	normalised := make([]string, 0, len(roots))
	for _, root := range roots {
		if abs, err := filepath.Abs(root); err == nil {
			if real, err := filepath.EvalSymlinks(abs); err == nil {
				abs = real
			}
			normalised = append(normalised, abs)
		}
	}
	return normalised
}

func pathWithinRoot(path, root string) bool {
	if path == root {
		return true
	}
	return strings.HasPrefix(path, root+string(os.PathSeparator))
}

// dirWritable proves writability by creating and removing a probe file; a
// permission check alone is unreliable across platforms.
func dirWritable(dir string) bool {
	file, err := os.CreateTemp(dir, ".tigeragent-write-test-*")
	if err != nil {
		return false
	}
	name := file.Name()
	file.Close()
	_ = os.Remove(name)
	return true
}
