package context

import (
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// Entry is one archived unit of history available for on-demand recall
// (Rail 3). Compression turns "lost" into "archived".
type Entry struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	Turn      int    `json:"turn"`
	CreatedAt int64  `json:"created_at"`
}

// RankedEntry pairs an archived Entry with its retrieval score. It is the
// unit RRF fusion consumes: each retriever emits its own ranked list and the
// fused result merges them by reciprocal rank.
type RankedEntry struct {
	Entry
	Score float64
	// Hits counts how many ranked lists contributed this entry during RRF
	// fusion. It is a cross-retriever/cross-query consensus signal used for
	// diagnostics and thresholding by the strict recall path.
	Hits int
}

// Index is the retrieval interface for archived (compressed-away) history. A
// real embedding-backed index can implement this same interface; the default
// KeywordIndex is dependency-free.
type Index interface {
	Add(e Entry)
	// AddPrecomputed archives an entry, reusing a precomputed dense vector
	// when provided. It lets the Manager re-hydrate the index from the
	// persistent store without re-running an (expensive) embedder; a nil or
	// empty vector makes the index embed on demand (or degrade to n-gram).
	AddPrecomputed(e Entry, vec []float32)
	Search(sessionID, query string, k int) []Entry
	// RankedSearch returns scored entries (not truncated to k) so the
	// Manager can fuse multiple retrievers via RRF.
	RankedSearch(sessionID, query string, n int) []RankedEntry
}

// KeywordIndex is a BM25-lite retriever used when no embedding model is
// configured. It ranks stored entries by token overlap weighted with a cheap
// IDF so the most relevant archived detail surfaces on recall.
type KeywordIndex struct {
	mu   sync.RWMutex
	docs []indexedDoc
}

type indexedDoc struct {
	Entry Entry
	Terms map[string]int
}

// NewKeywordIndex returns an empty in-memory index.
func NewKeywordIndex() *KeywordIndex {
	return &KeywordIndex{}
}

func tokenize(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' ||
			r == '/' || r == ':' || r == '.' || r == '-' || r == '\\')
	})
}

func (ix *KeywordIndex) Add(e Entry) {
	terms := make(map[string]int, 16)
	for _, t := range tokenize(e.Text) {
		terms[t]++
	}
	ix.mu.Lock()
	ix.docs = append(ix.docs, indexedDoc{Entry: e, Terms: terms})
	ix.mu.Unlock()
}

// countDocsWith returns how many documents contain term t.
func countDocsWith(docs []indexedDoc, t string) int {
	n := 0
	for _, d := range docs {
		if _, ok := d.Terms[t]; ok {
			n++
		}
	}
	if n == 0 {
		n = 1
	}
	return n
}

// Search returns the top-k entries for query within sessionID (empty sessionID
// matches across sessions).
func (ix *KeywordIndex) Search(sessionID, query string, k int) []Entry {
	q := tokenize(query)
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	n := len(ix.docs)
	type scored struct {
		e     Entry
		score float64
	}
	res := make([]scored, 0, len(q))
	for _, d := range ix.docs {
		if sessionID != "" && d.Entry.SessionID != sessionID {
			continue
		}
		var score float64
		for _, qt := range q {
			c, ok := d.Terms[qt]
			if !ok {
				continue
			}
			idf := math.Log(1 + float64(n)/float64(countDocsWith(ix.docs, qt)))
			score += float64(c) * idf
		}
		if score > 0 {
			res = append(res, scored{d.Entry, score})
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].score > res[j].score })
	if k > 0 && len(res) > k {
		res = res[:k]
	}
	out := make([]Entry, len(res))
	for i, r := range res {
		out[i] = r.e
	}
	return out
}

// RankedSearch returns the BM25-lite scored entries for query, capped at n. It
// mirrors Search but emits RankedEntry so the Manager can fuse this sparse
// ranking with the dense embedding ranking via RRF.
func (ix *KeywordIndex) RankedSearch(sessionID, query string, n int) []RankedEntry {
	q := tokenize(query)
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	nDocs := len(ix.docs)
	type scored struct {
		e     Entry
		score float64
	}
	res := make([]scored, 0, len(q))
	for _, d := range ix.docs {
		if sessionID != "" && d.Entry.SessionID != sessionID {
			continue
		}
		var score float64
		for _, qt := range q {
			c, ok := d.Terms[qt]
			if !ok {
				continue
			}
			idf := math.Log(1 + float64(nDocs)/float64(countDocsWith(ix.docs, qt)))
			score += float64(c) * idf
		}
		if score > 0 {
			res = append(res, scored{d.Entry, score})
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].score > res[j].score })
	if n > 0 && len(res) > n {
		res = res[:n]
	}
	out := make([]RankedEntry, len(res))
	for i, r := range res {
		out[i] = RankedEntry{Entry: r.e, Score: r.score}
	}
	return out
}

// AddPrecomputed is a no-op variant for the keyword index: it keeps no vectors.
func (ix *KeywordIndex) AddPrecomputed(e Entry, _ []float32) { ix.Add(e) }

// isCJK reports whether r is a CJK (or closely related) ideograph/syllabary
// that an ASCII word tokenizer would leave as one opaque rune. We treat Han,
// Hiragana, Katakana and Hangul as "needs character n-gram" so Chinese (and
// Japanese/Korean) recall works without an external segmenter.
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

// tokenizeNgram is a mixed-language tokenizer for offline retrieval:
//
//   - CJK runs are split into overlapping character bigrams (the classic
//     segmentation-free Chinese IR trick), e.g. "上下文压缩" -> {"上下",
//     "下文", "文压", "压缩"}.
//   - ASCII / digit runs keep the existing word tokenizer so English paths,
//     identifiers and versions stay intact.
//
// Bigrams (not unigrams) are used for CJK because single characters are far too
// frequent to carry signal; bigrams give strong overlap-based recall that
// rivals cheap embedding recall for keyword-style queries, with zero external
// dependencies.
func tokenizeNgram(s string) []string {
	s = strings.ToLower(s)
	var tokens []string
	var cjk []rune
	var ascii []rune

	flushAscii := func() {
		if len(ascii) == 0 {
			return
		}
		for _, tok := range strings.FieldsFunc(string(ascii), func(r rune) bool {
			return !(unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' ||
				r == '/' || r == ':' || r == '.' || r == '-' || r == '\\')
		}) {
			tokens = append(tokens, tok)
		}
		ascii = ascii[:0]
	}
	flushCJK := func() {
		// Character bigrams capture adjacent CJK pairs.
		for i := 0; i+1 < len(cjk); i++ {
			tokens = append(tokens, string(cjk[i:i+2]))
		}
		cjk = cjk[:0]
	}

	for _, r := range s {
		switch {
		case isCJK(r):
			flushAscii()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' ||
			r == '/' || r == ':' || r == '.' || r == '-' || r == '\\':
			ascii = append(ascii, r)
		default:
			flushAscii()
			flushCJK()
		}
	}
	flushAscii()
	flushCJK()
	return tokens
}

// NgramIndex is the offline default Rail 3 retriever. It indexes CJK text with
// character bigrams and ASCII with word tokens, then ranks with the same
// BM25-lite IDF as KeywordIndex. This makes Chinese recall work out of the box
// with no embedding model or external dependency.
type NgramIndex struct {
	mu   sync.RWMutex
	docs []indexedDoc
}

// NewNgramIndex returns an empty n-gram index.
func NewNgramIndex() *NgramIndex {
	return &NgramIndex{}
}

func (ix *NgramIndex) Add(e Entry) {
	terms := make(map[string]int, 16)
	for _, t := range tokenizeNgram(e.Text) {
		terms[t]++
	}
	ix.mu.Lock()
	ix.docs = append(ix.docs, indexedDoc{Entry: e, Terms: terms})
	ix.mu.Unlock()
}

// Search returns the top-k entries for query within sessionID (empty sessionID
// matches across sessions), ranked by n-gram overlap weighted with IDF.
func (ix *NgramIndex) Search(sessionID, query string, k int) []Entry {
	q := tokenizeNgram(query)
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	n := len(ix.docs)
	type scored struct {
		e     Entry
		score float64
	}
	res := make([]scored, 0, len(q))
	for _, d := range ix.docs {
		if sessionID != "" && d.Entry.SessionID != sessionID {
			continue
		}
		var score float64
		for _, qt := range q {
			c, ok := d.Terms[qt]
			if !ok {
				continue
			}
			idf := math.Log(1 + float64(n)/float64(countDocsWith(ix.docs, qt)))
			score += float64(c) * idf
		}
		if score > 0 {
			res = append(res, scored{d.Entry, score})
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].score > res[j].score })
	if k > 0 && len(res) > k {
		res = res[:k]
	}
	out := make([]Entry, len(res))
	for i, r := range res {
		out[i] = r.e
	}
	return out
}

// RankedSearch returns the n-gram BM25-lite scored entries for query, capped at
// n. It mirrors Search but emits RankedEntry so the Manager can fuse this
// sparse (CJK-aware) ranking with the dense embedding ranking via RRF.
func (ix *NgramIndex) RankedSearch(sessionID, query string, n int) []RankedEntry {
	q := tokenizeNgram(query)
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	nDocs := len(ix.docs)
	type scored struct {
		e     Entry
		score float64
	}
	res := make([]scored, 0, len(q))
	for _, d := range ix.docs {
		if sessionID != "" && d.Entry.SessionID != sessionID {
			continue
		}
		var score float64
		for _, qt := range q {
			c, ok := d.Terms[qt]
			if !ok {
				continue
			}
			idf := math.Log(1 + float64(nDocs)/float64(countDocsWith(ix.docs, qt)))
			score += float64(c) * idf
		}
		if score > 0 {
			res = append(res, scored{d.Entry, score})
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].score > res[j].score })
	if n > 0 && len(res) > n {
		res = res[:n]
	}
	out := make([]RankedEntry, len(res))
	for i, r := range res {
		out[i] = RankedEntry{Entry: r.e, Score: r.score}
	}
	return out
}

// AddPrecomputed is a no-op variant for the n-gram index: it keeps no vectors.
func (ix *NgramIndex) AddPrecomputed(e Entry, _ []float32) { ix.Add(e) }

// rrfK is the Reciprocal Rank Fusion constant. A small k dampens the advantage
// of a top-ranked item in one list so a result that ranks well in BOTH the
// dense and sparse lists still wins; this is what makes Rail 3 recall robust
// to either retriever missing on its own.
const rrfK = 60

// rrfFuse merges multiple ranked result lists by Reciprocal Rank Fusion. Each
// list contributes 1/(rank+k) to an entry's fused score; an entry that surfaces
// highly in both the embedding and n-gram lists therefore floats to the top
// even when neither list would surface it alone. Duplicate entries across lists
// accumulate their contributions.
func rrfFuse(lists ...[]RankedEntry) []RankedEntry {
	fused := make(map[string]RankedEntry)
	for _, list := range lists {
		for rank, re := range list {
			id := re.Entry.ID
			add := 1.0 / float64(rank+1+rrfK)
			if cur, ok := fused[id]; ok {
				cur.Score += add
				cur.Hits++
				fused[id] = cur
			} else {
				fused[id] = RankedEntry{Entry: re.Entry, Score: add, Hits: 1}
			}
		}
	}
	out := make([]RankedEntry, 0, len(fused))
	for _, re := range fused {
		out = append(out, re)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out
}

// approxTokens is the context package's dependency-free token estimate
// (≈4 chars/token). It is intentionally crude: recall budgeting only needs to
// approximate how much of the 70% context target the recalled history will
// consume, not bill precisely.
func approxTokens(s string) int64 {
	if s == "" {
		return 0
	}
	return int64((len([]rune(s)) + 3) / 4)
}
