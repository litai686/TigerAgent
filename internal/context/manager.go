package context

import (
	"context"
	"strings"

	"github.com/admAgent/admAgent/internal/message"
)

// Manager owns all five rails for a single session and is the single entry
// point the agent uses. Rails 1 (working memory) and 2 (episodic summary) are
// owned by the caller; this manager provides Rail 0 (anchors), Rail 3
// (retrieval index) and Rail 4 (externalized state), plus the Salience Gate
// that promotes content from the compressible rails into Rail 0.
type Manager struct {
	Anchors   *AnchorStore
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
}

// NewManagerWithStore returns a manager wired with the default offline
// components and, when store is non-nil, re-hydrates the in-memory index from
// previously persisted history (across all sessions; Search filters by
// sessionID). Rail 3 uses the CJK-aware NgramIndex so Chinese recall works
// without an embedding model.
func NewManagerWithStore(store EntryStore) *Manager {
	m := &Manager{
		Anchors:     NewAnchorStore(),
		Index:       NewNgramIndex(),
		EntityIndex: NewEntityNgramIndex(),
		States:      NewStateStore(),
		Extractor:   RuleExtractor{},
		Store:       store,
	}
	if store != nil {
		for _, se := range store.LoadAll("") {
			m.Index.AddPrecomputed(se.Entry, se.Vec)
			if m.EntityIndex != nil {
				m.EntityIndex.AddPrecomputed(se.Entry, se.Vec)
			}
		}
	}
	return m
}

// NewManager returns an in-memory manager (recall lost on restart). Prefer
// NewManagerWithStore when a data directory is available so history persists.
func NewManager() *Manager {
	return NewManagerWithStore(nil)
}

// Compact runs the Salience Gate over the messages about to be compressed:
//
//   - Rail 0: extracts protected anchors (constraints/goals/decisions/facts)
//     via the configured Extractor and merges them into the never-compress
//     store, then trims to budget so anchors never grow unbounded.
//   - Rail 3: archives the full text of those messages into the retrieval index
//     so "lost" detail becomes "recallable".
//
// It returns the rendered anchor block to inject into the surviving context.
func (m *Manager) Compact(sessionID string, msgs []message.Message) string {
	if m.Extractor != nil {
		m.Anchors.Merge(m.Extractor.Extract(msgs))
	}
	// Prevent unbounded anchor accumulation across many summarizations.
	// 512 tokens (~2KB of stored anchors) is generous for any realistic
	// session; the lowest-salience facts drop first while constraints and
	// goals survive.
	const anchorTokenBudget = 512
	m.Anchors.CompactToBudget(anchorTokenBudget)
	for i, msg := range msgs {
		text := msg.Content().Text
		if text == "" {
			continue
		}
		e := Entry{
			ID:        msg.ID,
			SessionID: sessionID,
			Text:      text,
			Turn:      i,
			CreatedAt: msg.CreatedAt,
		}
		m.Index.Add(e)
		if m.EntityIndex != nil {
			m.EntityIndex.Add(e)
		}
		// Phase B: durably persist the archived text so recall survives
		// restarts. Best-effort: a persistence failure must never break a
		// summarization step.
		if m.Store != nil {
			m.Store.Save(e, nil)
		}
	}
	return m.Anchors.Render()
}

// Recall retrieves the most relevant archived history for a query.
func (m *Manager) Recall(sessionID, query string, k int) []Entry {
	return m.Index.Search(sessionID, query, k)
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
	var lists [][]RankedEntry
	if m.Index == nil && m.EntityIndex == nil {
		return lists
	}
	if m.Index != nil {
		lists = append(lists, m.Index.RankedSearch(sessionID, query, n))
	}
	if m.EntityIndex != nil {
		lists = append(lists, m.EntityIndex.RankedSearch(sessionID, query, n))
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
