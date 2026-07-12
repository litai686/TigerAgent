package context

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/admAgent/admAgent/internal/message"
	"github.com/stretchr/testify/require"
)

func TestManagerDeleteSession(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	defer store.Close() //nolint:errcheck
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
	defer store.Close() //nolint:errcheck
	m := NewManagerWithStore(store)

	m.Compact("a", []message.Message{{ID: "1", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "archived a"}}}})
	m.Compact("b", []message.Message{{ID: "2", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "archived b"}}}})
	m.Compact("c", []message.Message{{ID: "3", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "archived c"}}}})

	// Only "a" and "b" still exist in the main DB; "c" is an orphan.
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

	// Rail 3: archived history is recallable by content.
	recalled := m.RecallText("sess-1", "back up deleting personal files", 5)
	require.True(t, strings.Contains(recalled, "You must back up before deleting personal files"),
		"compressed-away detail must be recallable")

	// Across a second compaction the anchors accumulate (dedupe by key).
	m.Compact("sess-1", msgs)
	require.GreaterOrEqual(t, m.Anchors.Len(), 3)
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
	// The default manager wires the CJK-aware NgramIndex, so Chinese recall
	// works offline (no embedding model required).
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

	// Simulate what summarize() injects into the summary message.
	summary := message.Message{Role: message.Assistant}
	summary.PrependContent("---\n" + block + "\n---\n")

	// On resume, a fresh manager repopulates Rail 0 from the persisted block.
	fresh := NewManager()
	fresh.Anchors.Merge(ParseAnchorsFromText(summary.Content().Text))
	require.Equal(t, 1, fresh.Anchors.Len())
	require.Equal(t, KindGoal, fresh.Anchors.All()[0].Kind)
	require.Contains(t, fresh.Anchors.All()[0].Value, "分层压缩抗丢失架构")
}

// TestManagerPersistReload verifies Phase B: archived history survives a
// Manager "restart" because it is durably persisted to the SQLite store and
// re-hydrated on construction. This is what makes Rail 3 recall survive
// process restarts (the old in-memory index lost everything on exit).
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

	// Simulate a process restart: a brand-new manager over the same store.
	m2 := NewManagerWithStore(store)
	recalled := m2.RecallText("sess-1", "五轨 架构 兜底 压缩", 3)
	require.Contains(t, recalled, "分层压缩会丢失关键信息",
		"archived history must survive a manager restart via the SQLite store")
}

// TestManagerRecallRankedWithinBudget verifies the token budget caps how much
// recalled history is returned while still returning at least one hit.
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
	// Tiny budget: only the first (longest-fitting) entry may be returned.
	got := m.RecallRankedWithin(context.Background(), "sess-1", "rail three recall budget token", 12, 50)
	require.Greater(t, len(got), 0, "at least one entry when something matches")
	require.LessOrEqual(t, len(got), 2, "budget must cap recalled entries")
}
