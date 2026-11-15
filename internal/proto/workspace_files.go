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
