package context

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func genSyntheticCorpus(seed int64) []Entry {
	rng := rand.New(rand.NewSource(seed))
	modules := []struct {
		path, sym, code string
	}{
		{"internal/agent/coordinator.go", "buildAgent", "ERR_COORD"},
		{"internal/context/retrieval.go", "RankedSearch", "ERR_NIL"},
		{"internal/cmd/session.go", "runSessionDelete", "ERR_DELETE"},
		{"internal/config/config.go", "Options", "ERR_CFG"},
		{"internal/agent/agent.go", "recallContextForStep", "ERR_RECALL"},
	}
	filler := []string{
		"we should discuss the overall approach and weigh the tradeoffs",
		"the implementation needs careful error handling and clear logging",
		"let us consider the user experience and keep the interface simple",
		"this part of the design should stay flexible for future changes",
	}
	var entries []Entry
	for s := 0; s < 6; s++ {
		sessionID := fmt.Sprintf("sess-%d", s)
		for i := 0; i < 40; i++ {
			m := modules[rng.Intn(len(modules))]
			var text string
			if rng.Float32() < 0.6 {
				text = fmt.Sprintf("fix %s in %s via %s reported %s; also %s",
					m.sym, m.path, m.sym, m.code, filler[rng.Intn(len(filler))])
			} else {
				text = filler[rng.Intn(len(filler))]
			}
			entries = append(entries, Entry{
				ID:        fmt.Sprintf("%s-e%d", sessionID, i),
				SessionID: sessionID,
				Text:      text,
				Turn:      i,
			})
		}
	}
	return entries
}

func newManagerA(entries []Entry) *Manager {
	m := &Manager{Index: NewNgramIndex(), States: NewStateStore(), Extractor: RuleExtractor{}}
	for _, e := range entries {
		m.Index.Add(e)
	}
	return m
}

func newManagerB(entries []Entry) *Manager {
	m := &Manager{
		Index:       NewNgramIndex(),
		EntityIndex: NewEntityNgramIndex(),
		States:      NewStateStore(),
		Extractor:   RuleExtractor{},
	}
	for _, e := range entries {
		m.Index.Add(e)
		m.EntityIndex.Add(e)
	}
	return m
}

func newManagerC(entries []Entry) *Manager {
	m := newManagerB(entries)
	m.Expander = HeuristicExpander{}
	return m
}

func evalRecall(m *Manager, entries []Entry, Ks []int) (map[int]float64, float64) {
	recall := make(map[int]float64, len(Ks))
	for _, k := range Ks {
		recall[k] = 0
	}
	mrrSum := 0.0
	count := 0
	for i := 1; i < len(entries); i++ {
		q := entries[i]
		qEnt := map[string]bool{}
		for _, e := range extractEntities(q.Text) {
			qEnt[e] = true
		}
		if len(qEnt) == 0 {
			continue
		}
		rel := map[string]bool{}
		for j := 0; j < i; j++ {
			shared := false
			for _, e := range extractEntities(entries[j].Text) {
				if qEnt[e] {
					shared = true
					break
				}
			}
			if shared {
				rel[entries[j].ID] = true
			}
		}
		if len(rel) == 0 {
			continue
		}
		ranked := m.RecallRanked(context.Background(), q.SessionID, q.Text, 50)
		count++
		firstRel := 0
		for rank, re := range ranked {
			if rel[re.Entry.ID] {
				if firstRel == 0 {
					firstRel = rank + 1
				}
				for _, k := range Ks {
					if rank < k {
						recall[k]++
					}
				}
			}
		}
		if firstRel > 0 {
			mrrSum += 1.0 / float64(firstRel)
		}
	}
	n := float64(count)
	for k := range recall {
		recall[k] /= n
	}
	return recall, mrrSum / n
}

func printReplayTable(t *testing.T, name string, a, b, c map[int]float64, ma, mb, mc float64) {
	t.Logf("=== Rail 3 recall replay: %s ===", name)
	t.Logf("%-10s | %-12s | %-12s | %-12s", "metric", "A ngram", "B +entity", "C +expansion")
	ks := []int{5, 10}
	for _, k := range ks {
		t.Logf("recall@%-4d | %-12.3f | %-12.3f | %-12.3f", k, a[k], b[k], c[k])
	}
	t.Logf("%-10s | %-12.3f | %-12.3f | %-12.3f", "MRR", ma, mb, mc)
}

func TestReplayOffline(t *testing.T) {
	entries := genSyntheticCorpus(42)
	Ks := []int{5, 10}

	aRec, aMRR := evalRecall(newManagerA(entries), entries, Ks)
	bRec, bMRR := evalRecall(newManagerB(entries), entries, Ks)
	cRec, cMRR := evalRecall(newManagerC(entries), entries, Ks)
	printReplayTable(t, "synthetic corpus (6 sessions x 40 turns)", aRec, bRec, cRec, aMRR, bMRR, cMRR)

	require.GreaterOrEqual(t, bRec[10], aRec[10], "entity index should improve or match recall@10")
	require.GreaterOrEqual(t, bMRR, aMRR, "entity index should improve or match MRR")
	require.GreaterOrEqual(t, cRec[10], bRec[10], "expansion should not regress recall@10")
}

func TestReplayRealDB(t *testing.T) {
	dir := os.Getenv("RAIL3_REPLAY_DB")
	if dir == "" {
		t.Skip("set RAIL3_REPLAY_DB=/path/to/datadir to replay against a real rail3.db")
	}
	store, err := NewSQLiteStore(dir)
	require.NoError(t, err)
	defer store.Close()
	all := store.LoadAll("")
	if len(all) == 0 {
		t.Skip("rail3.db has no archived entries")
	}
	entries := make([]Entry, 0, len(all))
	for _, se := range all {
		entries = append(entries, se.Entry)
	}
	Ks := []int{5, 10}
	aRec, aMRR := evalRecall(newManagerA(entries), entries, Ks)
	bRec, bMRR := evalRecall(newManagerB(entries), entries, Ks)
	cRec, cMRR := evalRecall(newManagerC(entries), entries, Ks)
	printReplayTable(t, fmt.Sprintf("real rail3.db (%d entries)", len(entries)), aRec, bRec, cRec, aMRR, bMRR, cMRR)
}

func TestQueryExpansionRecoversParaphrase(t *testing.T) {
	archived := Entry{
		ID:        "a1",
		SessionID: "s",
		Text:      "fix the timeout in internal/agent/coordinator.go buildAgent",
		Turn:      0,
	}

	raw := newManagerB([]Entry{archived})
	rawRanked := raw.RecallRanked(context.Background(), "s", "之前那个内部协调器的超时问题怎么修", 10)
	rawHit := containsID(rawRanked, "a1")

	exp := newManagerC([]Entry{archived})
	expRanked := exp.RecallRanked(context.Background(), "s", "之前那个内部协调器的超时问题怎么修", 10)
	expHit := containsID(expRanked, "a1")

	require.False(t, rawHit, "CN-only query must miss the EN-archived entity without expansion")
	require.True(t, expHit, "HeuristicExpander CN->EN synonym must recover the archived entry")
}

func containsID(ranked []RankedEntry, id string) bool {
	for _, re := range ranked {
		if re.Entry.ID == id {
			return true
		}
	}
	return false
}
