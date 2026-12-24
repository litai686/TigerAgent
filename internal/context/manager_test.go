package context

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

func TestManagerDeleteSession(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	defer store.Close()
	m := NewManagerWithStore(store)

	m.Compact("a", []message.Message{{ID: "1", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "archived a"}}}})
	m.Compact("b", []message.Message{{ID: "2", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "archived b"}}}})

	require.NoError(t, m.DeleteSession("a"))
	require.Empty(t, store.LoadAll("a"))
	require.Len(t, store.LoadAll("b"), 1)
}

func TestManagerReconcile(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	defer store.Close()
	m := NewManagerWithStore(store)

	m.Compact("a", []message.Message{{ID: "1", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "archived a"}}}})
	m.Compact("b", []message.Message{{ID: "2", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "archived b"}}}})
	m.Compact("c", []message.Message{{ID: "3", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "archived c"}}}})

	n, err := m.Reconcile([]string{"a", "b"})
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.Empty(t, store.LoadAll("c"))
	require.Len(t, store.LoadAll("a"), 1)
	require.Len(t, store.LoadAll("b"), 1)
}

func TestManagerCompactExtractsAndArchives(t *testing.T) {
	m := NewManager()
	msgs := []message.Message{
		{
			ID:   "u1",
			Role: message.User,
			Parts: []message.ContentPart{
				message.TextContent{Text: "Implement the five-rail context architecture. You must back up before deleting personal files."},
			},
		},
		{
			ID:   "a1",
			Role: message.Assistant,
			Parts: []message.ContentPart{
				message.TextContent{Text: "We decided to use the Rail 0 anchor layer because it resists key-info loss."},
			},
		},
	}

	block := m.Compact("sess-1", msgs)
	require.NotEmpty(t, block, "anchors should be rendered")
	require.Contains(t, block, "- [constraint]")
	require.Contains(t, block, "- [goal]")
	require.Contains(t, block, "- [decision]")

	recalled := m.RecallText("sess-1", "back up deleting personal files", 5)
	require.True(t, strings.Contains(recalled, "You must back up before deleting personal files"),
		"compressed-away detail must be recallable")

	m.Compact("sess-1", msgs)
	require.GreaterOrEqual(t, m.AnchorsFor("sess-1").Len(), 3)
}

func TestManagerAnchorsIsolatedPerSession(t *testing.T) {
	m := NewManager()
	m.Compact("sess-a", []message.Message{{
		ID:   "a1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "You must never commit secrets in session A."},
		},
	}})
	blockB := m.Compact("sess-b", []message.Message{{
		ID:   "b1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "Session B just says hello."},
		},
	}})
	require.NotContains(t, blockB, "session A",
		"anchors must not leak across sessions")
	require.Greater(t, m.AnchorsFor("sess-a").Len(), 0)

	require.NoError(t, m.DeleteSession("sess-a"))
	require.Equal(t, 0, m.AnchorsFor("sess-a").Len(),
		"deleting a session must drop its Rail 0 anchors")
}

func TestManagerChineseRecall(t *testing.T) {
	m := NewManager()
	msgs := []message.Message{
		{
			ID:   "u1",
			Role: message.User,
			Parts: []message.ContentPart{
				message.TextContent{Text: "帮我实现五轨上下文架构来解决压缩丢信息的问题"},
			},
		},
	}
	m.Compact("sess-cn", msgs)
	recalled := m.RecallText("sess-cn", "五轨 上下文 压缩 信息", 3)
	require.Contains(t, recalled, "五轨上下文架构",
		"compressed-away Chinese detail must be recallable via Rail 3")
}

func TestManagerResumeRoundTrip(t *testing.T) {
	m := NewManager()
	msgs := []message.Message{
		{
			ID:   "u1",
			Role: message.User,
			Parts: []message.ContentPart{
				message.TextContent{Text: "任务目标：构建分层压缩抗丢失架构"},
			},
		},
	}
	block := m.Compact("sess-1", msgs)

	summary := message.Message{Role: message.Assistant}
	summary.PrependContent("---\n" + block + "\n---\n")

	fresh := NewManager()
	anchors := fresh.AnchorsFor("sess-1")
	anchors.Merge(ParseAnchorsFromText(summary.Content().Text))
	require.Equal(t, 1, anchors.Len())
	require.Equal(t, KindGoal, anchors.All()[0].Kind)
	require.Contains(t, anchors.All()[0].Value, "分层压缩抗丢失架构")
}

func TestManagerCompactSummaryMessage(t *testing.T) {
	m := NewManager()
	block := m.Compact("sess-1", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "任务目标：构建分层压缩抗丢失架构"},
		},
	}})
	require.NotEmpty(t, block)

	summary := message.Message{ID: "s1", Role: message.Assistant, IsSummaryMessage: true}
	summary.AppendContent("compressed narrative of earlier work")
	summary.PrependContent("---\n" + block + "\n---\n")

	fresh := NewManager()
	newBlock := fresh.Compact("sess-1", []message.Message{summary})
	require.Contains(t, newBlock, "分层压缩抗丢失架构",
		"anchors must be re-parsed from the superseded summary's block")
	require.NotContains(t, newBlock, "- [constraint] - [",
		"rendered anchor lines must not be re-extracted as new anchors")

	recalled := fresh.RecallText("sess-1", "compressed narrative earlier work", 3)
	require.Contains(t, recalled, "compressed narrative of earlier work")
	require.NotContains(t, recalled, anchorHeader,
		"archived summary text must have the anchor block stripped")
}

func TestManagerPersistReload(t *testing.T) {
	dir := t.TempDir()
	store, err := NewSQLiteStore(dir)
	require.NoError(t, err)
	defer store.Close()

	m1 := NewManagerWithStore(store)
	m1.Compact("sess-1", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "分层压缩会丢失关键信息，用五轨架构兜底"},
		},
	}})

	m2 := NewManagerWithStore(store)
	recalled := m2.RecallText("sess-1", "五轨 架构 兜底 压缩", 3)
	require.Contains(t, recalled, "分层压缩会丢失关键信息",
		"archived history must survive a manager restart via the SQLite store")
}

func TestManagerRecallRankedWithinBudget(t *testing.T) {
	m := NewManager()
	for i := 0; i < 10; i++ {
		m.Compact("sess-1", []message.Message{{
			ID:   fmt.Sprintf("u%d", i),
			Role: message.User,
			Parts: []message.ContentPart{
				message.TextContent{Text: strings.Repeat("rail three recall budget token cap ", 30)},
			},
		}})
	}
	got := m.RecallRankedWithin(context.Background(), "sess-1", "rail three recall budget token", 12, 50)
	require.Greater(t, len(got), 0, "at least one entry when something matches")
	require.LessOrEqual(t, len(got), 2, "budget must cap recalled entries")
}

func strictMsg(id, text string) message.Message {
	return message.Message{ID: id, Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: text}}}
}

func TestRecallStrictRelevanceFloor(t *testing.T) {
	m := NewManager()
	m.Compact("s", []message.Message{strictMsg("u1", "We decided to keep the Rail 0 anchor layer for safety")})

	got := m.RecallStrict(context.Background(), StrictRecallParams{
		SessionID: "s", Queries: []string{"the weather report"}, TokenBudget: 4000,
	})
	require.Empty(t, got, "one shared common token must not pass the relevance floor")

	got = m.RecallStrict(context.Background(), StrictRecallParams{
		SessionID: "s", Queries: []string{"rail 0 anchor safety"}, TokenBudget: 4000,
	})
	require.Len(t, got, 1, "real multi-token overlap must pass")

	require.Empty(t, m.RecallStrict(context.Background(), StrictRecallParams{
		SessionID: "s", Queries: []string{"rail 0 anchor safety"}, TokenBudget: 0,
	}), "zero budget must recall nothing")
}

func TestRecallStrictEntityMatchRescues(t *testing.T) {
	m := NewManager()
	m.Compact("s", []message.Message{strictMsg("u1", "buildAgent wires coordinator and permissions")})
	got := m.RecallStrict(context.Background(), StrictRecallParams{
		SessionID: "s", Queries: []string{"where buildAgent"}, TokenBudget: 4000,
	})
	require.Len(t, got, 1)
}

func TestRecallStrictExcludeAndCaps(t *testing.T) {
	m := NewManager()
	for i := 0; i < 10; i++ {
		m.Compact("s", []message.Message{strictMsg(fmt.Sprintf("u%d", i),
			fmt.Sprintf("token budget quota entry number %d with anchor safety detail", i))})
	}
	got := m.RecallStrict(context.Background(), StrictRecallParams{
		SessionID: "s", Queries: []string{"anchor safety token budget"},
		TokenBudget: 100000, MaxEntries: 4,
		Exclude: func(e Entry) bool { return e.ID == "u3" },
	})
	require.NotEmpty(t, got)
	require.LessOrEqual(t, len(got), 4, "MaxEntries must cap the result")
	for _, e := range got {
		require.NotEqual(t, "u3", e.ID, "excluded entries must never be returned")
	}
}

func TestRecallStrictTruncatesOversizedEntry(t *testing.T) {
	m := NewManager()
	long := "anchor safety " + strings.Repeat("padding word soup ", 200)
	m.Compact("s", []message.Message{strictMsg("u1", long)})
	got := m.RecallStrict(context.Background(), StrictRecallParams{
		SessionID: "s", Queries: []string{"anchor safety"}, TokenBudget: 100000, MaxEntryTokens: 50,
	})
	require.Len(t, got, 1)
	require.Contains(t, got[0].Text, "[entry truncated]")
	require.LessOrEqual(t, approxTokens(got[0].Text), int64(60))
}
