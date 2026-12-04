package context

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// EntityNgramIndex must satisfy the Index interface so it can be fused via RRF.
var _ Index = (*EntityNgramIndex)(nil)

func TestSplitIdentifier(t *testing.T) {
	cases := map[string][]string{
		"buildAgent":     {"build", "Agent"},
		"AuthMiddleware": {"Auth", "Middleware"},
		"httpClient":     {"http", "Client"},
		"get_user":       {"get", "user"},
		"TraceID":        {"Trace", "ID"},
		"ERR_TIMEOUT":    {"ERR", "TIMEOUT"},
		"plainword":      {"plainword"},
		"v2_3_4":         {"v", "2", "3", "4"},
	}
	for in, want := range cases {
		require.Equal(t, want, splitIdentifier(in), "splitIdentifier(%q)", in)
	}
}

func TestIsCodeLike(t *testing.T) {
	require.True(t, isCodeLike("buildAgent"))     // camelCase
	require.True(t, isCodeLike("AuthMiddleware")) // PascalCase
	require.True(t, isCodeLike("ERR_TIMEOUT"))    // ALL_CAPS
	require.True(t, isCodeLike("v223"))           // has digit
	require.True(t, isCodeLike("TraceID"))        // PascalCase
	require.False(t, isCodeLike("timeout"))       // plain lowercase word
	require.False(t, isCodeLike("coordinator"))   // plain lowercase word
	require.False(t, isCodeLike("user"))          // too short / plain
	require.False(t, isCodeLike("ab"))            // too short
}

// TestEntityNgramIndex_RanksEntityOverNoise verifies the entity index lifts an
// entry that shares a specific code entity (a unique path) above a noisy entry
// that only shares common words. This is the precision win over raw n-gram.
func TestEntityNgramIndex_RanksEntityOverNoise(t *testing.T) {
	ix := NewEntityNgramIndex()
	// A: carries a unique, high-signal path + symbol.
	ix.Add(Entry{ID: "a", Text: "fix panic in internal/audit/trace_id.go TraceID returned nil from collector"})
	// B: many common words, none code-like -> empty entity map.
	ix.Add(Entry{ID: "b", Text: "we should discuss the overall approach and weigh the tradeoffs for the implementation"})

	// Query shares the path + symbol with A and common words with B.
	ranked := ix.RankedSearch("", "where is the TraceID defined in internal/audit/trace_id.go", 10)
	require.NotEmpty(t, ranked)
	require.Equal(t, "a", ranked[0].Entry.ID, "entity-bearing entry must outrank noise")
}

// TestEntityNgramIndex_ReAddReplacesDocument: hydration retries and repeated
// archives can Add the same entry twice; the entity index must keep a single
// document and a single df increment, matching NgramIndex's upsert.
func TestEntityNgramIndex_ReAddReplacesDocument(t *testing.T) {
	e := Entry{ID: "dup", SessionID: "s", Text: "fix panic in internal/audit/trace_id.go TraceID returned nil"}
	ix := NewEntityNgramIndex()
	ix.Add(e)
	ix.Add(e)

	require.Len(t, ix.docs, 1, "re-add must replace, not append")
	require.Equal(t, 1, ix.df["traceid"], "df must not double-count a re-added document")
	ranked := ix.RankedSearch("s", "TraceID internal/audit/trace_id.go", 10)
	require.Len(t, ranked, 1, "re-added entry must not surface twice")
	require.Equal(t, "dup", ranked[0].Entry.ID)
}

// TestEntityNgramIndex_FusedWithNgramKeepsCJK confirms the n-gram fallback
// still indexes CJK so Chinese-only queries are not lost when there is no
// entity match.
func TestEntityNgramIndex_FusedWithNgramKeepsCJK(t *testing.T) {
	ix := NewEntityNgramIndex()
	ix.Add(Entry{ID: "c", Text: "我们讨论了上下文压缩的实现方案"})
	ranked := ix.RankedSearch("", "上下文压缩", 5)
	require.NotEmpty(t, ranked)
	require.Equal(t, "c", ranked[0].Entry.ID)
}
