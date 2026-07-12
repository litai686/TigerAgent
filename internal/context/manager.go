package context

import (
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
}

// NewManager returns a manager wired with the default offline components. Rail
// 3 uses the CJK-aware NgramIndex so Chinese recall works without an embedding
// model; upgrade it with SetEmbedder when a dense retriever is available.
func NewManager() *Manager {
	return &Manager{
		Anchors:   NewAnchorStore(),
		Index:     NewNgramIndex(),
		States:    NewStateStore(),
		Extractor: RuleExtractor{},
	}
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
	// 256 tokens (~1KB of stored anchors) is generous for any realistic
	// session; the lowest-salience facts drop first while constraints and
	// goals survive.
	const anchorTokenBudget = 256
	m.Anchors.CompactToBudget(anchorTokenBudget)
	for i, msg := range msgs {
		text := msg.Content().Text
		if text == "" {
			continue
		}
		m.Index.Add(Entry{
			ID:        msg.ID,
			SessionID: sessionID,
			Text:      text,
			Turn:      i,
			CreatedAt: msg.CreatedAt,
		})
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

// SetEmbedder upgrades Rail 3 to an embedding-backed index. The already-archived
// history remains searchable via the offline n-gram fallback, so switching
// retrievers never loses recallable context. Pass nil to revert to the pure
// n-gram index. The default Manager already uses the n-gram index, so this is
// only needed when a real dense Embedder is configured.
func (m *Manager) SetEmbedder(e Embedder) {
	if e == nil {
		m.Index = NewNgramIndex()
		return
	}
	m.Index = NewEmbeddingIndex(e)
}
