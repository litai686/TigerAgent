// Package undo implements reliable per-turn undo for tigerAgent.
//
// A "turn" is one user prompt and the agent work it triggers. Before the
// first mutating tool of a turn runs, a snapshot of the whole git working
// tree is captured (lazy snapshot). Undo then restores that tree and deletes
// the database rows the turn produced (messages + file-history versions),
// so a previous turn can be rolled back cleanly.
//
// Undo only works inside a git repository: that is the single reliable way
// to capture deletions, renames, and arbitrary bash side effects (git mv,
// git commit, rm, etc.). In a non-git directory snapshots are silently
// skipped and Undo reports that there is nothing to undo.
package undo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/executil"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// RefNamespace is the git ref namespace under which undo keep-alive commits
// are stored. The full ref is refs/tigerAgent/undo/<session>/<anchor>.
const RefNamespace = "refs/tigerAgent/undo"

// Errors returned by the snapshotter.
var (
	// ErrNothingToUndo means the session has no undo checkpoint: either it
	// is not a git repository, or the previous turn made no file changes
	// (so no checkpoint was ever captured).
	ErrNothingToUndo = fmt.Errorf("nothing to undo: this session has no undo checkpoint. undo only works inside a git repository, and a checkpoint is captured before the first file-changing tool of a turn")
	// ErrNotGit is returned by Restore / Undo when the working directory is
	// not a git repository.
	ErrNotGit = fmt.Errorf("undo is unavailable: the working directory is not a git repository")
)

// DefaultMaxCheckpoints is the retention window used when the config leaves
// undo_checkpoints unset (0).
//
// The window is what makes cross-turn undo ("roll back to an earlier turn")
// work: undoing turn N needs N's checkpoint, so anything older than the window
// can only be rolled back at the conversation level (messages deleted, file
// changes left in place). Each checkpoint is one full-working-tree commit, so
// the window trades .git growth for undo reach.
const DefaultMaxCheckpoints = 10

// maxCheckpointsCap bounds a configured window so a single session cannot pin
// an unbounded number of full-tree commits in .git.
const maxCheckpointsCap = 100

// Record is a single undo checkpoint for one agent turn.
type Record struct {
	// Anchor is the user message ID that opens the turn. It is also the
	// map key: at most one snapshot exists per turn.
	Anchor string `json:"anchor"`
	// AnchorCreatedAt is the turn's opening user message timestamp. Every
	// message / file-version created at or after it belongs to the turn
	// and is deleted on undo.
	AnchorCreatedAt int64 `json:"anchor_created_at"`
	// PreHead is HEAD before the turn began, used to rewind any commits
	// the turn created.
	PreHead string `json:"pre_head"`
	// Tree is the full working-tree tree SHA captured before the turn.
	Tree string `json:"tree"`
	// Commit is the commit object that keeps Tree alive against gc.
	Commit string `json:"commit"`
	// CreatedAt is when the snapshot was taken (monotonic, used for Latest).
	CreatedAt int64 `json:"created_at"`
}

// Snapshotter captures and restores per-turn git snapshots. It is safe for
// concurrent use.
type Snapshotter struct {
	mu          sync.Mutex
	workingDir  string
	indexDir    string
	messages    message.Service
	indexLoaded map[string]bool
	indexCache  map[string][]Record
	// maxCheckpoints is the per-session retention window (see
	// DefaultMaxCheckpoints).
	maxCheckpoints int
}

// NewSnapshotter builds a Snapshotter. workingDir is the git working tree
// (the agent's working directory). indexDir is where per-session snapshot
// indexes are persisted; undoData should live outside the repo (e.g. under
// the config DataDirectory) so it is not disturbed by tree restores.
// maxCheckpoints is the per-session retention window; <= 0 uses
// DefaultMaxCheckpoints, values above the cap are clamped.
func NewSnapshotter(workingDir, indexDir string, messages message.Service, maxCheckpoints int) *Snapshotter {
	if maxCheckpoints <= 0 {
		maxCheckpoints = DefaultMaxCheckpoints
	}
	if maxCheckpoints > maxCheckpointsCap {
		maxCheckpoints = maxCheckpointsCap
	}
	s := &Snapshotter{
		workingDir:     workingDir,
		indexDir:       indexDir,
		messages:       messages,
		indexLoaded:    make(map[string]bool),
		indexCache:     make(map[string][]Record),
		maxCheckpoints: maxCheckpoints,
	}
	s.CleanupStale()
	s.CleanupBrokenRefs()
	return s
}

// undoTempRoot returns the directory where throwaway undo index dirs live.
// It is <workingDir>/.tigerAgent/undo so the working-tree root stays clean
// and the dirs are already covered by .tigerAgent/.gitignore ("*").
func (s *Snapshotter) undoTempRoot() string {
	root := filepath.Join(s.workingDir, ".tigerAgent", "undo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		slog.Warn("Undo temp root unavailable", "error", err)
		return s.workingDir
	}
	return root
}

// newTempIndex creates a throwaway index dir under .tigerAgent/undo and
// returns it plus the index path relative to the working dir (for
// GIT_INDEX_FILE). The caller must os.RemoveAll(dir) when done.
func (s *Snapshotter) newTempIndex(ctx context.Context) (dir, idxRel string, err error) {
	root := s.undoTempRoot()
	dir, err = os.MkdirTemp(root, ".tigeragent-undo-")
	if err != nil {
		return "", "", err
	}
	rel, rerr := filepath.Rel(s.workingDir, filepath.Join(dir, "index"))
	if rerr != nil {
		os.RemoveAll(dir)
		return "", "", rerr
	}
	return dir, filepath.ToSlash(rel), nil
}

// CleanupStale removes orphaned .tigeragent-undo-* directories left in the
// undo temp root by crashed or aborted runs. Safe to call at startup.
func (s *Snapshotter) CleanupStale() {
	root := s.undoTempRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), ".tigeragent-undo-") {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				slog.Warn("Undo stale cleanup failed", "dir", e.Name(), "error", err)
			}
		}
	}
}

// staleLockAge is how old a leftover "<ref>.lock" file must be before the
// startup sweep deletes it. A live git process holds its lock for milliseconds,
// so anything older is crash residue; deleting a live lock would let two writers
// race on the same ref.
const staleLockAge = 10 * time.Minute

// CleanupBrokenRefs drops undo keep-alive refs that git cannot resolve to an
// object, plus the stale lock files of a crashed write. Both are crash residue
// (taskkill / kill -9 mid-write), and both are harmful:
//
//   - A broken ref makes every `git fetch` / `git pull` in the repository fail
//     with "did not send all necessary objects", because a fetch advertises the
//     local refs first; the user sees what looks like a broken remote.
//   - A stale lock makes git refuse every later write to that ref
//     ("Unable to create '...lock': File exists"), so that turn's checkpoint can
//     never be recorded.
//
// Only our own ref namespace is touched. Safe to call at startup.
func (s *Snapshotter) CleanupBrokenRefs() {
	s.cleanupStaleLocks()
	broken := s.brokenRefs()
	for _, ref := range broken {
		s.dropBrokenRef(ref)
		slog.Warn("Removed broken undo ref", "ref", ref)
	}
	if len(broken) == 0 {
		return
	}
	if root, ok := s.undoRefsDir(); ok {
		pruneEmptyDirs(root)
	}
	slog.Info("Cleaned up broken undo refs", "count", len(broken))
}

// brokenRefs lists the undo refs git cannot resolve to an object: a loose file
// with an unreadable value or a ref whose object is gone (pruned, half-copied
// .git, interrupted repack) both count.
//
// `rev-parse --symbolic` is used to list the names because it is the only
// listing that survives a broken ref (`for-each-ref` and `rev-list --all` abort
// with "missing object" / "bad object"), and `cat-file --batch-check` then
// answers in a single process whether each name resolves. The existence check
// cannot be `rev-parse --verify`: it prints the sha of a ref whose object is
// missing and exits 0.
func (s *Snapshotter) brokenRefs() []string {
	ctx := context.Background()
	names, err := s.runGit(ctx, "", "rev-parse", "--symbolic", "--glob="+RefNamespace+"/*")
	names = strings.TrimSpace(names)
	if err != nil || names == "" {
		return nil
	}
	list := strings.Split(names, "\n")
	out, err := s.runGitStdin(ctx, strings.Join(list, "\n")+"\n", "cat-file", "--batch-check")
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != len(list) {
		// One output line per input; a mismatch means failures cannot be
		// attributed to ref names, so leave every ref alone.
		return nil
	}
	var broken []string
	for i, line := range lines {
		if strings.HasSuffix(strings.TrimSpace(line), " missing") {
			broken = append(broken, list[i])
		}
	}
	return broken
}

// cleanupStaleLocks removes crash-residue "<ref>.lock" files from the undo
// namespace. Only locks older than staleLockAge are dropped so a concurrent git
// process is never left writing without its lock.
func (s *Snapshotter) cleanupStaleLocks() {
	root, ok := s.undoRefsDir()
	if !ok {
		return
	}
	cutoff := time.Now().Add(-staleLockAge)
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".lock") {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.ModTime().After(cutoff) {
			return nil
		}
		if rerr := os.Remove(p); rerr != nil {
			slog.Warn("Undo stale ref lock not removable", "path", p, "error", rerr)
			return nil
		}
		slog.Warn("Removed stale undo ref lock", "path", p)
		return nil
	})
}

// dropBrokenRef deletes a ref git refuses to resolve. `update-ref -d` is tried
// first (it also covers a packed ref); when git rejects the delete because the
// ref is broken, the loose file is removed directly instead.
func (s *Snapshotter) dropBrokenRef(ref string) {
	ctx := context.Background()
	if _, err := s.runGit(ctx, "", "update-ref", "-d", ref); err == nil {
		return
	}
	out, err := s.runGit(ctx, "", "rev-parse", "--git-path", ref)
	if err != nil {
		return
	}
	p := filepath.FromSlash(strings.TrimSpace(out))
	if p == "" {
		return
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.workingDir, p)
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		slog.Warn("Undo broken ref cleanup failed", "ref", ref, "error", err)
		return
	}
	if root, ok := s.undoRefsDir(); ok {
		pruneEmptyDirs(root)
	}
}

// undoRefsDir resolves the directory backing the undo ref namespace. It asks
// git (`rev-parse --git-path`) instead of joining ".git" so linked worktrees and
// GIT_DIR overrides resolve to the right place. Reports false when the
// directory does not exist (not a git repo, or no ref was ever written).
func (s *Snapshotter) undoRefsDir() (string, bool) {
	out, err := s.runGit(context.Background(), "", "rev-parse", "--git-path", RefNamespace)
	if err != nil {
		return "", false
	}
	dir := filepath.FromSlash(strings.TrimSpace(out))
	if dir == "" {
		return "", false
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(s.workingDir, dir)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return dir, true
}

// pruneEmptyDirs removes the now-empty directories below root, deepest first, so
// a session's ref directory does not linger after its last ref was dropped.
// root itself is kept; directories that still hold refs fail to remove and stay.
func pruneEmptyDirs(root string) {
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && p != root {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
}

// MaybeSnapshot captures a pre-turn snapshot if one has not already been
// taken for the current turn. It is a no-op (never errors) when there is no
// session in context, the directory is not a git repo, or a snapshot already
// exists for the latest user message. Failures are logged and swallowed so a
// snapshot problem never blocks the agent from doing its work.
func (s *Snapshotter) MaybeSnapshot(ctx context.Context) {
	if s.messages == nil {
		return
	}
	sessionID := tools.GetSessionFromContext(ctx)
	if sessionID == "" {
		return
	}
	if !s.isGitRepo(ctx) {
		return
	}

	users, err := s.messages.ListUserMessages(ctx, sessionID)
	if err != nil || len(users) == 0 {
		return
	}
	anchor := users[0] // ListUserMessages returns most-recent first.

	s.mu.Lock()
	defer s.mu.Unlock()

	recs := s.loadLocked(sessionID)
	for i := range recs {
		if recs[i].Anchor == anchor.ID {
			return // already snapshotted this turn
		}
	}

	preHead, err := s.runGit(ctx, "", "rev-parse", "HEAD")
	if err != nil {
		// Unborn HEAD: the repository has no commits yet. A full-tree
		// snapshot is still valuable because file edits can be reverted,
		// so we record an empty preHead and let Restore skip the commit
		// rewind (there is no commit to rewind to). Other git failures
		// here are effectively the same situation for our purposes.
		preHead = ""
	}

	// Stage the full working-tree subtree into a throwaway index so the
	// real index (and therefore the user's staging area) is never touched.
	// The temp index lives under .tigerAgent/undo (a throwaway dir inside
	// the working dir): git must create the index file itself (a
	// pre-existing file fails to lock in some environments), and the path
	// is relative to git's cwd.
	dir, idxRel, err := s.newTempIndex(ctx)
	if err != nil {
		slog.Warn("Undo snapshot skipped: temp index", "error", err)
		return
	}
	defer os.RemoveAll(dir)

	if _, err := s.runGit(ctx, idxRel, "add", "-A", "."); err != nil {
		slog.Warn("Undo snapshot skipped: git add failed", "error", err)
		return
	}
	// The temp index file itself may have been staged by `git add -A .`;
	// drop it from the snapshot so it does not leak into the captured tree.
	_, _ = s.runGit(ctx, idxRel, "rm", "--cached", "--ignore-unmatch", idxRel)
	tree, err := s.runGit(ctx, idxRel, "write-tree")
	if err != nil {
		slog.Warn("Undo snapshot skipped: git write-tree failed", "error", err)
		return
	}
	commit, err := s.runGit(ctx, "", "commit-tree", tree, "-m", "tigerAgent undo snapshot session="+sessionID)
	if err != nil {
		slog.Warn("Undo snapshot skipped: git commit-tree failed", "error", err)
		return
	}
	ref := path.Join(RefNamespace, sessionID, anchor.ID)
	if _, err := s.runGit(ctx, "", "update-ref", ref, commit); err != nil {
		slog.Warn("Undo snapshot skipped: git update-ref failed", "error", err)
		return
	}
	// Verify the ref resolves to a real object before recording it. `rev-parse
	// --verify` is not enough: it prints the sha of a ref whose object is missing.
	// A ref git cannot resolve (zero-filled loose file, or an object that is gone)
	// is reported as a bad object and makes every `git fetch` / `git pull` in this
	// repository fail ("did not send all necessary objects"). Dropping it here
	// keeps the repository usable; this turn simply has no checkpoint.
	if _, err := s.runGit(ctx, "", "cat-file", "-e", ref); err != nil {
		s.dropBrokenRef(ref)
		slog.Warn("Undo snapshot ref unreadable after write; dropped", "ref", ref, "error", err)
		return
	}

	rec := Record{
		Anchor:          anchor.ID,
		AnchorCreatedAt: anchor.CreatedAt,
		PreHead:         preHead,
		Tree:            tree,
		Commit:          commit,
		CreatedAt:       time.Now().Unix(),
	}
	recs = append(recs, rec)
	// Prune checkpoints beyond the retention window and drop their keep-alive
	// refs so git gc can reclaim the old snapshot commits. Eviction is logged:
	// once a turn falls out of the window, undoing that far back can only roll
	// the conversation back, so this is the diagnostic for "why did my file
	// changes survive the undo".
	if len(recs) > s.maxCheckpoints {
		evicted := append([]Record(nil), recs[:len(recs)-s.maxCheckpoints]...)
		for _, old := range evicted {
			_, _ = s.runGit(ctx, "", "update-ref", "-d", path.Join(RefNamespace, sessionID, old.Anchor))
			slog.Warn("Undo checkpoint evicted: retention window full",
				"session", sessionID, "anchor", old.Anchor, "window", s.maxCheckpoints)
		}
		recs = append([]Record(nil), recs[len(recs)-s.maxCheckpoints:]...)
	}
	s.saveLocked(sessionID, recs)
	slog.Info("Undo checkpoint created",
		"session", sessionID, "anchor", anchor.ID, "pre_head", preHead, "unborn", preHead == "")
}

// Latest returns the most recent checkpoint for a session, or nil if there
// is none.
func (s *Snapshotter) Latest(sessionID string) (*Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs := s.loadLocked(sessionID)
	if len(recs) == 0 {
		return nil, nil
	}
	r := recs[len(recs)-1]
	return &r, nil
}

// Restore reverts the working tree to the checkpoint identified by anchor.
// It rewinds HEAD to PreHead, writes every file from the snapshot tree back
// into the working tree, and removes files created during the turn. The
// keep-alive ref is deleted on success (the tree now lives only in the
// restored working tree).
func (s *Snapshotter) Restore(ctx context.Context, sessionID, anchor string) error {
	if !s.isGitRepo(ctx) {
		return ErrNotGit
	}

	// Hold the lock across the whole restore so a concurrent MaybeSnapshot
	// (which also runs git against the same working tree) cannot interleave
	// destructive commands with the staging below.
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.lookupLocked(sessionID, anchor)
	if !ok {
		return ErrNothingToUndo
	}

	// 1. Prepare everything fallible that does NOT touch the working tree
	//    first: load the snapshot tree into a throwaway index (a fresh file
	//    git creates itself, so the lock never races). Only after this
	//    succeeds do the destructive steps start, which narrows the
	//    non-atomic window to checkout-index/clean.
	dir, idx, err := s.newTempIndex(ctx)
	if err != nil {
		return fmt.Errorf("undo: temp index: %w", err)
	}
	defer os.RemoveAll(dir)

	if _, err := s.runGit(ctx, idx, "read-tree", rec.Tree); err != nil {
		return fmt.Errorf("undo: git read-tree failed: %w", err)
	}

	// 2. Rewind HEAD and reset tracked files to the pre-turn state. This
	// also reverts any commits the turn created. When the checkpoint was
	// taken on an unborn HEAD (no commits yet) PreHead is empty: there is
	// no commit to rewind to, so the working-tree restore below is enough
	// to revert file changes (commits made during the turn, if any, are a
	// known limitation of unborn-HEAD undo).
	if rec.PreHead != "" {
		if _, err := s.runGit(ctx, "", "reset", "--hard", rec.PreHead); err != nil {
			return fmt.Errorf("undo: git reset failed: %w", err)
		}
	}

	// 3. Write every entry of the snapshot tree back into the working tree
	//    (overwriting modified files and recreating deleted/untracked
	//    pre-turn files).
	if _, err := s.runGit(ctx, idx, "checkout-index", "-fa"); err != nil {
		return fmt.Errorf("undo: git checkout-index failed: %w", err)
	}

	// 4. Remove files in the working tree that are not part of the
	//    snapshot (i.e. files created during the turn). The temp index is
	//    the source of truth for "cleanable", so only extras are removed.
	//    Exclude our own throwaway dir so clean never races its lock file.
	if _, err := s.runGit(ctx, idx, "clean", "-fd", "-e", filepath.Base(dir)); err != nil {
		return fmt.Errorf("undo: git clean failed: %w", err)
	}

	// 5. Drop the keep-alive ref; the tree now survives in the working tree.
	ref := path.Join(RefNamespace, sessionID, anchor)
	_, _ = s.runGit(ctx, "", "update-ref", "-d", ref)
	return nil
}

// Remove deletes a single checkpoint (and its git ref) from the index.
func (s *Snapshotter) Remove(sessionID, anchor string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs := s.loadLocked(sessionID)
	out := recs[:0]
	for _, r := range recs {
		if r.Anchor == anchor {
			ref := path.Join(RefNamespace, sessionID, anchor)
			_, _ = s.runGit(context.Background(), "", "update-ref", "-d", ref)
			continue
		}
		out = append(out, r)
	}
	if len(out) != len(recs) {
		s.saveLocked(sessionID, out)
	}
}

// Lookup returns the checkpoint captured for the turn opened by anchor, or nil
// when that turn has none: it changed no files, or it has been evicted from the
// retention window. Callers use nil to fall back to a conversation-only
// rollback.
func (s *Snapshotter) Lookup(sessionID, anchor string) (*Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.lookupLocked(sessionID, anchor)
	if !ok {
		return nil, nil
	}
	return &rec, nil
}

// RemoveFrom deletes the checkpoint identified by anchor together with every
// checkpoint captured after it, dropping their keep-alive refs. Rolling the
// working tree back to an older turn invalidates the newer snapshots: they
// describe states the tree no longer has, so keeping them would let a later
// undo restore a tree that erases the rollback that just happened.
func (s *Snapshotter) RemoveFrom(sessionID, anchor string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs := s.loadLocked(sessionID)
	cut := -1
	for i := range recs {
		if recs[i].Anchor == anchor {
			cut = i
			break
		}
	}
	if cut < 0 {
		return
	}
	ctx := context.Background()
	for _, r := range recs[cut:] {
		_, _ = s.runGit(ctx, "", "update-ref", "-d", path.Join(RefNamespace, sessionID, r.Anchor))
	}
	s.saveLocked(sessionID, append([]Record(nil), recs[:cut]...))
}

// PurgeSession removes every checkpoint and git ref for a session. Called
// when a session is deleted so undo data does not leak.
func (s *Snapshotter) PurgeSession(sessionID string) {
	// The session ID reaches us from an HTTP path segment, so it may carry
	// ".." or a separator once percent-decoded. path.Join below would then
	// clean the namespace into a different tree (sessionID="../../heads"
	// yields "refs/heads") and the loop at the end would delete refs that
	// have nothing to do with undo. Only a single clean component is
	// addressable.
	if !isSingleRefComponent(sessionID) {
		slog.Warn("Undo purge skipped: invalid session id", "session", sessionID)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.indexCache, sessionID)
	delete(s.indexLoaded, sessionID)

	// Delete all refs under the session namespace.
	ns := path.Join(RefNamespace, sessionID)
	refs, err := s.runGit(context.Background(), "", "for-each-ref", "--format=%(refname)", ns)
	if err == nil {
		for _, ref := range strings.Split(refs, "\n") {
			ref = strings.TrimSpace(ref)
			if ref == "" {
				continue
			}
			_, _ = s.runGit(context.Background(), "", "update-ref", "-d", ref)
		}
	}

	_ = os.Remove(s.indexPath(sessionID))
}

// --- index persistence -------------------------------------------------------

func (s *Snapshotter) indexPath(sessionID string) string {
	return filepath.Join(s.indexDir, sanitize(sessionID)+".json")
}

func (s *Snapshotter) loadLocked(sessionID string) []Record {
	if s.indexLoaded[sessionID] {
		return s.indexCache[sessionID]
	}
	s.indexLoaded[sessionID] = true
	data, err := os.ReadFile(s.indexPath(sessionID))
	if err != nil {
		s.indexCache[sessionID] = nil
		return nil
	}
	var recs []Record
	if err := json.Unmarshal(data, &recs); err != nil {
		slog.Warn("Undo index corrupt; ignoring", "session", sessionID, "error", err)
		s.indexCache[sessionID] = nil
		return nil
	}
	s.indexCache[sessionID] = recs
	return recs
}

func (s *Snapshotter) saveLocked(sessionID string, recs []Record) {
	s.indexCache[sessionID] = recs
	if err := os.MkdirAll(s.indexDir, 0o755); err != nil {
		slog.Warn("Undo index write failed: mkdir", "error", err)
		return
	}
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		slog.Warn("Undo index write failed: marshal", "error", err)
		return
	}
	// Write atomically (tmp + rename) so a crash mid-write can never leave a
	// truncated JSON behind — loadLocked treats corrupt indexes as empty,
	// which would silently discard every checkpoint of the session.
	final := s.indexPath(sessionID)
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		slog.Warn("Undo index write failed", "session", sessionID, "error", err)
		return
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		slog.Warn("Undo index write failed: rename", "session", sessionID, "error", err)
	}
}

func (s *Snapshotter) lookupLocked(sessionID, anchor string) (Record, bool) {
	recs := s.loadLocked(sessionID)
	for _, r := range recs {
		if r.Anchor == anchor {
			return r, true
		}
	}
	return Record{}, false
}

// --- git helpers -------------------------------------------------------------

func (s *Snapshotter) isGitRepo(ctx context.Context) bool {
	_, err := s.runGit(ctx, "", "rev-parse", "--is-inside-work-tree")
	return err == nil
}

// runGit runs a git command with the working directory set to the snapshotter
// working dir. When indexFile is non-empty it is supplied as GIT_INDEX_FILE so
// the real index is never touched. Commit identity is pinned via env so
// commit-tree never fails on a machine without git user config.
func (s *Snapshotter) runGit(ctx context.Context, indexFile string, args ...string) (string, error) {
	out, err := s.gitCommand(ctx, indexFile, args...).Output()
	if err != nil {
		// Surface git's stderr (captured by Output into ExitError.Stderr) so
		// failures carry the actual reason, not just "exit status N".
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// runGitStdin is runGit with input fed to the command's stdin, for the one
// caller that streams data in (cat-file --batch-check reads object names).
func (s *Snapshotter) runGitStdin(ctx context.Context, input string, args ...string) (string, error) {
	cmd := s.gitCommand(ctx, "", args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitCommand builds a git invocation with the working dir and identity env
// shared by runGit / runGitStdin.
func (s *Snapshotter) gitCommand(ctx context.Context, indexFile string, args ...string) *exec.Cmd {
	cmd := executil.CommandContext(ctx, "git", args...)
	cmd.Dir = s.workingDir
	env := append(
		os.Environ(),
		"GIT_AUTHOR_NAME=tigerAgent",
		"GIT_AUTHOR_EMAIL=undo@tigeragent.local",
		"GIT_COMMITTER_NAME=tigerAgent",
		"GIT_COMMITTER_EMAIL=undo@tigeragent.local",
	)
	if indexFile != "" {
		// git (Git for Windows) mis-parses backslashes in GIT_INDEX_FILE,
		// so always hand it a forward-slash path.
		env = append(env, "GIT_INDEX_FILE="+filepath.ToSlash(indexFile))
	}
	cmd.Env = env
	return cmd
}

// isSingleRefComponent reports whether id can be used as exactly one path
// component of a git ref namespace: non-empty, no separators, no ".."/".".
func isSingleRefComponent(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	if strings.ContainsAny(id, `/\`) {
		return false
	}
	return id == path.Base(id)
}

// sanitize makes a session ID safe to use as a filename component.
func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}
