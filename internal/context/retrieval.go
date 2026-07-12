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

// Index is the retrieval interface for archived (compressed-away) history. A
// real embedding-backed index can implement this same interface; the default
// KeywordIndex is dependency-free.
type Index interface {
	Add(e Entry)
	Search(sessionID, query string, k int) []Entry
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

// Embedder computes a dense vector for a piece of text. A real implementation
// calls a local model or embedding API; the offline default (nil) makes
// EmbeddingIndex degrade to the n-gram index, so Rail 3 always works.
type Embedder func(text string) ([]float32, error)

// EmbeddingIndex is the embedding-backed Rail 3 retriever. When an Embedder is
// configured it ranks by cosine similarity of dense vectors; otherwise (or when
// an embedding cannot be produced) it falls back to the offline NgramIndex so
// already-archived history stays searchable. This is the "embedding retrieval
// interface" of the five-rail architecture, kept dependency-free by design.
type EmbeddingIndex struct {
	mu       sync.RWMutex
	embedder Embedder
	fallback *NgramIndex
	docs     []embeddedDoc
}

type embeddedDoc struct {
	Entry Entry
	Vec   []float32
}

// NewEmbeddingIndex returns an embedding-backed index. A nil embedder yields a
// pure n-gram index (the offline default behavior).
func NewEmbeddingIndex(e Embedder) *EmbeddingIndex {
	return &EmbeddingIndex{embedder: e, fallback: NewNgramIndex()}
}

// Add archives the entry into both the embedding store and the n-gram fallback
// so recall works regardless of which path is active.
func (ix *EmbeddingIndex) Add(e Entry) {
	ix.fallback.Add(e)
	ed := embeddedDoc{Entry: e}
	if ix.embedder != nil {
		if v, err := ix.embedder(e.Text); err == nil && len(v) > 0 {
			ed.Vec = v
		}
	}
	ix.mu.Lock()
	ix.docs = append(ix.docs, ed)
	ix.mu.Unlock()
}

// Search ranks by cosine similarity of dense vectors when available; otherwise
// it uses the offline n-gram fallback.
func (ix *EmbeddingIndex) Search(sessionID, query string, k int) []Entry {
	if ix.embedder != nil {
		qv, err := ix.embedder(query)
		if err == nil && len(qv) > 0 {
			ix.mu.RLock()
			type scored struct {
				e     Entry
				score float64
			}
			res := make([]scored, 0, len(ix.docs))
			for _, d := range ix.docs {
				if sessionID != "" && d.Entry.SessionID != sessionID {
					continue
				}
				if len(d.Vec) != len(qv) {
					continue
				}
				if s := cosine(d.Vec, qv); s > 0 {
					res = append(res, scored{d.Entry, s})
				}
			}
			ix.mu.RUnlock()
			sort.Slice(res, func(i, j int) bool { return res[i].score > res[j].score })
			if k > 0 && len(res) > k {
				res = res[:k]
			}
			out := make([]Entry, len(res))
			for i, r := range res {
				out[i] = r.e
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	return ix.fallback.Search(sessionID, query, k)
}

// cosine returns the cosine similarity of two equal-length vectors.
func cosine(a, b []float32) float64 {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		av := float64(a[i])
		bv := float64(b[i])
		dot += av * bv
		na += av * av
		nb += bv * bv
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
