package proto

// DirEntry is one entry of a workspace directory listing.
type DirEntry struct {
	Name string `json:"name"`
	// Path is the logical workspace relative path ("/" separated). It is not
	// the symlink-resolved physical path: the file tree keys on it.
	Path string `json:"path"`
	// IsDir is true for directories, including symlinks that resolve to a
	// directory inside the workspace.
	IsDir   bool  `json:"is_dir"`
	Size    int64 `json:"size"`
	ModTime int64 `json:"mtime"`
	// Symlink marks entries that are symbolic links.
	Symlink bool `json:"symlink"`
	// External marks symlinks whose target escapes the workspace. The UI
	// disables expanding and previewing them.
	External bool `json:"external"`
	// Hidden marks entries whose name starts with ".".
	Hidden bool `json:"hidden"`
}

// DirListing is the payload of GET /v1/workspaces/{id}/files.
type DirListing struct {
	Path      string     `json:"path"`
	Entries   []DirEntry `json:"entries"`
	Truncated bool       `json:"truncated"`
}

// FileContent is the payload of GET /v1/workspaces/{id}/files/content.
type FileContent struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	// ModTime is the file mtime in Unix seconds at stat time.
	ModTime int64 `json:"mtime"`
	// Binary is true when the bytes are not valid UTF-8. Content is empty
	// and Encoding is "" in that case.
	Binary bool `json:"binary"`
	// Encoding is "utf-8" or "utf-8-bom".
	Encoding string `json:"encoding"`
	// Truncated reports that bytes remain unread past the max_bytes limit.
	Truncated bool   `json:"truncated"`
	LineCount int    `json:"line_count"`
	Content   string `json:"content"`
}

// FileRenameRequest is the body of POST /v1/workspaces/{id}/files/rename.
type FileRenameRequest struct {
	// Path is the workspace relative path of the entry to rename. The
	// workspace root itself cannot be renamed.
	Path string `json:"path"`
	// Name is the new basename; it must not contain path separators.
	Name string `json:"name"`
}

// FileRenameResult is the payload of POST /v1/workspaces/{id}/files/rename.
type FileRenameResult struct {
	// Path is the new workspace relative path ("/" separated).
	Path string `json:"path"`
	Name string `json:"name"`
}

// FileWriteRequest is the body of PUT /v1/workspaces/{id}/files/content.
type FileWriteRequest struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	// ExpectedMTime and ExpectedSize are optional optimistic-concurrency
	// guards: when set and the file changed since the client read it, the
	// write is rejected with 409 instead of silently overwriting.
	ExpectedMTime *int64 `json:"expected_mtime,omitempty"`
	ExpectedSize  *int64 `json:"expected_size,omitempty"`
}

// FileWriteResult is the payload of PUT /v1/workspaces/{id}/files/content.
type FileWriteResult struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime"`
}

// FileDeleteRequest is the body of POST /v1/workspaces/{id}/files/delete.
type FileDeleteRequest struct {
	// Path is the workspace relative path of the entry to delete. An empty
	// path (or ".") deletes the workspace root itself. Directories are
	// always removed together with their whole subtree.
	Path string `json:"path"`
}

// FileDeleteResult is the payload of POST /v1/workspaces/{id}/files/delete.
type FileDeleteResult struct {
	// Path is the deleted workspace relative path ("" for the root).
	Path string `json:"path"`
	// Name is the deleted entry basename.
	Name string `json:"name"`
	// IsDir reports whether a directory (or a symlink to one) was removed.
	IsDir bool `json:"is_dir"`
}

// FileCreateRequest is the body of POST /v1/workspaces/{id}/files/create.
type FileCreateRequest struct {
	// Path is the workspace relative parent directory ("" = root); it must
	// already exist.
	Path string `json:"path"`
	// Name is the new entry basename (single path segment).
	Name string `json:"name"`
	// IsDir creates a directory instead of an empty file.
	IsDir bool `json:"is_dir"`
}

// FileCreateResult is the payload of POST /v1/workspaces/{id}/files/create.
type FileCreateResult struct {
	// Path is the new workspace relative path ("/" separated).
	Path  string `json:"path"`
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
}

// FileUploadResult is the payload of POST /v1/workspaces/{id}/files/upload.
type FileUploadResult struct {
	// Path is the workspace relative path of the written file.
	Path    string `json:"path"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime"`
}

// GitStatusEntry is one `git status --porcelain=v1` record.
type GitStatusEntry struct {
	// Path is the workspace relative path ("/" separated).
	Path string `json:"path"`
	// OrigPath is the pre-rename path for R/C entries, "" otherwise.
	OrigPath  string `json:"orig_path"`
	Index     string `json:"index"`
	Worktree  string `json:"worktree"`
	Untracked bool   `json:"untracked"`
	Ignored   bool   `json:"ignored"`
}

// GitStatus is the payload of GET /v1/workspaces/{id}/git/status.
type GitStatus struct {
	Exists       bool             `json:"exists"`
	IsRepo       bool             `json:"is_repo"`
	GitInstalled bool             `json:"git_installed"`
	Branch       string           `json:"branch"`
	Detached     bool             `json:"detached"`
	Head         string           `json:"head"`
	Ahead        int              `json:"ahead"`
	Behind       int              `json:"behind"`
	Entries      []GitStatusEntry `json:"entries"`
	Truncated    bool             `json:"truncated"`
	// NestedRepos lists workspace relative roots of git repositories found
	// below a workspace that is not itself a repository (e.g. "pi"). Empty
	// when the workspace root is a repository.
	NestedRepos []string `json:"nested_repos,omitempty"`
}

// GitDiff is the payload of GET /v1/workspaces/{id}/git/diff.
type GitDiff struct {
	Path      string `json:"path"`
	Staged    bool   `json:"staged"`
	Untracked bool   `json:"untracked"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
	Diff      string `json:"diff"`
}
