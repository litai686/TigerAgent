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

type Service interface {
	RecordRead(ctx context.Context, sessionID, path string)

	LastReadTime(ctx context.Context, sessionID, path string) time.Time

	RecordReadCoverage(ctx context.Context, sessionID, path, hash string, full bool)

	ReadCoverage(ctx context.Context, sessionID, path string) (Coverage, bool)

	ForgetSession(sessionID string)

	ListReadFiles(ctx context.Context, sessionID string) ([]string, error)

	RecordWrite(sessionID, path string)

	LastWriteBy(path string) (sessionID string, at time.Time, ok bool)
}

type service struct {
	q        *db.Queries
	writes   *csync.Map[string, writeMark]
	coverage *csync.Map[string, Coverage]
}

type Coverage struct {
	Hash string
	Full bool
	At   time.Time
}

type writeMark struct {
	sessionID string
	at        time.Time
}

const writeMarkTTL = 10 * time.Minute

const maxWriteMarks = 4096

func NewService(q *db.Queries) Service {
	return &service{
		q:        q,
		writes:   csync.NewMap[string, writeMark](),
		coverage: csync.NewMap[string, Coverage](),
	}
}

func (s *service) RecordRead(ctx context.Context, sessionID, path string) {
	if err := s.q.RecordFileRead(ctx, db.RecordFileReadParams{
		SessionID: sessionID,
		Path:      canonicalPath(path),
		PathKey:   readKey(path),
	}); err != nil {
		slog.Error("Error recording file read", "error", err, "file", path)
	}
}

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

const recordCoverageTTL = 24 * time.Hour

const maxCoverageMarks = 16 << 10

func (s *service) RecordReadCoverage(ctx context.Context, sessionID, path, hash string, full bool) {
	if s == nil || s.coverage == nil || sessionID == "" || path == "" {
		return
	}
	s.RecordRead(ctx, sessionID, path)
	key := coverageKey(sessionID, path)
	if !full {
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

func (s *service) ReadCoverage(ctx context.Context, sessionID, path string) (Coverage, bool) {
	if s == nil || s.coverage == nil || sessionID == "" || path == "" {
		return Coverage{}, false
	}
	return s.coverage.Get(coverageKey(sessionID, path))
}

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

func coverageKey(sessionID, path string) string {
	return sessionID + "\x00" + readKey(path)
}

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

func (s *service) pruneWrites(now time.Time) {
	for key, mark := range s.writes.Seq2() {
		if now.Sub(mark.at) > writeMarkTTL {
			s.writes.Del(key)
		}
	}
}

func ReadKey(path string) string {
	return readKey(path)
}

func canonicalPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return filepath.Clean(path)
}

func readKey(path string) string {
	key := canonicalPath(path)
	if filesystemIgnoresCase(key) {
		key = strings.ToLower(key)
	}
	return key
}

var caseSensitivityCache sync.Map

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
		ignores = true
	}
	caseSensitivityCache.Store(root, ignores)
	return ignores
}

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
		return separator + filepath.Join(parts[0], parts[1], parts[2])
	default:
		return separator + parts[0]
	}
}

func (s *service) ListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	readFiles, err := s.q.ListSessionReadFiles(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("listing read files: %w", err)
	}

	paths := make([]string, 0, len(readFiles))
	for _, rf := range readFiles {
		if !rf.PathKey.Valid {
			continue
		}
		paths = append(paths, rf.Path)
	}
	return paths, nil
}
