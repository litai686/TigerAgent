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

	"github.com/tigerAgent/tigerAgent/internal/csync"
	"github.com/tigerAgent/tigerAgent/internal/db"
)

// Service defines the interface for tracking file reads in sessions.
type Service interface {
	// RecordRead records when a file was read.
	RecordRead(ctx context.Context, sessionID, path string)

	// LastReadTime returns when a file was last read.
	// Returns zero time if never read.
	LastReadTime(ctx context.Context, sessionID, path string) time.Time

	// RecordReadCoverage records a read and, alongside the persistent read
	// record, how much of the file the model actually saw: hash is the hex
	// SHA-256 of the bytes that were opened and full reports whether the read
	// covered the whole file. Coverage is memory-only (see Coverage).
	RecordReadCoverage(ctx context.Context, sessionID, path, hash string, full bool)

	// ReadCoverage returns the coverage of the session's last read of path.
	// ok is false when no coverage was recorded (another process, a tool that
	// does not report coverage, or a server restart).
	ReadCoverage(ctx context.Context, sessionID, path string) (Coverage, bool)

	// ForgetSession drops all in-memory coverage recorded for sessionID.
	ForgetSession(sessionID string)

	// ListReadFiles returns the paths of all files read in a session.
	ListReadFiles(ctx context.Context, sessionID string) ([]string, error)

	// RecordWrite records that sessionID just wrote path. Writes are kept in
	// memory only (they answer "did another session touch this file just
	// now?", which only matters while the process serving those sessions runs).
	RecordWrite(sessionID, path string)

	// LastWriteBy returns the last session observed writing path in this
	// process and when it happened. ok is false when no write was recorded.
	LastWriteBy(path string) (sessionID string, at time.Time, ok bool)
}

type service struct {
	q *db.Queries
	// writes holds the most recent write per path, keyed by readKey so it
	// matches the identity used for reads. Several sessions can run against
	// one working directory at the same time (parallel sessions in the desktop
	// client, tool sub-agents), and a session that is about to rewrite a file
	// another session just changed should be told about it.
	writes *csync.Map[string, writeMark]
	// coverage holds how much of a file each session's last read showed the
	// model, and the content hash at that moment. It is deliberately not
	// persisted: a restarted server loses it, the write guard then falls back
	// to the read record + mtime rule, and the first overwrite of an existing
	// file costs one extra view instead of risking silent data loss.
	coverage *csync.Map[string, Coverage]
}

// Coverage is what one read of a file actually put in front of the model.
// Hash is the hex SHA-256 of the file's bytes as opened; Full reports whether
// the read covered the whole file (offset 0, no line left over, no size cap).
// A Coverage with Full == false must never authorise a whole-file overwrite:
// the model has only seen part of what such a write would replace.
type Coverage struct {
	Hash string
	Full bool
	At   time.Time
}

// writeMark is the last observed write of one path.
type writeMark struct {
	sessionID string
	at        time.Time
}

// writeMarkTTL bounds how long a write mark is reported. Older marks are
// dropped lazily (on record and on lookup), so the map stays small without a
// background reaper.
const writeMarkTTL = 10 * time.Minute

// maxWriteMarks caps the tracker's memory when a session touches a very large
// number of files.
const maxWriteMarks = 4096

// NewService creates a new file tracker service.
func NewService(q *db.Queries) Service {
	return &service{
		q:        q,
		writes:   csync.NewMap[string, writeMark](),
		coverage: csync.NewMap[string, Coverage](),
	}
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

// recordCoverageTTL bounds how long a coverage mark is kept. It has to outlive
// a long session (unlike writeMarkTTL, which answers "just now?"), so the cap
// below is what really bounds the map.
const recordCoverageTTL = 24 * time.Hour

// maxCoverageMarks caps the coverage map. Dropping a mark only costs one extra
// view for that session, never a safety guarantee, so eviction is allowed.
const maxCoverageMarks = 16 << 10

// RecordReadCoverage records a read and how much of the file it showed.
func (s *service) RecordReadCoverage(ctx context.Context, sessionID, path, hash string, full bool) {
	if s == nil || s.coverage == nil || sessionID == "" || path == "" {
		return
	}
	s.RecordRead(ctx, sessionID, path)
	key := coverageKey(sessionID, path)
	if !full {
		// A later partial read must not invalidate an earlier full read: the
		// full mark's hash still decides. If the file changed in between the
		// hash no longer matches and the write is refused, so keeping it is
		// safe; dropping it would only cost an extra whole-file view.
		if existing, ok := s.coverage.Get(key); ok && existing.Full {
			return
		}
	}
	now := time.Now()
	if s.coverage.Len() >= maxCoverageMarks {
		s.pruneCoverage(now)
	}
	s.coverage.Set(key, Coverage{Hash: hash, Full: full, At: now})
}

// ReadCoverage returns the coverage recorded for the session's last read.
func (s *service) ReadCoverage(ctx context.Context, sessionID, path string) (Coverage, bool) {
	if s == nil || s.coverage == nil || sessionID == "" || path == "" {
		return Coverage{}, false
	}
	return s.coverage.Get(coverageKey(sessionID, path))
}

// ForgetSession drops every coverage mark belonging to sessionID.
func (s *service) ForgetSession(sessionID string) {
	if s == nil || s.coverage == nil || sessionID == "" {
		return
	}
	prefix := sessionID + "\x00"
	var stale []string
	for key := range s.coverage.Seq2() {
		if strings.HasPrefix(key, prefix) {
			stale = append(stale, key)
		}
	}
	for _, key := range stale {
		s.coverage.Del(key)
	}
}

// coverageKey scopes a coverage mark to one session and one file identity.
func coverageKey(sessionID, path string) string {
	return sessionID + "\x00" + readKey(path)
}

// pruneCoverage drops expired marks and, if the map is still over its cap,
// arbitrary ones. Losing a mark only costs one extra view.
func (s *service) pruneCoverage(now time.Time) {
	cut := now.Add(-recordCoverageTTL)
	var expired []string
	for key, mark := range s.coverage.Seq2() {
		if mark.At.Before(cut) {
			expired = append(expired, key)
		}
	}
	for _, key := range expired {
		s.coverage.Del(key)
	}
	for key := range s.coverage.Seq2() {
		if s.coverage.Len() < maxCoverageMarks {
			break
		}
		s.coverage.Del(key)
	}
}

// RecordWrite records that sessionID just wrote path.
func (s *service) RecordWrite(sessionID, path string) {
	if s == nil || s.writes == nil || sessionID == "" || path == "" {
		return
	}
	now := time.Now()
	if s.writes.Len() >= maxWriteMarks {
		s.pruneWrites(now)
	}
	s.writes.Set(readKey(path), writeMark{sessionID: sessionID, at: now})
}

// LastWriteBy returns the last session observed writing path in this process
// and when. Marks older than writeMarkTTL are reported as absent (and dropped).
func (s *service) LastWriteBy(path string) (string, time.Time, bool) {
	if s == nil || s.writes == nil || path == "" {
		return "", time.Time{}, false
	}
	key := readKey(path)
	mark, ok := s.writes.Get(key)
	if !ok {
		return "", time.Time{}, false
	}
	if time.Since(mark.at) > writeMarkTTL {
		s.writes.Del(key)
		return "", time.Time{}, false
	}
	return mark.sessionID, mark.at, true
}

// pruneWrites drops expired marks, keeping the map bounded on long sessions.
func (s *service) pruneWrites(now time.Time) {
	for key, mark := range s.writes.Seq2() {
		if now.Sub(mark.at) > writeMarkTTL {
			s.writes.Del(key)
		}
	}
}

// ReadKey exposes readKey so other components can key on the same file identity
// instead of deriving a weaker one. The tools' per-path write lock uses it: a
// raw absolute path would treat "C:\ws\A.go" and "c:\ws\a.go" as two different
// files on a case-insensitive volume, so two sessions writing the same file
// through different spellings would not serialize.
func ReadKey(path string) string {
	return readKey(path)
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
