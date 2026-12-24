package context

import (
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/tigerAgent/tigerAgent/internal/tokencount"
)

type Entry struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	Turn      int    `json:"turn"`
	CreatedAt int64  `json:"created_at"`
}

type RankedEntry struct {
	Entry
	Score float64
	Hits  int
}

type Index interface {
	Add(e Entry)
	AddPrecomputed(e Entry, vec []float32)
	Search(sessionID, query string, k int) []Entry
	RankedSearch(sessionID, query string, n int) []RankedEntry
}

type indexedDoc struct {
	Entry Entry
	Terms map[string]int
}

func upsertDoc(docs []indexedDoc, seen map[string]int, d indexedDoc) []indexedDoc {
	key := d.Entry.ID + "\x00" + d.Entry.SessionID
	if i, ok := seen[key]; ok {
		docs[i] = d
		return docs
	}
	seen[key] = len(docs)
	return append(docs, d)
}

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

func rankDocs(docs []indexedDoc, q []string, sessionID string, limit int) []RankedEntry {
	nDocs := len(docs)
	idf := make(map[string]float64, len(q))
	for _, qt := range q {
		if _, ok := idf[qt]; !ok {
			idf[qt] = math.Log(1 + float64(nDocs)/float64(countDocsWith(docs, qt)))
		}
	}
	res := make([]RankedEntry, 0, len(q))
	for _, d := range docs {
		if sessionID != "" && d.Entry.SessionID != sessionID {
			continue
		}
		var score float64
		for _, qt := range q {
			if c, ok := d.Terms[qt]; ok {
				score += float64(c) * idf[qt]
			}
		}
		if score > 0 {
			res = append(res, RankedEntry{Entry: d.Entry, Score: score})
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Score > res[j].Score })
	if limit > 0 && len(res) > limit {
		res = res[:limit]
	}
	return res
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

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

type NgramIndex struct {
	mu   sync.RWMutex
	docs []indexedDoc
	seen map[string]int
}

func NewNgramIndex() *NgramIndex {
	return &NgramIndex{}
}

func (ix *NgramIndex) Add(e Entry) {
	terms := make(map[string]int, 16)
	for _, t := range tokenizeNgram(e.Text) {
		terms[t]++
	}
	ix.mu.Lock()
	if ix.seen == nil {
		ix.seen = make(map[string]int)
	}
	ix.docs = upsertDoc(ix.docs, ix.seen, indexedDoc{Entry: e, Terms: terms})
	ix.mu.Unlock()
}

func (ix *NgramIndex) Search(sessionID, query string, k int) []Entry {
	q := tokenizeNgram(query)
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	ranked := rankDocs(ix.docs, q, sessionID, k)
	out := make([]Entry, len(ranked))
	for i, r := range ranked {
		out[i] = r.Entry
	}
	return out
}

func (ix *NgramIndex) RankedSearch(sessionID, query string, n int) []RankedEntry {
	q := tokenizeNgram(query)
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return rankDocs(ix.docs, q, sessionID, n)
}

func (ix *NgramIndex) AddPrecomputed(e Entry, _ []float32) { ix.Add(e) }

const rrfK = 60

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

func approxTokens(s string) int64 {
	return tokencount.Count(s)
}
