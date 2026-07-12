package context

import (
	"strings"
	"testing"

	"github.com/admAgent/admAgent/internal/message"
	"github.com/stretchr/testify/require"
)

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
