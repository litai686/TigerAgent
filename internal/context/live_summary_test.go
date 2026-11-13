package context

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// TestLiveSummaryExcludedFromQueryRecall pins F7: a query must not return an
// archived entry whose text the model already sees in the live summary, while
// an explicit #N reference stays resolvable (the caller asked for exactly that
// entry, duplication is not a surprise there).
func TestLiveSummaryExcludedFromQueryRecall(t *testing.T) {
	m := NewManager()
	text := "decision: keep the rail zero anchor store per session because it resists key info loss"
	m.Compact("s", []message.Message{textMsg("m1", message.Assistant, text)})

	require.NotEmpty(t, m.Recall("s", "rail anchor key info loss", 5),
		"without a live summary the entry is recallable")

	m.SetLiveSummary("s", "---\nsummary prose\n"+text+"\n---\n")

	require.Empty(t, m.Recall("s", "rail anchor key info loss", 5),
		"an entry already visible in the live summary must not be re-injected")
	require.Empty(t, m.RecallText("s", "rail anchor key info loss", 5))

	byTurn := m.RecallByIndex("s", []int{0}, 0, 0)
	require.Len(t, byTurn.Entries, 1, "explicit #N recall must still resolve")

	ranked := m.RecallRanked(context.Background(), "s", "rail anchor key info loss", 10)
	for _, e := range ranked {
		require.NotEqual(t, text, e.Text, "ranked recall must apply the same exclusion")
	}
}

// TestLiveSummaryClearedReenablesRecall verifies the map cleanup: clearing the
// summary (or deleting the session) restores normal recall.
func TestLiveSummaryClearedReenablesRecall(t *testing.T) {
	m := NewManager()
	text := "the archived sentence about the frobnicate cache invalidation path"
	m.Compact("s", []message.Message{textMsg("m1", message.Assistant, text)})
	m.SetLiveSummary("s", text)
	require.Empty(t, m.Recall("s", "frobnicate cache invalidation", 5))

	m.SetLiveSummary("s", "")
	require.NotEmpty(t, m.Recall("s", "frobnicate cache invalidation", 5))
}

// TestCompactWithoutIndexKeepsTurnNumbersUnique verifies the plain Compact path
// (no session view) still claims #N numbers: a repeated Compact over a new slice
// must not reuse an index that already points at another entry, or expand:[N]
// would silently resolve to the wrong one.
func TestCompactWithoutIndexKeepsTurnNumbersUnique(t *testing.T) {
	m := NewManager()
	m.Compact("s", []message.Message{textMsg("a1", message.User, "first slice message")})
	m.Compact("s", []message.Message{textMsg("b1", message.User, "second slice message")})

	got := m.RecallByRange("s", 0, 5, 1, 20, 0, 0)
	require.Len(t, got.Entries, 2)
	seen := map[int]string{}
	for _, e := range got.Entries {
		require.NotContains(t, seen, e.Turn, "two archived entries must not share a #N")
		seen[e.Turn] = e.ID
	}
}

// TestMergeFactsUsesWholeWorkingContext pins F5: facts are extracted from every
// message the caller passes, so an edit held in the kept tail (not yet in the
// compress range) still reaches the [Session Facts] block.
func TestMergeFactsUsesWholeWorkingContext(t *testing.T) {
	m := NewManager()
	m.MergeFacts("s", []message.Message{
		{Role: message.Assistant, Parts: []message.ContentPart{
			message.ToolCall{ID: "c1", Name: "edit", Input: `{"file_path":"src/tail_only.go"}`},
		}},
	})

	res := m.CompactWithBudget("s", []message.Message{
		textMsg("u1", message.User, "unrelated history being compressed"),
	}, 0, map[string]int{"u1": 0})

	require.Contains(t, res.Facts, "[Session Facts]")
	require.Contains(t, res.Facts, "tail_only.go",
		"facts from the kept tail must be rendered at the next compaction")
	require.False(t, strings.Contains(res.Facts, "unrelated history"))
}
