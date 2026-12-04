package context

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/tokencount"
)

// defaultAnchorTokenBudget is the per-session Rail 0 budget used when the
// caller does not scale it with the model's context window.
const defaultAnchorTokenBudget = 512

// Manager owns all five rails for a single session and is the single entry
// point the agent uses. Rails 1 (working memory) and 2 (episodic summary) are
// owned by the caller; this manager provides Rail 0 (anchors), Rail 3
// (retrieval index) and Rail 4 (externalized state), plus the Salience Gate
// that promotes content from the compressible rails into Rail 0.
type Manager struct {
	// anchors holds the Rail 0 store PER SESSION. A single Manager serves
	// every session of a sessionAgent, so a shared store would leak one
	// session's constraints/decisions into another session's anchor block
	// and make all sessions compete for one token budget. Access via
	// AnchorsFor; guarded by anchorsMu.
	anchorsMu sync.Mutex
	anchors   map[string]*AnchorStore
	Index     Index
	States    *StateStore
	Extractor Extractor
	// EntityIndex is the optional entity-weighted sparse retriever fused with
	// Index via RRF. It promotes code entities (paths, symbols, IDs) above
	// incidental n-gram overlap so the right archived detail surfaces. Nil
	// disables it (Index alone is used, preserving the pure n-gram behavior).
	EntityIndex Index
	// Expander rewrites the recall query into variants before retrieval
	// (LLM query expansion). Nil means no expansion. It is the no-embedding
	// answer to paraphrase recall: every variant is fused via RRF.
	Expander QueryExpander
	// Store durably persists archived Rail 3 history (text + optional vector)
	// so recall survives process restarts. A nil store makes the Manager
	// operate in-memory only; recall still works within a single session.
	Store EntryStore
	// Project is the cross-session project memory tier: durable
	// constraints/decisions synced at every compaction and injected into
	// every session's turns. Nil disables the tier (in-memory mode).
	Project *ProjectStore
	// AnchorBudget overrides the per-session Rail 0 token budget. 0 uses
	// defaultAnchorTokenBudget. It is a plain field with no lock: set it only
	// before concurrent use (tests, construction). Concurrent callers must
	// pass the budget through CompactWithBudget instead of writing here — the
	// Manager is shared by every session of an agent, so a per-Summarize
	// write would be a data race.
	AnchorBudget int
	// FactBlock pins the deterministic [Session Facts] block (files touched,
	// commits, archived #N refs) onto each summary. Plain field with no lock,
	// same rules as AnchorBudget: NewManagerWithStore enables it, the agent
	// disables it when the user opts out via config.
	FactBlock bool
	// ProjectMemorySync reports whether a compaction may merge durable
	// constraints/decisions into the cross-session project store. Nil means
	// enabled. It is a callback rather than a bool because the manager — and
	// the agent holding it — outlives individual config changes: the
	// coordinator builds its agent once at startup, so a bool captured here
	// would keep the startup value until the process restarted. Evaluating
	// the live config per compaction makes options.project_memory_sync take
	// effect on the very next compaction, including on the manual /summarize
	// path, which reuses the cached agent. Disabling only stops new entries:
	// the tier keeps rendering what is already stored.
	ProjectMemorySync func() bool
	// facts holds the per-session fact ledger, guarded by factsMu. Same
	// lifecycle as anchors: one ledger per session, merged into every
	// compaction and never shared across sessions.
	factsMu sync.Mutex
	facts   map[string]*FactLedger
	// liveSummary is the session's current summary text (anchor/fact blocks
	// included), used to keep query-based recall from returning an archived
	// entry whose text the model already sees at index 0. Empty until the agent
	// loads or writes a summary. Guarded by summaryMu.
	summaryMu   sync.RWMutex
	liveSummary map[string]string
	// archive numbering (#N) — guarded by archiveMu. turnUsed is the set of
	// session-global indices already claimed by archived entries, so a reused
	// index (after an undo deleted messages) can never be handed out twice;
	// memEntries keeps the archived text when no durable store is attached so
	// #N recall still works in in-memory mode.
	archiveMu  sync.Mutex
	turnUsed   map[string]map[int]bool
	turnMax    map[string]int
	turnReady  map[string]bool
	memEntries map[string]map[int]Entry
	// indexSet is the Rail 3 retrieval state this manager reads and writes
	// (see NewManagerWithStoreKey). Always non-nil; registered process-wide
	// for managers sharing a data directory, private otherwise. Hydration
	// from the store is lazy — see ensureIndexesLoaded.
	indexSet *sharedIndexSet
	// indexRelease drops this manager's reference to a shared index set
	// (nil for private sets). Guarded by indexReleaseOnce so Close stays
	// idempotent.
	indexRelease     func()
	indexReleaseOnce sync.Once
}

// NewManagerWithStore returns a manager wired with the default offline
// components. Rail 3 uses the CJK-aware NgramIndex so Chinese recall works
// without an embedding model. The index is hydrated from store lazily, on the
// first recall or compaction (see ensureIndexesLoaded).
//
// Indexes are private to this manager. Callers that build several managers for
// the same data directory (the coder agent and the task sub-agent of a
// coordinator) should use NewManagerWithStoreKey so they share one copy.
func NewManagerWithStore(store EntryStore) *Manager {
	return newManager(store, "")
}

// NewManagerWithStoreKey builds a manager whose Rail 3 indexes are shared by
// every manager using the same indexKey (the data directory). Hydration is
// lazy: the first manager to recall or compact loads the archive once, and
// every later manager reuses that index without paying for its own copy.
func NewManagerWithStoreKey(store EntryStore, indexKey string) *Manager {
	return newManager(store, indexKey)
}

func newManager(store EntryStore, indexKey string) *Manager {
	m := &Manager{
		anchors:    make(map[string]*AnchorStore),
		States:     NewStateStore(),
		Extractor:  RuleExtractor{},
		Store:      store,
		facts:      make(map[string]*FactLedger),
		turnUsed:   make(map[string]map[int]bool),
		turnMax:    make(map[string]int),
		turnReady:  make(map[string]bool),
		memEntries: make(map[string]map[int]Entry),
		// Deterministic facts are on by default: they are code-extracted
		// (never model-written) and bounded, so the failure mode of a bad
		// guess is "a few extra lines in the summary".
		FactBlock: true,
	}
	if indexKey != "" && store != nil {
		set := acquireSharedIndexes(indexKey)
		m.indexSet = set
		m.indexRelease = func() { set.release(indexKey) }
	} else {
		m.indexSet = newIndexSet()
	}
	m.Index = m.indexSet.kw
	m.EntityIndex = m.indexSet.ent
	return m
}

// NewManager returns an in-memory manager (recall lost on restart). Prefer
// NewManagerWithStore when a data directory is available so history persists.
func NewManager() *Manager {
	return NewManagerWithStore(nil)
}

// ensureIndexesLoaded hydrates this manager's Rail 3 index from the store on
// first use. Construction stays cheap so an idle workspace (or a background
// one) never pays tens of megabytes for an archive it is not recalling from.
func (m *Manager) ensureIndexesLoaded() {
	if m.indexSet != nil {
		m.indexSet.ensureLoaded(m.Store)
	}
}

// addIndexed archives e into the retrieval indexes. The durable store is
// written by the caller.
func (m *Manager) addIndexed(e Entry) {
	m.ensureIndexesLoaded()
	m.Index.Add(e)
	if m.EntityIndex != nil {
		m.EntityIndex.Add(e)
	}
}

// AnchorsFor returns the Rail 0 anchor store for sessionID, creating it on
// first use. Each session has its own store and its own token budget so
// anchors never leak across sessions.
func (m *Manager) AnchorsFor(sessionID string) *AnchorStore {
	m.anchorsMu.Lock()
	defer m.anchorsMu.Unlock()
	if m.anchors == nil {
		m.anchors = make(map[string]*AnchorStore)
	}
	s, ok := m.anchors[sessionID]
	if !ok {
		s = NewAnchorStore()
		m.anchors[sessionID] = s
	}
	return s
}

// Compact runs the Salience Gate over the messages about to be compressed:
//
//   - Rail 0: extracts protected anchors (constraints/goals/decisions/facts)
//     via the configured Extractor and merges them into the session's
//     never-compress store, then trims to budget so anchors never grow
//     unbounded. Prior summary messages are not re-extracted: their rendered
//     anchor block is parsed back verbatim instead, so anchors survive
//     re-summarization (and process restarts) without regex-mangled
//     duplicates.
//   - Rail 3: archives the full text of those messages into the retrieval index
//     so "lost" detail becomes "recallable". Summary messages are archived
//     with their anchor block stripped (the live block is re-pinned onto the
//     new summary separately).
//
// CompactResult is what a compaction produces for the surviving context: the
// Rail 0 anchor block and the deterministic facts block, both already stripped
// from the archived text so they are never stored or summarized twice.
type CompactResult struct {
	Anchors string
	Facts   string
}

// It returns the rendered anchor block to inject into the surviving context.
func (m *Manager) Compact(sessionID string, msgs []message.Message) string {
	return m.CompactWithBudget(sessionID, msgs, m.AnchorBudget, nil).Anchors
}

// CompactWithBudget is Compact with an explicit Rail 0 token budget
// (<=0 falls back to AnchorBudget, then defaultAnchorTokenBudget). Concurrent
// callers (one Manager serves every session of an agent) must use this
// instead of writing AnchorBudget, which is unsynchronized.
//
// indexByMessageID maps a message id to its session-global #N (its position in
// the session's message order). When supplied, archived entries are numbered
// with it so summary references resolve back to the exact entry; nil keeps the
// slice-local turn (callers with no session view, mostly tests).
func (m *Manager) CompactWithBudget(sessionID string, msgs []message.Message, budget int, indexByMessageID map[string]int) CompactResult {
	anchors := m.AnchorsFor(sessionID)
	facts := m.FactsFor(sessionID)
	texts := make([]string, len(msgs))
	regular := make([]message.Message, 0, len(msgs))
	for i, msg := range msgs {
		text := msg.Content().Text
		if msg.IsSummaryMessage {
			anchors.Merge(ParseAnchorsFromText(text))
			facts.MergeFromText(text)
			// Stripping the anchor block also removes the facts block that
			// follows it (both sit between the same "---" fences); the second
			// call covers a facts block rendered without anchors.
			text = StripFactBlock(StripAnchorBlock(text))
		} else {
			regular = append(regular, msg)
			// Archive the searchable projection, not just the text part: tool
			// results and tool-call arguments are the bulk of a coding
			// session's detail and used to be dropped here entirely (see
			// ArchiveText).
			text = ArchiveText(msg)
		}
		texts[i] = text
	}
	if m.Extractor != nil {
		anchors.Merge(m.Extractor.Extract(regular))
	}
	if m.FactBlock {
		facts.MergeFromMessages(regular, nil)
	}
	// Cross-session tier: sync durable anchors (constraints/decisions) into
	// the project memory BEFORE budget trimming, so a constraint evicted
	// from the session store still persists at the project level.
	// Best-effort: a failed persist must never break a summarization step.
	// options.project_memory_sync=false turns the auto-extraction off: this
	// compaction adds nothing to the project memory, while entries already
	// stored keep being rendered into every turn (ProjectRender is untouched).
	// Evaluated here, not at construction, so flipping the switch applies to
	// the next compaction even though the agent (and this manager) is cached.
	if m.ProjectMemorySync == nil || m.ProjectMemorySync() {
		_ = m.Project.Sync(anchors.All())
	}
	// Prevent unbounded anchor accumulation across many summarizations.
	// The default 512 tokens (~2KB of stored anchors) per session is
	// generous for any realistic session; the lowest-salience facts drop
	// first while constraints and goals survive. Evicted anchors are
	// DOWNGRADED into the Rail 3 archive below — recallable, not lost.
	if budget <= 0 {
		budget = m.AnchorBudget
	}
	if budget <= 0 {
		budget = defaultAnchorTokenBudget
	}
	evicted := anchors.CompactToBudget(budget)
	for _, a := range evicted {
		// Anchors have no message turn; -1 keeps the recall header from
		// mislabeling them as "turn 0". A zero UpdatedAt (never merged) gets
		// the eviction time so the freshness stamp is never blank.
		createdAt := a.UpdatedAt
		if createdAt <= 0 {
			createdAt = time.Now().Unix()
		}
		e := Entry{
			ID:        "anchor:" + a.Key,
			SessionID: sessionID,
			Text:      anchorLine(a),
			Turn:      -1,
			CreatedAt: createdAt,
		}
		m.addIndexed(e)
		if m.Store != nil {
			m.Store.Save(e, nil)
		}
	}
	var archivedMin, archivedMax = -1, -1
	for i, msg := range msgs {
		text := texts[i]
		if text == "" {
			continue
		}
		turn := i
		if idx, ok := indexByMessageID[msg.ID]; ok {
			turn = m.claimTurn(sessionID, idx)
		} else if indexByMessageID != nil {
			// The caller has a session view but this message is not in it
			// (deleted mid-flight): -1 marks it unaddressable rather than
			// handing out a number that points at something else.
			turn = -1
		} else {
			// No session view (plain Compact callers, mostly tests): keep the
			// slice-local index, but claim it so a repeated Compact cannot hand
			// out a #N that already points at another entry (claimTurn bumps to
			// max+1 on a collision, preserving the one-to-one invariant).
			turn = m.claimTurn(sessionID, turn)
		}
		if turn >= 0 {
			if archivedMin < 0 || turn < archivedMin {
				archivedMin = turn
			}
			if turn > archivedMax {
				archivedMax = turn
			}
		}
		e := Entry{
			ID:        msg.ID,
			SessionID: sessionID,
			Text:      text,
			Turn:      turn,
			CreatedAt: msg.CreatedAt,
		}
		m.addIndexed(e)
		// Phase B: durably persist the archived text so recall survives
		// restarts. Best-effort: a persistence failure must never break a
		// summarization step.
		if m.Store != nil {
			m.Store.Save(e, nil)
		} else if turn >= 0 {
			m.archiveMu.Lock()
			if m.memEntries[sessionID] == nil {
				m.memEntries[sessionID] = make(map[int]Entry)
			}
			m.memEntries[sessionID][turn] = e
			m.archiveMu.Unlock()
		}
	}
	factsBlock := ""
	if archivedMin >= 0 {
		// The addressable range widens monotonically: entries archived by an
		// earlier compaction stay reachable, so the block reports the union.
		facts.NoteArchived(archivedMin, archivedMax)
	}
	if m.FactBlock {
		factsBlock = facts.Render()
	}
	return CompactResult{Anchors: anchors.Render(), Facts: factsBlock}
}

// ArchiveOriginal pins a message's pre-truncation text into Rail 3 without
// assigning a #N. It exists for the agent's outlier path: when a single kept
// message is too large to leave a work window, the agent truncates it in place
// instead of running another full compaction, and the original must stay
// recallable (by query) because the live text is now only a fragment.
//
// The entry uses Turn -1, the same "not addressable by #N" sentinel evicted
// anchors use, so range/expand never hand out a number that points at no
// message.
func (m *Manager) ArchiveOriginal(sessionID, id, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	e := Entry{
		ID:        "orig:" + id,
		SessionID: sessionID,
		Text:      tokencount.Truncate(text, maxArchiveEntryTokens),
		Turn:      -1,
		CreatedAt: time.Now().Unix(),
	}
	m.addIndexed(e)
	if m.Store != nil {
		m.Store.Save(e, nil)
	}
}

// SetLiveSummary records the session's current summary text so query-based
// recall can skip entries the model is already looking at. The agent sets it
// whenever it loads a session with a summary (including after a restart) and
// after each compaction writes a new one. An empty text clears it.
func (m *Manager) SetLiveSummary(sessionID, text string) {
	m.summaryMu.Lock()
	defer m.summaryMu.Unlock()
	if text == "" {
		delete(m.liveSummary, sessionID)
		return
	}
	if m.liveSummary == nil {
		m.liveSummary = make(map[string]string)
	}
	m.liveSummary[sessionID] = text
}

// liveSummaryFor returns the session's live summary text ("" when none).
func (m *Manager) liveSummaryFor(sessionID string) string {
	m.summaryMu.RLock()
	defer m.summaryMu.RUnlock()
	return m.liveSummary[sessionID]
}

// inLiveSummary reports whether an archived text is already visible verbatim
// inside the session's live summary. Short texts are never treated as a match:
// a 10-char snippet that happens to appear there is not evidence of duplication.
func (m *Manager) inLiveSummary(summary, text string) bool {
	return summary != "" && len(text) >= 40 && strings.Contains(summary, text)
}

// dropLiveSummary removes ranked entries already present in the live summary,
// the same rule the passive recall path applies through its Exclude callback.
// The model-driven recall tool had no equivalent, so a query could re-inject a
// decision the summary already spelled out.
func (m *Manager) dropLiveSummary(sessionID string, entries []RankedEntry) []RankedEntry {
	summary := m.liveSummaryFor(sessionID)
	if summary == "" {
		return entries
	}
	out := entries[:0]
	for _, e := range entries {
		if m.inLiveSummary(summary, e.Text) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// FactsFor returns the per-session deterministic fact ledger, creating it on
// first use. Same lifecycle and locking shape as AnchorsFor.
func (m *Manager) FactsFor(sessionID string) *FactLedger {
	m.factsMu.Lock()
	defer m.factsMu.Unlock()
	if m.facts == nil {
		m.facts = make(map[string]*FactLedger)
	}
	l, ok := m.facts[sessionID]
	if !ok {
		l = NewFactLedger()
		m.facts[sessionID] = l
	}
	return l
}

// MergeReadFiles records the files read in this session into its fact ledger.
// Split from Compact because the authoritative source (the persisted
// read_files table) lives outside the archive messages, and because the
// category is opt-in.
func (m *Manager) MergeReadFiles(sessionID string, paths []string) {
	if len(paths) == 0 {
		return
	}
	m.FactsFor(sessionID).MergeReadFiles(paths)
}

// MergeFacts records the deterministic facts of every message in msgs into the
// session ledger. The agent calls it with the WHOLE working context before a
// compaction renders its block: extraction used to run only over the range
// being compressed, so an edit/commit sitting in the kept tail — or in a
// message the post-compaction clamp then dropped — never reached
// [Session Facts]. MergeFromMessages dedupes, so re-scanning is safe.
func (m *Manager) MergeFacts(sessionID string, msgs []message.Message) {
	if !m.FactBlock || len(msgs) == 0 {
		return
	}
	m.FactsFor(sessionID).MergeFromMessages(msgs, nil)
}

// BackfillTurns rewrites the stored #N of a session's archived entries to the
// session-global indices, once per session per process. Entries whose message
// no longer exists (or has no index) become -1, the same "no turn" sentinel
// evicted anchors use. Without this an upgraded session would mix slice-local
// turns with global ones and a range/expand call could silently return the
// wrong entry — the one failure mode that must never happen here.
func (m *Manager) BackfillTurns(sessionID string, indexByMessageID map[string]int) {
	if m.Store == nil || indexByMessageID == nil {
		return
	}
	m.archiveMu.Lock()
	done := m.turnReady[sessionID]
	m.archiveMu.Unlock()
	if done {
		return
	}
	// Load outside the lock: the store serializes its own writes and a full
	// session load must not block another session's compaction.
	entries := m.Store.LoadAll(sessionID)

	m.archiveMu.Lock()
	if m.turnReady[sessionID] {
		m.archiveMu.Unlock()
		return
	}
	// Collect the rewrites under the lock, persist them after releasing it: a
	// slow disk must not block another session's #N recall for the duration of
	// a full-session rewrite.
	type pendingRewrite struct {
		entry Entry
		vec   []float32
	}
	var rewrites []pendingRewrite
	for _, se := range entries {
		want := -1
		if idx, ok := indexByMessageID[se.Entry.ID]; ok {
			want = idx
		}
		if se.Entry.Turn != want {
			e := se.Entry
			e.Turn = want
			rewrites = append(rewrites, pendingRewrite{entry: e, vec: se.Vec})
		}
		if want >= 0 {
			m.markTurnLocked(sessionID, want)
		}
	}
	m.turnReady[sessionID] = true
	m.archiveMu.Unlock()

	for _, r := range rewrites {
		m.Store.Save(r.entry, r.vec)
	}
}

// claimTurn assigns the session-global index for a newly archived entry,
// bumping to max+1 when the wanted index is already taken (an undo can delete
// the tail message that once owned it). Guarantees #N -> entry stays
// one-to-one.
func (m *Manager) claimTurn(sessionID string, want int) int {
	m.ensureTurnsLoaded(sessionID)
	m.archiveMu.Lock()
	defer m.archiveMu.Unlock()
	if want < 0 {
		want = 0
	}
	if m.turnUsed[sessionID][want] {
		want = m.turnMax[sessionID] + 1
	}
	m.markTurnLocked(sessionID, want)
	return want
}

// ensureTurnsLoaded hydrates the used-index set for a session that was never
// backfilled (tests, direct callers that skip BackfillTurns). The store read
// happens OUTSIDE archiveMu so a full session load cannot block another
// session's recall or archive.
func (m *Manager) ensureTurnsLoaded(sessionID string) {
	m.archiveMu.Lock()
	loaded := m.turnReady[sessionID]
	m.archiveMu.Unlock()
	if loaded {
		return
	}
	var entries []StoredEntry
	if m.Store != nil {
		entries = m.Store.LoadAll(sessionID)
	}
	m.archiveMu.Lock()
	defer m.archiveMu.Unlock()
	if m.turnReady[sessionID] {
		return
	}
	for _, se := range entries {
		if se.Entry.Turn >= 0 {
			m.markTurnLocked(sessionID, se.Entry.Turn)
		}
	}
	m.turnReady[sessionID] = true
}

func (m *Manager) markTurnLocked(sessionID string, turn int) {
	if turn < 0 {
		return
	}
	if m.turnUsed[sessionID] == nil {
		m.turnUsed[sessionID] = make(map[int]bool)
	}
	m.turnUsed[sessionID][turn] = true
	if turn > m.turnMax[sessionID] {
		m.turnMax[sessionID] = turn
	}
}

// ── #N recall (range / expand) ──

// RecallResult is what a range/expand call resolved, with the counts needed to
// report truncation and out-of-range requests honestly instead of returning a
// silently shorter list.
type RecallResult struct {
	Entries   []Entry
	Total     int // entries matching the request before paging/budget limits
	Shown     int
	Truncated bool
	Missing   []int // expand only: requested indices with no archived entry
	First     int   // lowest matching #N (inclusive), 0 when none
	Last      int   // highest matching #N (inclusive), 0 when none

	// Dropped names the #N values the token budget cut off this answer. They
	// stay archived and stay reachable with expand, so the caller learns which
	// entries it has not read instead of reading a short page as a complete one.
	Dropped []int
	// ClippedText reports that the per-entry cap shortened a returned entry, so
	// its text is a fragment rather than the whole entry.
	ClippedText bool
}

// RecallByRange returns archived entries whose session-global #N falls in
// [from, to], page pageSize at a time. Entries are ordered by #N.
func (m *Manager) RecallByRange(sessionID string, from, to, page, pageSize int, tokenBudget, maxEntryTokens int64) RecallResult {
	if from > to {
		from, to = to, from
	}
	matches := m.archivedTurnsInRange(sessionID, from, to)
	res := RecallResult{Total: len(matches)}
	if res.Total == 0 {
		return res
	}
	res.First, res.Last = matches[0], matches[len(matches)-1]
	if pageSize <= 0 {
		pageSize = 20
	}
	if page < 1 {
		page = 1
	}
	start := (page - 1) * pageSize
	if start >= len(matches) {
		res.Truncated = true
		return res
	}
	end := start + pageSize
	if end > len(matches) {
		end = len(matches)
	}
	res.Truncated = end < len(matches)
	pageTurns := matches[start:end]
	entries := m.loadTurns(sessionID, pageTurns)
	res.Entries, res.ClippedText = clipEntriesToBudget(entries, tokenBudget, maxEntryTokens)
	res.Shown = len(res.Entries)
	// The budget, not the page, is what cut this answer short. Name the entries
	// that did not fit: they are still archived and readable with expand, while
	// a silently short page reads as "those entries do not exist".
	// clipEntriesToBudget keeps a prefix, so the missing ones are the tail.
	for _, e := range entries[len(res.Entries):] {
		res.Dropped = append(res.Dropped, e.Turn)
	}
	if len(res.Dropped) > 0 {
		res.Truncated = true
	}
	return res
}

// RecallByIndex returns the archived entries for the requested #N indices, in
// the order requested. Indices with no entry are reported in Missing rather
// than silently dropped.
func (m *Manager) RecallByIndex(sessionID string, indices []int, tokenBudget, maxEntryTokens int64) RecallResult {
	res := RecallResult{Total: len(indices)}
	// Load the whole request in one go: a query per #N turns a five-entry expand
	// into five statements, which is what LoadByTurns exists to avoid.
	present := make([]int, 0, len(indices))
	for _, idx := range indices {
		if m.turnArchived(sessionID, idx) {
			present = append(present, idx)
		} else {
			res.Missing = append(res.Missing, idx)
		}
	}
	byTurn := make(map[int]Entry, len(present))
	for _, e := range m.loadTurns(sessionID, present) {
		byTurn[e.Turn] = e
	}
	// loadTurns sorts by #N and this method promises the order the caller asked
	// for, so restore it — and name an index that vanished in between rather
	// than dropping it silently.
	found := make([]Entry, 0, len(present))
	for _, idx := range present {
		e, ok := byTurn[idx]
		if !ok {
			res.Missing = append(res.Missing, idx)
			continue
		}
		found = append(found, e)
	}
	res.Entries, res.ClippedText = clipEntriesToBudget(found, tokenBudget, maxEntryTokens)
	res.Shown = len(res.Entries)
	res.Truncated = res.Shown < len(found)
	for _, e := range found[len(res.Entries):] {
		res.Dropped = append(res.Dropped, e.Turn)
	}
	return res
}

// archivedTurnsInRange returns the archived #N values of one session inside
// [from, to], ascending.
func (m *Manager) archivedTurnsInRange(sessionID string, from, to int) []int {
	m.ensureTurnsLoaded(sessionID)
	m.archiveMu.Lock()
	defer m.archiveMu.Unlock()
	used := m.turnUsed[sessionID]
	out := make([]int, 0, len(used))
	for t := range used {
		if t >= from && t <= to {
			out = append(out, t)
		}
	}
	sort.Ints(out)
	return out
}

func (m *Manager) turnArchived(sessionID string, turn int) bool {
	if turn < 0 {
		return false
	}
	m.ensureTurnsLoaded(sessionID)
	m.archiveMu.Lock()
	defer m.archiveMu.Unlock()
	return m.turnUsed[sessionID][turn]
}

// loadTurns fetches the archived entries for specific #N values, from the
// durable store when one is attached and from the in-memory archive otherwise.
func (m *Manager) loadTurns(sessionID string, turns []int) []Entry {
	if len(turns) == 0 {
		return nil
	}
	if m.Store != nil {
		stored := m.Store.LoadByTurns(sessionID, turns)
		out := make([]Entry, 0, len(stored))
		for _, se := range stored {
			out = append(out, se.Entry)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Turn < out[j].Turn })
		return out
	}
	m.archiveMu.Lock()
	defer m.archiveMu.Unlock()
	out := make([]Entry, 0, len(turns))
	for _, t := range turns {
		if e, ok := m.memEntries[sessionID][t]; ok {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Turn < out[j].Turn })
	return out
}

// clipEntriesToBudget applies a per-entry cap and a total budget, keeping the
// order intact. A call that asked for specific entries always gets the first
// one, so an oversized entry cannot produce an empty answer. clippedText
// reports that the per-entry cap shortened at least one kept entry, so the
// caller can say the text is partial instead of passing a fragment off as whole.
func clipEntriesToBudget(entries []Entry, tokenBudget, maxEntryTokens int64) (kept []Entry, clippedText bool) {
	out := make([]Entry, 0, len(entries))
	var used int64
	for _, e := range entries {
		if maxEntryTokens > 0 {
			capped := truncateRunesToTokens(e.Text, maxEntryTokens)
			if capped != e.Text {
				clippedText = true
			}
			e.Text = capped
		}
		t := approxTokens(e.Text)
		if tokenBudget > 0 && used+t > tokenBudget && len(out) > 0 {
			break
		}
		out = append(out, e)
		used += t
	}
	return out, clippedText
}

// Recall retrieves the most relevant archived history for a query, skipping
// entries already present verbatim in the session's live summary.
func (m *Manager) Recall(sessionID, query string, k int) []Entry {
	m.ensureIndexesLoaded()
	entries := m.Index.Search(sessionID, query, k)
	summary := m.liveSummaryFor(sessionID)
	if summary == "" {
		return entries
	}
	out := entries[:0]
	for _, e := range entries {
		if m.inLiveSummary(summary, e.Text) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// ProjectRender returns the injectable cross-session project memory block
// ("" when the tier is disabled or empty).
func (m *Manager) ProjectRender() string {
	return m.Project.Render()
}

// RecallText is a convenience wrapper returning the concatenated recalled text.
func (m *Manager) RecallText(sessionID, query string, k int) string {
	entries := m.Recall(sessionID, query, k)
	if len(entries) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, e := range entries {
		sb.WriteString(e.Text)
		sb.WriteString("\n\n")
	}
	return sb.String()
}

// RecallRanked returns RRF-fused scored history for query (top n from each
// retriever and each expanded query variant before fusion). It fuses the
// dense embedding ranking (when configured) with the sparse n-gram ranking and
// the entity-weighted ranking, so recall survives any single retriever missing
// on its own. When an Expander is set, the query is first expanded into
// variants and every variant contributes its ranked lists to the fusion.
func (m *Manager) RecallRanked(ctx context.Context, sessionID, query string, n int) []RankedEntry {
	if n <= 0 {
		n = 12
	}
	queries := m.expandQueries(ctx, query)
	var lists [][]RankedEntry
	for _, q := range queries {
		lists = append(lists, m.baseRanked(sessionID, q, n)...)
	}
	if len(lists) == 0 {
		return nil
	}
	return rrfFuse(lists...)
}

// baseRanked collects the per-query ranked lists from each active retriever.
func (m *Manager) baseRanked(sessionID, query string, n int) [][]RankedEntry {
	m.ensureIndexesLoaded()
	var lists [][]RankedEntry
	if m.Index == nil && m.EntityIndex == nil {
		return lists
	}
	if m.Index != nil {
		lists = append(lists, m.dropLiveSummary(sessionID, m.Index.RankedSearch(sessionID, query, n)))
	}
	if m.EntityIndex != nil {
		lists = append(lists, m.dropLiveSummary(sessionID, m.EntityIndex.RankedSearch(sessionID, query, n)))
	}
	return lists
}

// expandQueries returns the original query plus any expander-produced
// variants. On error or empty result it returns just the original query, so
// expansion can never reduce recall.
func (m *Manager) expandQueries(ctx context.Context, query string) []string {
	if m.Expander == nil {
		return []string{query}
	}
	vars, err := m.Expander.Expand(ctx, query)
	if err != nil || len(vars) == 0 {
		return []string{query}
	}
	out := make([]string, 0, len(vars)+1)
	out = append(out, query)
	seen := map[string]bool{query: true}
	for _, v := range vars {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// RecallRankedWithin returns RRF-fused recalled history capped at tokenBudget
// (approx tokens). At least one entry is always returned when anything matches,
// so a recall is never silently dropped just because the first hit is long.
// This is the LENIENT path, used by the model-driven recall tool: the model
// asked explicitly, so returning a best-effort match beats returning nothing.
func (m *Manager) RecallRankedWithin(ctx context.Context, sessionID, query string, n int, tokenBudget int64) []Entry {
	ranked := m.RecallRanked(ctx, sessionID, query, n)
	if len(ranked) == 0 {
		return nil
	}
	out := make([]Entry, 0, len(ranked))
	var used int64
	for _, re := range ranked {
		t := approxTokens(re.Entry.Text)
		if used+t > tokenBudget && len(out) > 0 {
			break
		}
		out = append(out, re.Entry)
		used += t
	}
	return out
}

// Strict-recall thresholds (the passive auto-injection path).
const (
	// strictRelativeScoreFloor drops fused entries scoring below this
	// fraction of the top passing entry, cutting the long RRF tail: RRF
	// always produces a ranking, even over irrelevant candidates.
	strictRelativeScoreFloor = 0.3
	// strictMinTokenOverlap is the minimum number of DISTINCT query tokens an
	// entry must share with the query set to count as relevant when it has no
	// entity-level match. One shared common word is noise, not relevance.
	strictMinTokenOverlap = 2
	// strictDefaultMaxEntries bounds how many entries auto-injection may
	// carry; beyond the first handful the RRF signal is too weak to justify
	// the tokens.
	strictDefaultMaxEntries = 6
)

// StrictRecallParams bundles the inputs of RecallStrict.
type StrictRecallParams struct {
	SessionID string
	// Queries are the distinct query sources (deduped by the caller or
	// here). Index 0 is the PRIMARY query (the user's request): it is the
	// only one run through the LLM expander and its ranked lists are fused
	// with double weight.
	Queries []string
	// N is the per-list candidate window (default 12).
	N int
	// TokenBudget caps the total approx tokens of returned entry text.
	// Unlike RecallRankedWithin there is NO at-least-one guarantee: an empty
	// result is a valid, common outcome of the strict path.
	TokenBudget int64
	// MaxEntries caps the number of returned entries (default
	// strictDefaultMaxEntries).
	MaxEntries int
	// MaxEntryTokens truncates a single oversized entry (0 = no cap).
	MaxEntryTokens int64
	// Exclude, when non-nil, drops entries already represented in the live
	// context (e.g. carried-forward summary text), so recall never re-injects
	// what the model already sees.
	Exclude func(Entry) bool
}

// RecallStrict is the STRICT recall path used by passive per-step
// auto-injection. Where RecallRankedWithin fills whatever budget it is given
// and guarantees at least one hit, this path is gated so that "nothing
// relevant" produces an EMPTY result instead of the least-irrelevant entry:
//
//  1. Relevance floor: an entry must share an extracted code entity with the
//     query set, or overlap it in >= strictMinTokenOverlap distinct tokens.
//     (Both offline retrievers share the n-gram signal, so list-membership
//     consensus alone is vacuous; direct overlap is the honest gate.)
//  2. Relative threshold: entries scoring below strictRelativeScoreFloor of
//     the top passing entry are dropped.
//  3. Hard caps: MaxEntries, per-entry truncation, and TokenBudget.
func (m *Manager) RecallStrict(ctx context.Context, p StrictRecallParams) []Entry {
	if p.TokenBudget <= 0 {
		return nil
	}
	queries := dedupeNonEmpty(p.Queries)
	if len(queries) == 0 {
		return nil
	}
	n := p.N
	if n <= 0 {
		n = 12
	}
	maxEntries := p.MaxEntries
	if maxEntries <= 0 {
		maxEntries = strictDefaultMaxEntries
	}

	// Probe the archive with the original (unexpanded) query before
	// spending an LLM call on expansion. baseRanked is a local in-memory
	// BM25 scan (microseconds); expandQueries is a synchronous LLM round
	// trip (seconds). When the archive is empty the probe returns nothing
	// and expansion cannot help, so we skip it entirely — this eliminates
	// 3-10s of per-message latency for sessions with no archived history.
	preLists := m.baseRanked(p.SessionID, queries[0], n)
	if len(preLists) == 0 {
		return nil
	}

	// Expand only the primary query (bounded LLM cost); secondary sources
	// (assistant focus, tool calls) are used verbatim.
	allQueries := m.expandQueries(ctx, queries[0])
	for _, q := range queries[1:] {
		allQueries = append(allQueries, q)
	}
	allQueries = dedupeNonEmpty(allQueries)

	var lists [][]RankedEntry
	for qi, q := range allQueries {
		base := m.baseRanked(p.SessionID, q, n)
		lists = append(lists, base...)
		if qi == 0 {
			// Double weight for the primary query's lists.
			lists = append(lists, base...)
		}
	}
	if len(lists) == 0 {
		return nil
	}
	fused := rrfFuse(lists...)
	if len(fused) == 0 {
		return nil
	}

	// Precompute the query-side token and entity sets for the relevance floor.
	joined := strings.Join(queries, " ")
	qTokens := make(map[string]bool)
	for _, t := range tokenizeNgram(joined) {
		qTokens[t] = true
	}
	qEnts := make(map[string]bool)
	for _, e := range extractEntities(joined) {
		qEnts[e] = true
	}

	passing := make([]RankedEntry, 0, len(fused))
	for _, re := range fused {
		if p.Exclude != nil && p.Exclude(re.Entry) {
			continue
		}
		if !entryRelevant(re.Entry.Text, qTokens, qEnts) {
			continue
		}
		passing = append(passing, re)
	}
	if len(passing) == 0 {
		return nil
	}

	top := passing[0].Score
	out := make([]Entry, 0, maxEntries)
	var used int64
	for _, re := range passing {
		if re.Score < top*strictRelativeScoreFloor {
			break // fused list is sorted; everything after is weaker
		}
		e := re.Entry
		if p.MaxEntryTokens > 0 {
			e.Text = truncateRunesToTokens(e.Text, p.MaxEntryTokens)
		}
		t := approxTokens(e.Text)
		if used+t > p.TokenBudget {
			break // no at-least-one guarantee on the strict path
		}
		out = append(out, e)
		used += t
		if len(out) >= maxEntries {
			break
		}
	}
	return out
}

// entryRelevant is the strict-path relevance floor: an entity-level match with
// the query set, or at least strictMinTokenOverlap distinct shared tokens.
func entryRelevant(text string, qTokens, qEnts map[string]bool) bool {
	if len(qEnts) > 0 {
		for _, e := range extractEntities(text) {
			if qEnts[e] {
				return true
			}
		}
	}
	overlap := 0
	seen := make(map[string]bool)
	for _, t := range tokenizeNgram(text) {
		if seen[t] || !qTokens[t] {
			continue
		}
		seen[t] = true
		overlap++
		if overlap >= strictMinTokenOverlap {
			return true
		}
	}
	return false
}

// dedupeNonEmpty returns the input strings with blanks and duplicates removed,
// order preserved.
func dedupeNonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// truncateRunesToTokens returns a rune-safe prefix of s fitting maxTokens
// (approxTokens semantics: ~4 runes/token), with a truncation marker appended
// when anything was cut.
func truncateRunesToTokens(s string, maxTokens int64) string {
	if maxTokens <= 0 || approxTokens(s) <= maxTokens {
		return s
	}
	return tokencount.Truncate(s, maxTokens) + "\n… [entry truncated]"
}

// SetEntityIndex swaps the entity-weighted retriever (or disables it with
// nil). It re-hydrates from the persisted store so switching never loses
// recallable context.
func (m *Manager) SetEntityIndex(ix Index) {
	m.EntityIndex = ix
	if m.Store != nil && ix != nil {
		for _, se := range m.Store.LoadAll("") {
			ix.AddPrecomputed(se.Entry, se.Vec)
		}
	}
}

// SetExpander installs a query expander (LLM query expansion). Pass nil to
// disable expansion and restore the single-query recall path.
func (m *Manager) SetExpander(e QueryExpander) {
	m.Expander = e
}

// DeleteSession cascades a session deletion into the Rail 3 archive: it
// removes the session's archived entries from the durable store. The manager
// is per-session and torn down after deletion, so the in-memory index is not
// purged here — the next rehydration reads from the now-clean store.
// Best-effort: a nil store (in-memory mode) or store error is returned for the
// caller to log, never fatal to the conversation deletion.
func (m *Manager) DeleteSession(sessionID string) error {
	m.anchorsMu.Lock()
	delete(m.anchors, sessionID)
	m.anchorsMu.Unlock()
	m.factsMu.Lock()
	delete(m.facts, sessionID)
	m.factsMu.Unlock()
	m.summaryMu.Lock()
	delete(m.liveSummary, sessionID)
	m.summaryMu.Unlock()
	// Archive numbering: a deleted session's #N space dies with it, so the
	// locator tables must go too — otherwise a (re-created) session id would
	// resolve references against the wrong entries.
	m.archiveMu.Lock()
	delete(m.turnUsed, sessionID)
	delete(m.turnMax, sessionID)
	delete(m.turnReady, sessionID)
	delete(m.memEntries, sessionID)
	m.archiveMu.Unlock()
	if m.Store == nil {
		return nil
	}
	return m.Store.Delete(sessionID)
}

// Reconcile is the self-healing GC: it prunes archived entries for sessions
// that no longer exist in the main DB. Run at startup (or periodically) so
// orphans left by any accident — crash mid-delete, manual main-DB edit, prior
// bugs — are reclaimed automatically.
func (m *Manager) Reconcile(validSessionIDs []string) (int64, error) {
	if m.Store == nil {
		return 0, nil
	}
	return m.Store.PruneOrphans(validSessionIDs)
}

// Close releases the durable Rail 3 store (rail3.db). Without it the SQLite
// handle leaks for the process lifetime — on Windows that also keeps the file
// locked, so the data directory cannot be removed. Safe to call multiple
// times and on in-memory managers (nil store).
//
// Store is intentionally NOT set to nil here: slow-cancel shutdowns can leave
// a Compact/Save still running on another goroutine, and an unsynchronized
// write to the interface field would race with those reads. sql.DB.Close is
// idempotent and post-Close Save/Delete calls fail safely (best-effort, logged
// by their callers), so the field stays write-once from construction.
func (m *Manager) Close() error {
	m.indexReleaseOnce.Do(func() {
		if m.indexRelease != nil {
			m.indexRelease()
		}
	})
	if m.Store == nil {
		return nil
	}
	return m.Store.Close()
}
