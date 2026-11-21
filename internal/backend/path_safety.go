package backend

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// ErrPathOutsideWorkspace is returned when a requested path escapes the
// workspace, hits a .git directory, or uses an absolute/drive-relative form.
// The HTTP layer maps it to 403.
var ErrPathOutsideWorkspace = errors.New("路径不在当前项目内")

// WorkspaceRoot resolves path to the canonical absolute directory used for
// containment checks. Failing to resolve an existing workspace falls back to
// the absolute path so callers still get a usable root for stat errors.
func WorkspaceRoot(workspacePath string) (string, error) {
	abs, err := filepath.Abs(workspacePath)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

// CleanWorkspaceRel validates a client-supplied workspace relative path and
// returns the cleaned logical form (slash separated). Empty means the
// workspace root.
//
// Rejected: absolute paths, drive-relative/UNC forms, NUL bytes, ".."
// traversal, and any path segment that names a ".git" directory (compared
// case-insensitively on Windows, where ".GIT" resolves to the same entry).
func CleanWorkspaceRel(relPath string) (string, error) {
	if relPath == "" {
		return "", nil
	}
	if strings.ContainsRune(relPath, 0) {
		return "", ErrPathOutsideWorkspace
	}
	rel := filepath.FromSlash(relPath)
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", ErrPathOutsideWorkspace
	}
	cleaned := filepath.Clean(rel)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", ErrPathOutsideWorkspace
	}
	if cleaned == "." {
		return "", nil
	}
	for _, segment := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if IsDotGitName(segment) {
			return "", ErrPathOutsideWorkspace
		}
	}
	return filepath.ToSlash(cleaned), nil
}

// IsDotGitName reports whether a single path segment names Git metadata.
// Windows filesystems are case-insensitive and strip trailing dots and
// spaces, so ".GIT" and ".git." resolve to ".git" there; a plain equality
// check would let those spellings reach the repository internals.
func IsDotGitName(segment string) bool {
	if runtime.GOOS == "windows" {
		segment = strings.TrimRight(segment, ". ")
		return strings.EqualFold(segment, ".git")
	}
	return segment == ".git"
}

// ProjectDataDirName is the default per-workspace data directory name. It
// holds tigerAgent's own state (config snapshot, sessions DB, undo), so the
// projects file tree never lists it.
const ProjectDataDirName = ".tigerAgent"

// IsProjectDataDirName reports whether a single path segment names the
// workspace data directory. Same Windows normalization as IsDotGitName.
func IsProjectDataDirName(segment string) bool {
	if runtime.GOOS == "windows" {
		segment = strings.TrimRight(segment, ". ")
		return strings.EqualFold(segment, ProjectDataDirName)
	}
	return segment == ProjectDataDirName
}

// ResolveWorkspacePath maps a workspace relative path to the physical
// absolute path inside root, rejecting anything that escapes it. Symlinks are
// resolved, both for the target (when it exists) and for its nearest existing
// parent (when it does not, e.g. a deleted file whose diff is still wanted).
func ResolveWorkspacePath(root, relPath string) (string, error) {
	cleaned, err := CleanWorkspaceRel(relPath)
	if err != nil {
		return "", err
	}
	if cleaned == "" {
		return root, nil
	}
	joined := filepath.Join(root, filepath.FromSlash(cleaned))
	if real, err := filepath.EvalSymlinks(joined); err == nil {
		if !pathWithin(real, root) {
			return "", ErrPathOutsideWorkspace
		}
		return real, nil
	}
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(joined))
	if err != nil || !pathWithin(parentReal, root) {
		return "", ErrPathOutsideWorkspace
	}
	return joined, nil
}

func pathWithin(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

// PathWithin reports whether p is root or lives below it. Both paths must
// already be canonical (absolute, symlink-resolved).
func PathWithin(p, root string) bool { return pathWithin(p, root) }

// joinLogicalPath appends name to a workspace relative directory, always
// using "/" as separator so the result matches git status keys.
func JoinLogicalPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return path.Join(dir, name)
}
