package context

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

func callMsg(id, name, input string) message.Message {
	return message.Message{
		ID:   id,
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "call-" + id, Name: name, Input: input},
		},
	}
}

func resultMsg(id, callID, content string, isErr bool) message.Message {
	return message.Message{
		ID:   id,
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: callID, Name: "bash", Content: content, IsError: isErr},
		},
	}
}

func textMsg(id string, role message.MessageRole, text string) message.Message {
	return message.Message{
		ID:    id,
		Role:  role,
		Parts: []message.ContentPart{message.TextContent{Text: text}},
	}
}

func TestFactLedgerExtractsFilesAndCommits(t *testing.T) {
	ledger := NewFactLedger()
	ledger.MergeFromMessages([]message.Message{
		callMsg("m1", "write", `{"file_path":"/w/src/auth/session.ts","content":"..."}`),
		callMsg("m2", "edit", `{"file_path":"/w/src/auth/login.ts","oldText":"a","newText":"b"}`),
		callMsg("m3", "multiedit", `{"file_path":"/w/src/auth/session.ts","edits":[]}`),
		callMsg("m4", "bash", `{"command":"git commit -m \"fix(auth): refresh token\""}`),
		resultMsg("m5", "call-m4", "[main a1b2c3d] fix(auth): refresh token\n 1 file changed", false),
	}, nil)

	block := ledger.Render()
	require.Contains(t, block, factHeader)
	require.Contains(t, block, "- Modified: ")
	require.Contains(t, block, "login.ts")
	require.Contains(t, block, "session.ts")
	require.NotContains(t, block, "- Created: ")
	require.Contains(t, block, "- Commits: a1b2c3d: fix(auth): refresh token")
}

func TestFactLedgerCreatedWhenOnlyWritten(t *testing.T) {
	ledger := NewFactLedger()
	ledger.MergeFromMessages([]message.Message{
		callMsg("m1", "write", `{"file_path":"/w/src/new_file.go"}`),
	}, nil)
	block := ledger.Render()
	require.Contains(t, block, "- Created: /w/src/new_file.go")
	require.NotContains(t, block, "- Modified: ", "a written-only file is created, not modified")
}

func TestFactLedgerTrimsCommonDirPrefix(t *testing.T) {
	ledger := NewFactLedger()
	ledger.MergeFromMessages([]message.Message{
		callMsg("m1", "edit", `{"file_path":"/home/u/proj/internal/agent/agent.go"}`),
		callMsg("m2", "edit", `{"file_path":"/home/u/proj/internal/context/manager.go"}`),
	}, nil)
	block := ledger.Render()
	require.Contains(t, block, "agent/agent.go")
	require.Contains(t, block, "context/manager.go")
	require.NotContains(t, block, "/home/u/proj", "the shared root must be trimmed")
}

func TestFactLedgerHeredocCommitSubject(t *testing.T) {
	ledger := NewFactLedger()
	ledger.MergeFromMessages([]message.Message{
		callMsg("m1", "bash", `{"command":"git commit -m \"$(cat <<'EOF'\nfix: guard nil session\n\nbody\nEOF\n)\""}`),
	}, nil)
	require.Contains(t, ledger.Render(), "- Commits: fix: guard nil session")
}

func TestFactLedgerSingleWordHeredocSubject(t *testing.T) {
	ledger := NewFactLedger()
	ledger.MergeFromMessages([]message.Message{
		callMsg("m1", "bash", `{"command":"git commit -m \"$(cat <<'EOF'\nWIP\n\nmore detail\nEOF\n)\""}`),
	}, nil)
	require.Contains(t, ledger.Render(), "- Commits: WIP")
}

func TestCommitHashPrefersFirstLine(t *testing.T) {
	require.Equal(t, "a1b2c3d", commitHash("[main a1b2c3d] subject\nsee also deadbeef1234"))
	require.Equal(t, "", commitHash("nothing commit-shaped here\nhook id 1234abcd"))
	require.Equal(t, "1234abcd", commitHash("main 1234abcd\nmore output"))
}

func TestFactLedgerRoundTripIsIdempotent(t *testing.T) {
	ledger := NewFactLedger()
	ledger.MergeFromMessages([]message.Message{
		callMsg("m1", "edit", `{"file_path":"/w/src/a.go"}`),
		callMsg("m2", "write", `{"file_path":"/w/src/b.go"}`),
		callMsg("m3", "bash", `{"command":"git commit -m \"feat: b\""}`),
		resultMsg("m4", "call-m3", "[main 9f8e7d6] feat: b", false),
	}, []string{"/w/src/c.go"})
	ledger.NoteArchived(1201, 1240)
	first := ledger.Render()
	require.NotEmpty(t, first)
	require.Contains(t, first, "- Archived: entries #1201..#1240")

	restored := NewFactLedger()
	restored.MergeFromText("---\n[Constraints & Decisions]\n- [goal] x\n\n" + first + "\n---\n\nsome summary prose")
	require.Equal(t, first, restored.Render())
}

func TestStripFactBlock(t *testing.T) {
	ledger := NewFactLedger()
	ledger.MergeFromMessages([]message.Message{callMsg("m1", "edit", `{"file_path":"/w/a.go"}`)}, nil)

	anchors := NewAnchorStore()
	anchors.Upsert(Anchor{Kind: KindGoal, Key: "g", Value: "keep it"})
	text := "---\n" + anchors.Render() + "\n\n" + ledger.Render() + "\n---\n\nthe summary prose"

	stripped := StripFactBlock(StripAnchorBlock(text))
	require.NotContains(t, stripped, factHeader)
	require.NotContains(t, stripped, anchorHeader)
	require.Contains(t, stripped, "the summary prose")

	require.Equal(t, "plain", StripFactBlock("plain"))
}

func TestFactLedgerBudgetStaysBounded(t *testing.T) {
	ledger := NewFactLedger()
	msgs := make([]message.Message, 0, 30)
	for i := 0; i < 30; i++ {
		msgs = append(msgs, callMsg(string(rune('a'+i)), "edit", `{"file_path":"/w/some/rather/long/workspace/path/internal/pkg/file_`+string(rune('a'+i))+`.go"}`))
	}
	ledger.MergeFromMessages(msgs, nil)
	block := ledger.Render()
	require.LessOrEqual(t, len(block), factsBlockMaxChars, "the block must stay within its char budget")
	require.Contains(t, block, "(+", "overflowing categories must say how many are hidden")
}

func TestFactLedgerArchivedRangeWidens(t *testing.T) {
	ledger := NewFactLedger()
	ledger.NoteArchived(10, 20)
	ledger.NoteArchived(5, 8)
	require.Contains(t, ledger.Render(), "- Archived: entries #5..#20")
}

func TestClaimTurnBumpsOnCollision(t *testing.T) {
	m := NewManager()
	require.Equal(t, 5, m.claimTurn("s", 5))
	require.Equal(t, 6, m.claimTurn("s", 5))
	require.Equal(t, 7, m.claimTurn("s", 7))
	require.Equal(t, 8, m.claimTurn("s", 7))
}

func TestRecallRangeAndExpandOverArchive(t *testing.T) {
	msgs := []message.Message{
		textMsg("m0", message.User, "start the task"),
		textMsg("m1", message.Assistant, "working on alpha"),
		textMsg("m2", message.User, "more detail about alpha"),
		textMsg("m3", message.Assistant, "alpha done"),
	}
	index := map[string]int{"m0": 0, "m1": 1, "m2": 2, "m3": 3}

	for _, tc := range []struct {
		name  string
		store EntryStore
	}{
		{"durable store", func() EntryStore {
			st, err := NewSQLiteStore(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = st.Close() })
			return st
		}()},
		{"in-memory", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManagerWithStore(tc.store)
			m.CompactWithBudget("s", msgs, 0, index)

			res := m.RecallByRange("s", 1, 2, 1, 20, 10_000, 500)
			require.Equal(t, 2, res.Total)
			require.Equal(t, 1, res.First)
			require.Equal(t, 2, res.Last)
			require.Len(t, res.Entries, 2)
			require.Contains(t, res.Entries[0].Text, "working on alpha")
			require.Contains(t, res.Entries[1].Text, "more detail about alpha")

			page2 := m.RecallByRange("s", 1, 2, 2, 1, 10_000, 500)
			require.Len(t, page2.Entries, 1)
			require.Equal(t, 2, page2.Entries[0].Turn)

			beyond := m.RecallByRange("s", 1, 2, 3, 1, 10_000, 500)
			require.Empty(t, beyond.Entries)
			require.True(t, beyond.Truncated)

			missing := m.RecallByRange("s", 90, 99, 1, 20, 10_000, 500)
			require.Zero(t, missing.Total)

			ex := m.RecallByIndex("s", []int{3, 77}, 10_000, 500)
			require.Len(t, ex.Entries, 1)
			require.Equal(t, []int{77}, ex.Missing, "an unknown #N must be named, never silently dropped")
		})
	}
}

func TestBackfillTurnsRewritesLegacyIndices(t *testing.T) {
	st, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	st.Save(Entry{ID: "m1", SessionID: "s", Text: "one", Turn: 0}, nil)
	st.Save(Entry{ID: "m2", SessionID: "s", Text: "two", Turn: 1}, nil)
	st.Save(Entry{ID: "gone", SessionID: "s", Text: "deleted", Turn: 2}, nil)

	m := NewManagerWithStore(st)
	m.BackfillTurns("s", map[string]int{"m0": 0, "m1": 5, "m2": 6})

	byID := map[string]Entry{}
	for _, se := range st.LoadAll("s") {
		byID[se.ID] = se.Entry
	}
	require.Equal(t, 5, byID["m1"].Turn)
	require.Equal(t, 6, byID["m2"].Turn)
	require.Equal(t, -1, byID["gone"].Turn, "an entry whose message is gone must be marked unaddressable")

	m.BackfillTurns("s", map[string]int{"m1": 0, "m2": 1})
	byID = map[string]Entry{}
	for _, se := range st.LoadAll("s") {
		byID[se.ID] = se.Entry
	}
	require.Equal(t, 5, byID["m1"].Turn)
}

func TestCompactWithIndexNumbersArchivedEntries(t *testing.T) {
	m := NewManager()
	msgs := []message.Message{
		textMsg("a", message.User, "first"),
		textMsg("b", message.Assistant, "second"),
	}
	res := m.CompactWithBudget("s", msgs, 0, map[string]int{"a": 10, "b": 11})
	require.NotEmpty(t, res.Anchors)

	got := m.RecallByRange("s", 10, 11, 1, 20, 10_000, 500)
	require.Equal(t, 10, got.First)
	require.Equal(t, 11, got.Last)
	require.Len(t, got.Entries, 2)
	require.False(t, strings.Contains(got.Entries[0].Text, factHeader))
}

func TestRecallReportsBudgetClipping(t *testing.T) {
	st, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	m := NewManagerWithStore(st)

	long := strings.Repeat("alpha beta gamma delta ", 400)
	m.CompactWithBudget("s", []message.Message{
		textMsg("m0", message.User, "start the task"),
		textMsg("m1", message.Assistant, long),
		textMsg("m2", message.Assistant, long),
		textMsg("m3", message.Assistant, long),
	}, 0, map[string]int{"m0": 0, "m1": 1, "m2": 2, "m3": 3})

	clipped := m.RecallByRange("s", 1, 3, 1, 20, 600, 500)
	require.Len(t, clipped.Entries, 1)
	require.True(t, clipped.Truncated, "a budget-clipped page is a partial answer")
	require.Equal(t, []int{2, 3}, clipped.Dropped, "the cut-off entries must be named, not lost")
	require.True(t, clipped.ClippedText, "the returned entry was shortened to the per-entry cap")

	roomy := m.RecallByRange("s", 1, 3, 1, 20, 100_000, 50_000)
	require.Len(t, roomy.Entries, 3)
	require.False(t, roomy.Truncated)
	require.Empty(t, roomy.Dropped)
	require.False(t, roomy.ClippedText)

	reversed := m.RecallByIndex("s", []int{3, 1}, 100_000, 50_000)
	require.Len(t, reversed.Entries, 2)
	require.Equal(t, []int{3, 1}, []int{reversed.Entries[0].Turn, reversed.Entries[1].Turn})

	ex := m.RecallByIndex("s", []int{1, 2}, 600, 500)
	require.Len(t, ex.Entries, 1)
	require.Equal(t, []int{2}, ex.Dropped)
}
