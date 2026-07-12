package context

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnchorStoreUpsertMerge(t *testing.T) {
	s := NewAnchorStore()
	s.Upsert(Anchor{Kind: KindConstraint, Value: "never delete personal files", Salience: 1.0})
	// Same value, same key -> merges, keeps max salience.
	s.Upsert(Anchor{Kind: KindConstraint, Value: "never delete personal files", Salience: 0.5})
	require.Equal(t, 1, s.Len())

	// Different value -> separate anchor.
	s.Upsert(Anchor{Kind: KindConstraint, Value: "must backup before delete", Salience: 1.0})
	require.Equal(t, 2, s.Len())

	// Why is preserved when the incoming record lacks it.
	s2 := NewAnchorStore()
	s2.Upsert(Anchor{Kind: KindDecision, Value: "use managed node", Why: "policy", Salience: 0.9})
	merged := NewAnchorStore()
	merged.Upsert(Anchor{Kind: KindDecision, Value: "use managed node", Salience: 0.9})
	merged.Merge(s2)
	require.Equal(t, "policy", merged.All()[0].Why)
}

func TestAnchorStoreRender(t *testing.T) {
	s := NewAnchorStore()
	require.Equal(t, "", s.Render(), "empty store renders nothing")

	s.Upsert(Anchor{Kind: KindConstraint, Value: "禁止删除个人文件", Salience: 1.0})
	s.Upsert(Anchor{Kind: KindDecision, Value: "采用五轨架构", Why: "抗丢失", Salience: 0.9})
	out := s.Render()
	require.Contains(t, out, anchorHeader)
	require.Contains(t, out, "- [constraint] 禁止删除个人文件")
	require.Contains(t, out, "- [decision] 采用五轨架构 (why: 抗丢失)")
}

func TestParseAnchorsFromTextRoundTrip(t *testing.T) {
	s := NewAnchorStore()
	s.Upsert(Anchor{Kind: KindConstraint, Value: "never delete personal files", Salience: 1.0})
	s.Upsert(Anchor{Kind: KindGoal, Value: "implement five-rail context", Salience: 0.95})
	s.Upsert(Anchor{Kind: KindFact, Value: "path: C:/x/node.exe", Salience: 0.85})

	// Simulate what summarize() injects: delimit the block with --- lines.
	injected := "---\n" + s.Render() + "\n---\n\nAnd here is the abstractive summary of the rest of the conversation.\n\n---\n\nmore tiers."

	parsed := ParseAnchorsFromText(injected)
	require.Equal(t, 3, parsed.Len())

	got := map[string]Anchor{}
	for _, a := range parsed.All() {
		got[a.Value] = a
	}
	require.Contains(t, got, "never delete personal files")
	require.Contains(t, got, "implement five-rail context")
	require.Contains(t, got, "path: C:/x/node.exe")

	// The parse must stop at the first --- separator and ignore the abstractive
	// body, so the "more tiers" text must not leak in as an anchor.
	for _, a := range parsed.All() {
		require.NotContains(t, a.Value, "abstractive summary")
	}
}

func TestAnchorStoreCompactToBudget(t *testing.T) {
	s := NewAnchorStore()
	s.Upsert(Anchor{Kind: KindPreference, Value: "low salience pref", Salience: 0.1})
	s.Upsert(Anchor{Kind: KindFact, Value: "medium fact", Salience: 0.5})
	s.Upsert(Anchor{Kind: KindConstraint, Value: "critical constraint", Salience: 1.0})
	// Force a tiny budget so only the highest-salience anchor survives.
	s.CompactToBudget(1)
	require.Equal(t, 1, s.Len())
	require.Equal(t, KindConstraint, s.All()[0].Kind)
}

func TestAnchorStoreJSON(t *testing.T) {
	s := NewAnchorStore()
	s.Upsert(Anchor{Kind: KindGoal, Value: "ship it", Salience: 0.95})
	data, err := s.ToJSON()
	require.NoError(t, err)

	loaded := NewAnchorStore()
	require.NoError(t, loaded.FromJSON(data))
	require.Equal(t, 1, loaded.Len())
	require.Equal(t, "ship it", loaded.All()[0].Value)
}
