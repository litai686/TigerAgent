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

const defaultAnchorTokenBudget = 512

type Manager struct {
	anchorsMu         sync.Mutex
	anchors           map[string]*AnchorStore
	Index             Index
	States            *StateStore
	Extractor         Extractor
	EntityIndex       Index
	Expander          QueryExpander
	Store             EntryStore
	Project           *ProjectStore
	AnchorBudget      int
	FactBlock         bool
	ProjectMemorySync func() bool
	factsMu           sync.Mutex
	facts             map[string]*FactLedger
	summaryMu         sync.RWMutex
	liveSummary       map[string]string
	archiveMu         sync.Mutex
	turnUsed          map[string]map[int]bool
	turnMax           map[string]int
	turnReady         map[string]bool
	memEntries        map[string]map[int]Entry
	indexSet          *sharedIndexSet
	indexRelease      func()
	indexReleaseOnce  sync.Once
}

func NewManagerWithStore(store EntryStore) *Manager {
	return newManager(store, "")
}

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
		FactBlock:  true,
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

func NewManager() *Manager {
	return NewManagerWithStore(nil)
}

func (m *Manager) ensureIndexesLoaded() {
	if m.indexSet != nil {
		m.indexSet.ensureLoaded(m.Store)
	}
}

func (m *Manager) addIndexed(e Entry) {
	m.ensureIndexesLoaded()
	m.Index.Add(e)
	if m.EntityIndex != nil {
		m.EntityIndex.Add(e)
	}
}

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

type CompactResult struct {
	Anchors string
	Facts   string
}

func (m *Manager) Compact(sessionID string, msgs []message.Message) string {
	return m.CompactWithBudget(sessionID, msgs, m.AnchorBudget, nil).Anchors
}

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
			text = StripFactBlock(StripAnchorBlock(text))
		} else {
			regular = append(regular, msg)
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
	if m.ProjectMemorySync == nil || m.ProjectMemorySync() {
		_ = m.Project.Sync(anchors.All())
	}
	if budget <= 0 {
		budget = m.AnchorBudget
	}
	if budget <= 0 {
		budget = defaultAnchorTokenBudget
	}
	evicted := anchors.CompactToBudget(budget)
	for _, a := range evicted {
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
			turn = -1
		} else {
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
		facts.NoteArchived(archivedMin, archivedMax)
	}
	if m.FactBlock {
		factsBlock = facts.Render()
	}
	return CompactResult{Anchors: anchors.Render(), Facts: factsBlock}
}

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

func (m *Manager) liveSummaryFor(sessionID string) string {
	m.summaryMu.RLock()
	defer m.summaryMu.RUnlock()
	return m.liveSummary[sessionID]
}

func (m *Manager) inLiveSummary(summary, text string) bool {
	return summary != "" && len(text) >= 40 && strings.Contains(summary, text)
}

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

func (m *Manager) MergeReadFiles(sessionID string, paths []string) {
	if len(paths) == 0 {
		return
	}
	m.FactsFor(sessionID).MergeReadFiles(paths)
}

func (m *Manager) MergeFacts(sessionID string, msgs []message.Message) {
	if !m.FactBlock || len(msgs) == 0 {
		return
	}
	m.FactsFor(sessionID).MergeFromMessages(msgs, nil)
}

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
	entries := m.Store.LoadAll(sessionID)

	m.archiveMu.Lock()
	if m.turnReady[sessionID] {
		m.archiveMu.Unlock()
		return
	}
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

type RecallResult struct {
	Entries   []Entry
	Total     int
	Shown     int
	Truncated bool
	Missing   []int
	First     int
	Last      int

	Dropped     []int
	ClippedText bool
}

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
	for _, e := range entries[len(res.Entries):] {
		res.Dropped = append(res.Dropped, e.Turn)
	}
	if len(res.Dropped) > 0 {
		res.Truncated = true
	}
	return res
}

func (m *Manager) RecallByIndex(sessionID string, indices []int, tokenBudget, maxEntryTokens int64) RecallResult {
	res := RecallResult{Total: len(indices)}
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

func (m *Manager) ProjectRender() string {
	return m.Project.Render()
}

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

const (
	strictRelativeScoreFloor = 0.3
	strictMinTokenOverlap    = 2
	strictDefaultMaxEntries  = 6
)

type StrictRecallParams struct {
	SessionID      string
	Queries        []string
	N              int
	TokenBudget    int64
	MaxEntries     int
	MaxEntryTokens int64
	Exclude        func(Entry) bool
}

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

	preLists := m.baseRanked(p.SessionID, queries[0], n)
	if len(preLists) == 0 {
		return nil
	}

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
			break
		}
		e := re.Entry
		if p.MaxEntryTokens > 0 {
			e.Text = truncateRunesToTokens(e.Text, p.MaxEntryTokens)
		}
		t := approxTokens(e.Text)
		if used+t > p.TokenBudget {
			break
		}
		out = append(out, e)
		used += t
		if len(out) >= maxEntries {
			break
		}
	}
	return out
}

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

func truncateRunesToTokens(s string, maxTokens int64) string {
	if maxTokens <= 0 || approxTokens(s) <= maxTokens {
		return s
	}
	return tokencount.Truncate(s, maxTokens) + "\n… [entry truncated]"
}

func (m *Manager) SetEntityIndex(ix Index) {
	m.EntityIndex = ix
	if m.Store != nil && ix != nil {
		for _, se := range m.Store.LoadAll("") {
			ix.AddPrecomputed(se.Entry, se.Vec)
		}
	}
}

func (m *Manager) SetExpander(e QueryExpander) {
	m.Expander = e
}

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

func (m *Manager) Reconcile(validSessionIDs []string) (int64, error) {
	if m.Store == nil {
		return 0, nil
	}
	return m.Store.PruneOrphans(validSessionIDs)
}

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
