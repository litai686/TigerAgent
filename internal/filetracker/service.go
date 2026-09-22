// Package filetracker provides functionality to track file reads in sessions.
package filetracker

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/admAgent/admAgent/internal/db"
)

// Service defines the interface for tracking file reads in sessions.
type Service interface {
	// RecordRead records when a file was read.
	RecordRead(ctx context.Context, sessionID, path string)

	// LastReadTime returns when a file was last read.
	// Returns zero time if never read.
	LastReadTime(ctx context.Context, sessionID, path string) time.Time

	// ListReadFiles returns the paths of all files read in a session.
	ListReadFiles(ctx context.Context, sessionID string) ([]string, error)
}

type service struct {
	q *db.Queries
}

// NewService creates a new file tracker service.
func NewService(q *db.Queries) Service {
	return &service{q: q}
}

// RecordRead records when a file was read.
func (s *service) RecordRead(ctx context.Context, sessionID, path string) {
	if err := s.q.RecordFileRead(ctx, db.RecordFileReadParams{
		SessionID: sessionID,
		Path:      canonicalPath(path),
		PathKey:   readKey(path),
	}); err != nil {
		slog.Error("Error recording file read", "error", err, "file", path)
	}
}

// LastReadTime returns when a file was last read.
// Returns zero time if never read.
func (s *service) LastReadTime(ctx context.Context, sessionID, path string) time.Time {
	readFile, err := s.q.GetFileRead(ctx, db.GetFileReadParams{
		SessionID: sessionID,
		PathKey:   readKey(path),
	})
	if err != nil {
		return time.Time{}
	}

	return time.Unix(readFile.ReadAt, 0)
}

// canonicalPath returns the absolute, cleaned form of path. It is what the tool
// output and the read list show; readKey derives the lookup identity from it.
func canonicalPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return filepath.Clean(path)
}

// readKey returns the identity used to match a read with a later edit. Keys are
// absolute paths, folded to lower case on volumes that resolve paths without
// regard to case.
//
// The key deliberately does NOT depend on the server process working directory:
// that directory differs between launch modes (binary directory, --cwd after
// os.Chdir, a reused server started elsewhere), and a relative key written under
// one of them could never be found from another, so edits of files the agent had
// read were rejected with "you must read the file before editing it".
func readKey(path string) string {
	key := canonicalPath(path)
	if filesystemIgnoresCase(key) {
		key = strings.ToLower(key)
	}
	return key
}

// caseSensitivityCache caches the answer per volume: probing costs a stat call
// and the property cannot change while the process runs.
var caseSensitivityCache sync.Map // path volume root -> bool

// filesystemIgnoresCase reports whether the volume holding path resolves paths
// without regard to case, so "F:\\ws\\A.go" and "f:\\ws\\a.go" describe one file.
//
// Windows always behaves that way. macOS uses case-insensitive APFS/HFS+ by
// default, but a volume can be formatted case-sensitive, and folding there would
// let the read of one file satisfy the edit guard for a different one, so the
// answer is probed instead of assumed. Everything else is case-sensitive.
func filesystemIgnoresCase(path string) bool {
	switch runtime.GOOS {
	case "windows":
		return true
	case "darwin":
		return darwinIgnoresCase(path)
	default:
		return false
	}
}

func darwinIgnoresCase(path string) bool {
	root := volumeRoot(path)
	if cached, ok := caseSensitivityCache.Load(root); ok {
		return cached.(bool)
	}

	ignores, ok := probeIgnoresCase(root)
	if !ok {
		// Volume root missing or unreadable: keep the macOS default so the key
		// is never more permissive than assuming the standard APFS volume.
		ignores = true
	}
	caseSensitivityCache.Store(root, ignores)
	return ignores
}

// probeIgnoresCase stats the volume root and a case-flipped spelling of its last
// element. The flipped name resolving back to the same directory means the
// volume ignores case. It reports false in the second result when the probe
// could not run.
func probeIgnoresCase(root string) (bool, bool) {
	flipped := flipLastLetterCase(root)
	if flipped == root {
		return false, false
	}

	rootInfo, err := os.Stat(root)
	if err != nil {
		return false, false
	}
	flippedInfo, err := os.Stat(flipped)
	if err != nil {
		return false, true
	}
	return os.SameFile(rootInfo, flippedInfo), true
}

// flipLastLetterCase toggles the case of the last letter in the final element of
// path, leaving the rest untouched so the probe stays on the same volume.
func flipLastLetterCase(path string) string {
	base := []rune(filepath.Base(path))
	for i := len(base) - 1; i >= 0; i-- {
		if !unicode.IsLetter(base[i]) {
			continue
		}
		if unicode.IsUpper(base[i]) {
			base[i] = unicode.ToLower(base[i])
		} else {
			base[i] = unicode.ToUpper(base[i])
		}
		return filepath.Join(filepath.Dir(path), string(base))
	}
	return path
}

// volumeRoot returns the cache key of the volume that holds path: mounted
// volumes are listed as "/Volumes/<name>", the macOS data volume as
// "/System/Volumes/Data", and everything else by its leading element
// ("/Users", "/opt", ...).
func volumeRoot(path string) string {
	separator := string(filepath.Separator)
	clean := filepath.Clean(path)
	parts := strings.Split(strings.TrimPrefix(clean, separator), separator)

	switch {
	case len(parts) == 0:
		return separator
	case parts[0] == "Volumes" && len(parts) > 1:
		return separator + filepath.Join(parts[0], parts[1])
	case parts[0] == "System" && len(parts) > 3 && parts[1] == "Volumes" && parts[2] == "Data":
		// /System/Volumes/Data is its own volume (normally case-insensitive);
		// probing /System would answer for the system volume instead.
		return separator + filepath.Join(parts[0], parts[1], parts[2])
	default:
		return separator + parts[0]
	}
}

// ListReadFiles returns the paths of all files read in a session.
func (s *service) ListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	readFiles, err := s.q.ListSessionReadFiles(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("listing read files: %w", err)
	}

	paths := make([]string, 0, len(readFiles))
	for _, rf := range readFiles {
		// Rows written before path_key existed carry no key and are invisible to
		// LastReadTime, so listing them only makes the UI show one file twice
		// ("..\..\src\a.go" next to its absolute path). The list is meant to
		// mirror the reads the guard actually honours.
		if !rf.PathKey.Valid {
			continue
		}
		paths = append(paths, rf.Path)
	}
	return paths, nil
}
