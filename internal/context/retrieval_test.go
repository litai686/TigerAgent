package context

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeywordIndexRanksRelevant(t *testing.T) {
	ix := NewKeywordIndex()
	ix.Add(Entry{ID: "1", SessionID: "s1", Text: "the config file lives at /etc/tigerAgent.json"})
	ix.Add(Entry{ID: "2", SessionID: "s1", Text: "we discussed the weather and lunch plans"})
	ix.Add(Entry{ID: "3", SessionID: "s1", Text: "tigerAgent.json must set SummaryMaxTokens to 3072"})

	got := ix.Search("s1", "tigerAgent.json config setting", 2)
	require.Len(t, got, 2)
	// The two docs mentioning tigerAgent.json must outrank the unrelated one.
	ids := make([]string, len(got))
	for i, e := range got {
		ids[i] = e.ID
	}
	require.NotContains(t, ids, "2")
	require.Contains(t, ids, "1")
	require.Contains(t, ids, "3")
}

func TestKeywordIndexSessionScoped(t *testing.T) {
	ix := NewKeywordIndex()
	ix.Add(Entry{ID: "1", SessionID: "s1", Text: "secret token abc"})
	ix.Add(Entry{ID: "2", SessionID: "s2", Text: "secret token abc"})

	got := ix.Search("s1", "secret token", 5)
	require.Len(t, got, 1)
	require.Equal(t, "1", got[0].ID)
}

func TestNgramIndexChineseRecall(t *testing.T) {
	ix := NewNgramIndex()
	ix.Add(Entry{ID: "1", SessionID: "s1", Text: "分层压缩上下文时会丢失关键信息，用五轨架构解决"})
	ix.Add(Entry{ID: "2", SessionID: "s1", Text: "今天我们讨论午饭吃什么"})

	got := ix.Search("s1", "上下文 压缩 关键信息", 1)
	require.Len(t, got, 1)
	require.Equal(t, "1", got[0].ID)
}

// TestRRFFusePromotesCrossListHits verifies that Reciprocal Rank Fusion pushes
// an entry to the top when it ranks well in BOTH the dense and sparse lists,
// even though neither list ranks it first alone. This is the property that
// makes Rail 3 recall robust to either retriever missing on its own.
func TestRRFFusePromotesCrossListHits(t *testing.T) {
	listA := []RankedEntry{
		{Entry: Entry{ID: "x"}, Score: 0.9},
		{Entry: Entry{ID: "z"}, Score: 0.8},
	}
	listB := []RankedEntry{
		{Entry: Entry{ID: "y"}, Score: 0.9},
		{Entry: Entry{ID: "x"}, Score: 0.8},
	}
	fused := rrfFuse(listA, listB)
	require.Equal(t, "x", fused[0].Entry.ID,
		"x ranks first in A and second in B, so it should fuse to the top")
	require.Greater(t, fused[0].Score, fused[1].Score)
}

// TestNgramIndexRankedSearchReturnsScores verifies the RRF input path emits
// scored entries (not just the truncated top-k of Search).
func TestNgramIndexRankedSearchReturnsScores(t *testing.T) {
	ix := NewNgramIndex()
	ix.Add(Entry{ID: "1", SessionID: "s1", Text: "五轨架构 上下文 压缩 抗丢失"})
	ix.Add(Entry{ID: "2", SessionID: "s1", Text: "今天午饭吃什么 不重要"})

	ranked := ix.RankedSearch("s1", "五轨 架构 上下文", 5)
	require.Len(t, ranked, 1)
	require.Equal(t, "1", ranked[0].Entry.ID)
	require.Greater(t, ranked[0].Score, 0.0)
}
