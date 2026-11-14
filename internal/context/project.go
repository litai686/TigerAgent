package context

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ProjectStore is the cross-session project memory tier ("Rail 0.5"): durable
// constraints and decisions that must survive not only in-session compression
// but SESSION BOUNDARIES. Session-level anchors (Rail 0) die with their
// session; on a large project split across many sessions, that loses exactly
// the low-frequency / high-stakes knowledge ("never touch module X", "we
// chose approach Y because Z") a later session most needs. Every compaction
// syncs its durable anchors here, and every turn of every session injects the
// rendered block, so a decision made in session 1 still constrains session 40.
//
// Persistence is a single JSON file (project_memory.json) in the workspace
// data directory, written atomically (temp + rename). A nil *ProjectStore is
// valid and inert, so in-memory managers need no branching.
type ProjectStore struct {
	mu    sync.Mutex
	path  string
	store *AnchorStore
}

const (
	// projectMemoryFile is the on-disk name, kept beside tigerAgent.db and
	// rail3.db in the workspace data directory.
	projectMemoryFile = "project_memory.json"
	// projectAnchorBudget bounds the rendered project memory. It is larger
	// than the per-session default because it accumulates across the whole
	// project's lifetime; lowest-salience entries drop first on overflow.
	projectAnchorBudget = 1024
)

// NewProjectStore opens (or lazily creates) the project memory under dir,
// re-hydrating from a previous run's file when present. An empty dir returns
// nil: the caller runs without a cross-session tier.
func NewProjectStore(dir string) *ProjectStore {
	if dir == "" {
		return nil
	}
	path, err := filepath.Abs(filepath.Join(dir, projectMemoryFile))
	if err != nil {
		path = filepath.Clean(filepath.Join(dir, projectMemoryFile))
	}
	p := &ProjectStore{
		path:  path,
		store: NewAnchorStore(),
	}
	if data, err := os.ReadFile(p.path); err == nil {
		// A corrupt file is treated as empty rather than fatal: project
		// memory is an enhancement, never a startup blocker.
		_ = p.store.FromJSON(data)
	}
	return p
}

// projectDurable reports whether an anchor kind is worth keeping across
// sessions. Constraints and decisions are; goals, facts and open states are
// session-scoped (goals change per task, facts/paths go stale quickly and
// would flood the budget with noise).
func projectDurable(k Kind) bool {
	return k == KindConstraint || k == KindDecision
}

// Sync merges the durable subset of anchors into the project memory, trims to
// budget, and persists the result atomically. Nil-safe. Callers treat errors
// as best-effort: a failed persist must never break a summarization step.
func (p *ProjectStore) Sync(anchors []Anchor) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := false
	for _, a := range anchors {
		if !projectDurable(a.Kind) {
			continue
		}
		p.store.Upsert(a)
		changed = true
	}
	if !changed {
		return nil
	}
	// Project-tier overflow drops lowest salience; there is no further tier
	// to downgrade into, and the session-level Rail 3 archive already keeps
	// the full originating text recallable.
	p.store.CompactToBudget(projectAnchorBudget)
	return p.persistLocked()
}

// Anchors returns a snapshot of the stored project anchors. Nil-safe.
func (p *ProjectStore) Anchors() []Anchor {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.store.All()
}

// Replace overwrites the project memory with anchors and persists the result.
// It backs the desktop editor, so it applies the same rules as Sync: only
// durable kinds are kept, empties are dropped, duplicates merge by key, and
// the list is trimmed to the project budget. Nil-safe.
func (p *ProjectStore) Replace(anchors []Anchor) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	next := NewAnchorStore()
	for _, a := range anchors {
		if !projectDurable(a.Kind) || strings.TrimSpace(a.Value) == "" {
			continue
		}
		next.Upsert(a)
	}
	next.CompactToBudget(projectAnchorBudget)
	p.store = next
	return p.persistLocked()
}

// persistLocked writes the current store atomically (temp + rename). Callers
// must hold p.mu.
func (p *ProjectStore) persistLocked() error {
	data, err := p.store.ToJSON()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p.path), filepath.Base(p.path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, p.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// projectMemoryHeader labels the injected block; distinct from anchorHeader
// so ParseAnchorsFromText (session-level resume) never re-ingests it.
const projectMemoryHeader = "## Project Memory (cross-session, durable)"

// Render returns the injectable project-memory block, or "" when empty.
func (p *ProjectStore) Render() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	all := p.store.All()
	if len(all) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(projectMemoryHeader + "\n")
	sb.WriteString("Durable constraints and decisions accumulated across this project's earlier sessions. Follow the constraints; respect prior decisions unless the user or the current code state overrides them:\n")
	for _, a := range sortedForRender(all) {
		sb.WriteString(anchorLine(a))
		sb.WriteString("\n")
	}
	return sb.String()
}

// Len returns the number of stored project anchors. Nil-safe.
func (p *ProjectStore) Len() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.store.Len()
}

// sortedForRender orders anchors kind-then-key, matching renderAnchors so the
// block is byte-stable across runs (prompt-cache friendly).
func sortedForRender(all []Anchor) []Anchor {
	out := make([]Anchor, len(all))
	copy(out, all)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Key < out[j].Key
	})
	return out
}
