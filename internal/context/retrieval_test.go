package context

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeywordIndexRanksRelevant(t *testing.T) {
	ix := NewKeywordIndex()
	ix.Add(Entry{ID: "1", SessionID: "s1", Text: "the config file lives at /etc/admAgent.json"})
	ix.Add(Entry{ID: "2", SessionID: "s1", Text: "we discussed the weather and lunch plans"})
	ix.Add(Entry{ID: "3", SessionID: "s1", Text: "admAgent.json must set SummaryMaxTokens to 3072"})

	got := ix.Search("s1", "admAgent.json config setting", 2)
	require.Len(t, got, 2)
	// The two docs mentioning admAgent.json must outrank the unrelated one.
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

func TestEmbeddingIndexFallsBackToNgram(t *testing.T) {
	// A nil embedder must degrade to the offline n-gram index so Chinese
	// recall keeps working without an embedding model.
	ix := NewEmbeddingIndex(nil)
	ix.Add(Entry{ID: "1", SessionID: "s1", Text: "构建分层压缩抗丢失的五轨上下文架构"})
	ix.Add(Entry{ID: "2", SessionID: "s1", Text: "天气不错去散步"})

	got := ix.Search("s1", "五轨 上下文 架构", 1)
	require.Len(t, got, 1)
	require.Equal(t, "1", got[0].ID)
}

// fakeEmbedder is a deterministic bag-of-bigrams embedder used only to exercise
// the cosine-similarity ranking path of EmbeddingIndex.
func fakeEmbedder(text string) ([]float32, error) {
	const dims = 256
	v := make([]float32, dims)
	for _, t := range tokenizeNgram(text) {
		h := 0
		for _, r := range t {
			h = h*31 + int(r)
		}
		v[h%dims] += 1.0
	}
	return v, nil
}

func TestEmbeddingIndexCosineRanking(t *testing.T) {
	ix := NewEmbeddingIndex(fakeEmbedder)
	ix.Add(Entry{ID: "1", SessionID: "s1", Text: "上下文压缩会丢失关键信息"})
	ix.Add(Entry{ID: "2", SessionID: "s1", Text: "今天天气真好我们去公园"})

	got := ix.Search("s1", "上下文 关键信息 压缩", 1)
	require.Len(t, got, 1)
	require.Equal(t, "1", got[0].ID)
}
