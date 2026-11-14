package context

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

func TestProjectStoreNilSafe(t *testing.T) {
	var p *ProjectStore
	require.NoError(t, p.Sync([]Anchor{{Kind: KindConstraint, Value: "x"}}))
	require.Equal(t, "", p.Render())
	require.Equal(t, 0, p.Len())
	require.Nil(t, NewProjectStore(""))
}

func TestProjectStoreConcurrentSyncPreservesAllAnchors(t *testing.T) {
	dir := t.TempDir()
	shared := NewProjectStore(dir)
	stores := []*ProjectStore{shared, shared}

	var wg sync.WaitGroup
	errs := make(chan error, len(stores))
	for i, store := range stores {
		i, store := i, store
		wg.Go(func() {
			errs <- store.Sync([]Anchor{{
				Kind:     KindConstraint,
				Value:    "constraint from worker " + string(rune('A'+i)),
				Salience: 1,
			}})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	fresh := NewProjectStore(dir)
	block := fresh.Render()
	require.Contains(t, block, "constraint from worker A")
	require.Contains(t, block, "constraint from worker B")
	entries, err := filepath.Glob(filepath.Join(dir, projectMemoryFile+".*.tmp"))
	require.NoError(t, err)
	require.Empty(t, entries)
}

// TestProjectStoreSyncFiltersAndPersists verifies that only durable kinds
// (constraints/decisions) cross the session boundary, and that a fresh store
// over the same directory re-hydrates them from disk.
func TestProjectStoreSyncFiltersAndPersists(t *testing.T) {
	dir := t.TempDir()
	p := NewProjectStore(dir)
	require.NotNil(t, p)

	require.NoError(t, p.Sync([]Anchor{
		{Kind: KindConstraint, Value: "never commit secrets", Salience: 1.0},
		{Kind: KindDecision, Value: "use five-rail architecture", Why: "resists key-info loss", Salience: 0.9},
		{Kind: KindGoal, Value: "session-scoped goal", Salience: 0.95},
		{Kind: KindFact, Value: "path: /tmp/x", Salience: 0.85},
	}))
	require.Equal(t, 2, p.Len(), "goals and facts must NOT cross sessions")

	block := p.Render()
	require.Contains(t, block, projectMemoryHeader)
	require.Contains(t, block, "never commit secrets")
	require.Contains(t, block, "(why: resists key-info loss)")
	require.NotContains(t, block, "session-scoped goal")

	// Simulate a new session/process: a fresh store re-hydrates from disk.
	fresh := NewProjectStore(dir)
	require.Equal(t, 2, fresh.Len())
	require.Contains(t, fresh.Render(), "never commit secrets")
	require.FileExists(t, filepath.Join(dir, projectMemoryFile))
}

// TestManagerCompactSyncsProjectMemory: a constraint extracted while
// compacting session A must be visible in the project memory block that
// session B's turns inject.
func TestManagerCompactSyncsProjectMemory(t *testing.T) {
	dir := t.TempDir()
	m := NewManager()
	m.Project = NewProjectStore(dir)

	m.Compact("session-a", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "You must never edit the crush source directory."},
		},
	}})

	block := m.ProjectRender()
	require.Contains(t, block, "never edit the crush source directory",
		"a session-A constraint must surface in the cross-session block")

	// A separate manager (new process, session B) sees the same memory.
	m2 := NewManager()
	m2.Project = NewProjectStore(dir)
	require.Contains(t, m2.ProjectRender(), "never edit the crush source directory")
}

// TestManagerCompactSkipsProjectMemorySync: options.project_memory_sync=false
// must stop a compaction from persisting new entries, while entries already
// stored keep being rendered into every turn. The session-scoped Rail 0
// anchor is unaffected: only the cross-session sync is gated.
func TestManagerCompactSkipsProjectMemorySync(t *testing.T) {
	dir := t.TempDir()
	m := NewManager()
	m.Project = NewProjectStore(dir)
	m.ProjectMemorySync = func() bool { return false }

	m.Compact("session-a", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "You must never edit the crush source directory."},
		},
	}})

	require.Equal(t, 0, m.Project.Len(), "sync disabled: nothing may be persisted")
	require.NotContains(t, m.ProjectRender(), "never edit the crush source directory")
	require.NoFileExists(t, filepath.Join(dir, projectMemoryFile),
		"a disabled sync must not even create the file")
	require.Greater(t, m.AnchorsFor("session-a").Len(), 0,
		"the session-scoped Rail 0 anchor must still be extracted")

	// Re-enabling sync persists on the next compaction, and disabling again
	// only stops new entries — what is stored keeps being injected.
	m.ProjectMemorySync = func() bool { return true }
	m.Compact("session-a", []message.Message{{
		ID:   "u2",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "You must never edit the crush source directory."},
		},
	}})
	require.Contains(t, m.ProjectRender(), "never edit the crush source directory")

	m.ProjectMemorySync = func() bool { return false }
	require.Contains(t, m.ProjectRender(), "never edit the crush source directory",
		"existing entries keep being rendered while the sync is off")
}

// TestCompactToBudgetEvictsToRail3: anchors squeezed out by the session
// budget are downgraded into the Rail 3 archive (recallable), not dropped.
func TestCompactToBudgetEvictsToRail3(t *testing.T) {
	m := NewManager()
	m.AnchorBudget = 40 // tiny budget forces eviction

	// One high-salience constraint plus low-salience facts that will be
	// evicted by the tiny budget.
	m.Compact("s", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "You must always run the full test suite. " +
				"The build artifact lives at /opt/build/output/artifact-explorer-alpha.bin. " +
				"The staging config lives at /etc/staging/config-explorer-alpha.yaml."},
		},
	}})

	anchors := m.AnchorsFor("s")
	require.Greater(t, anchors.Len(), 0, "Rail 0 must never be emptied")
	// Note: the rendered block may still exceed the tiny budget — the
	// keep-at-least-one contract retains the most important anchor even when
	// it alone overflows. What matters here is that eviction HAPPENED and
	// went to Rail 3, asserted below.

	// Whatever fell out of Rail 0 must be recallable from Rail 3, archived
	// as a dedicated "anchor:" entry (not merely via the original message).
	entries := m.Recall("s", "artifact-explorer-alpha staging config", 10)
	require.NotEmpty(t, entries)
	foundAnchorEntry := false
	for _, e := range entries {
		if strings.HasPrefix(e.ID, "anchor:") {
			foundAnchorEntry = true
			require.Contains(t, e.Text, "- [", "downgraded anchors keep their kind tag")
		}
	}
	require.True(t, foundAnchorEntry, "evicted anchors must be archived as anchor: entries in Rail 3")
}

// TestAnchorStoreCompactToBudgetReturnsEvicted verifies the eviction contract
// directly: kept + evicted partitions the original set, highest salience wins.
func TestAnchorStoreCompactToBudgetReturnsEvicted(t *testing.T) {
	s := NewAnchorStore()
	s.Upsert(Anchor{Kind: KindConstraint, Value: "critical constraint", Salience: 1.0})
	s.Upsert(Anchor{Kind: KindFact, Value: "minor fact one with some padding text", Salience: 0.5})
	s.Upsert(Anchor{Kind: KindFact, Value: "minor fact two with some padding text", Salience: 0.4})

	evicted := s.CompactToBudget(20)
	require.NotEmpty(t, evicted, "tiny budget must evict")
	require.Greater(t, s.Len(), 0, "store must never be emptied")
	for _, a := range evicted {
		require.NotEqual(t, "critical constraint", a.Value,
			"highest-salience anchor must survive eviction")
	}
	require.Equal(t, 3, s.Len()+len(evicted), "kept+evicted must partition the set")
}

func TestProjectStoreReplaceFiltersAndPersists(t *testing.T) {
	dir := t.TempDir()
	p := NewProjectStore(dir)
	p.Sync([]Anchor{{Kind: KindConstraint, Value: "keep me"}})

	require.NoError(t, p.Replace([]Anchor{
		{Kind: KindConstraint, Value: "new constraint"},
		{Kind: KindDecision, Value: "new decision", Why: "because"},
		{Kind: KindFact, Value: "session scoped, dropped"},
		{Kind: KindConstraint, Value: "   "},
	}))

	got := p.Anchors()
	require.Len(t, got, 2, "only durable kinds with values survive")

	fresh := NewProjectStore(dir)
	values := make([]string, 0, 2)
	for _, a := range fresh.Anchors() {
		values = append(values, a.Value)
	}
	require.ElementsMatch(t, []string{"new constraint", "new decision"}, values, "replacement is persisted")
	require.NotContains(t, strings.Join(values, ","), "keep me", "replace drops anchors that are gone from the list")
}
