package context

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// EntityNgramIndex is the upgraded offline Rail 3 retriever. Where NgramIndex
// treats every character/word token equally (great recall, high noise), this
// index separates significant CODE ENTITIES (file paths, identifiers,
// camelCase symbols, UUIDs, versions, error codes) from ordinary n-gram
// overlap and weights them far higher. Code/agent conversation history is
// dominated by entity references, so promoting them sharply improves
// precision and recall on the queries that actually matter, while the original
// n-gram signal is kept as a lower-weighted safety net (CJK bigrams included
// so Chinese recall still works).
//
// It implements the same Index interface as NgramIndex, so the Manager fuses
// it with the n-gram index (and the optional dense embedding index) via RRF —
// n-gram stays the permanent fallback, entity ranking just lifts the right
// detail to the top. No external dependency, no CGO.
type EntityNgramIndex struct {
	mu   sync.RWMutex
	docs []entityDoc
	// positions maps Entry ID+session to its slot in docs so re-adding an
	// entry replaces it instead of appending a duplicate, matching
	// NgramIndex. A hydration retry can replay an entry that was added while
	// the archive read was failing; without this the entity list and the df
	// table would double-count it.
	positions map[string]int
	// df is the document frequency of every indexed token (across both the
	// entity and n-gram maps) so IDF can be computed in O(1) per query token.
	df map[string]int
}

type entityDoc struct {
	Entry  Entry
	Ent    map[string]int // significant entities, weighted high
	Ngrams map[string]int // char/word n-grams, weighted low (fallback)
}

// entity/n-gram scoring weights. Entities dominate so a path or symbol match
// wins over incidental word overlap.
const (
	entityWeight = 3.0
	ngramWeight  = 1.0
)

var (
	reIdent   = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	reVersion = regexp.MustCompile(`\b\d+(?:\.\d+){1,3}\b`)
)

// NewEntityNgramIndex returns an empty entity-aware index.
func NewEntityNgramIndex() *EntityNgramIndex {
	return &EntityNgramIndex{positions: make(map[string]int), df: make(map[string]int)}
}

// extractEntities pulls significant code entities from text. It reuses the
// same path/UUID patterns the Salience Gate already trusts, plus breaks
// identifiers (buildAgent, AuthMiddleware, get_user) into their constituent
// words so a query mentioning "auth" still finds the archived "AuthMiddleware"
// detail. Only "code-like" identifiers are expanded (those with a digit, an
// internal uppercase boundary, or length >= 6) so common English words are not
// flooded into the entity map.
func extractEntities(s string) []string {
	var ents []string
	add := func(t string) {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" {
			ents = append(ents, t)
		}
	}
	// File paths and their segments.
	for _, p := range rePath.FindAllString(s, -1) {
		add(p)
		for _, seg := range strings.FieldsFunc(p, func(r rune) bool {
			return r == '/' || r == '\\' || r == '.'
		}) {
			if len(seg) > 2 {
				add(seg)
			}
		}
	}
	// UUIDs / error ids.
	for _, id := range reID.FindAllString(s, -1) {
		add(id)
	}
	// Versions (22.22.2, 1.2.3).
	for _, v := range reVersion.FindAllString(s, -1) {
		add(v)
	}
	// Identifiers -> code-like ones expanded into subwords.
	for _, id := range reIdent.FindAllString(s, -1) {
		if !isCodeLike(id) {
			continue
		}
		add(id)
		for _, w := range splitIdentifier(id) {
			if isCodeLike(w) {
				add(w)
			}
		}
	}
	return ents
}

// isCodeLike reports whether an identifier carries enough signal to be worth
// promoting to the entity index. Plain lowercase English words ("user",
// "timeout", "coordinator") are deliberately NOT code-like — they stay in the
// n-gram signal where they belong. Code-like means: contains a digit
// (v2.3.4, item9), is camelCase/PascalCase (buildAgent, AuthMiddleware), or is
// an ALL_CAPS constant (ERR_TIMEOUT, UUID). These are exactly the high-signal
// symbols that should outrank incidental word overlap.
func isCodeLike(id string) bool {
	if len(id) < 3 {
		return false
	}
	hasDigit, hasLower, hasUpper := false, false, false
	for _, r := range id {
		if unicode.IsDigit(r) {
			hasDigit = true
		}
		if unicode.IsLower(r) {
			hasLower = true
		}
		if unicode.IsUpper(r) {
			hasUpper = true
		}
	}
	if hasDigit {
		return true
	}
	if hasUpper && hasLower {
		return true // camelCase / PascalCase
	}
	if hasUpper && len(id) >= 4 {
		return true // ALL_CAPS constant
	}
	return false
}

// splitIdentifier breaks an identifier into its constituent words on case and
// letter/digit boundaries, e.g. "buildAgent" -> ["build","agent"],
// "AuthMiddleware" -> ["Auth","Middleware"]. The returned words are kept
// verbatim (callers lowercase them).
func splitIdentifier(s string) []string {
	var parts []string
	var cur []rune
	prev := rune(0)
	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, string(cur))
			cur = nil
		}
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
			flush()
			prev = 0
			continue
		}
		if len(cur) > 0 {
			pl := unicode.IsLower(prev)
			cu := unicode.IsUpper(r)
			diffKind := unicode.IsLetter(prev) != unicode.IsLetter(r)
			// Split on a lower->upper boundary (camelCase: build|Agent) and on
			// letter/digit kind changes, but NOT on upper->lower (that would
			// wrongly chop "Trace|ID" into "T|race|ID").
			if diffKind || (pl && cu) {
				flush()
			}
		}
		cur = append(cur, r)
		prev = r
	}
	flush()
	return parts
}

// Add archives an entry: its entities and n-grams are indexed and the global
// document frequency table is updated once per unique token. Re-adding an entry
// with the same ID and session replaces the previous document, exactly like
// NgramIndex, so a hydration retry cannot leave a duplicate behind.
func (ix *EntityNgramIndex) Add(e Entry) {
	ent := extractEntities(e.Text)
	ng := tokenizeNgram(e.Text)
	entMap := make(map[string]int, len(ent))
	for _, t := range ent {
		entMap[t]++
	}
	ngMap := make(map[string]int, len(ng))
	for _, t := range ng {
		ngMap[t]++
	}
	doc := entityDoc{Entry: e, Ent: entMap, Ngrams: ngMap}
	key := e.ID + "\x00" + e.SessionID
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.df == nil {
		ix.df = make(map[string]int)
	}
	if ix.positions == nil {
		ix.positions = make(map[string]int)
	}
	if i, ok := ix.positions[key]; ok {
		ix.dropDFLocked(ix.docs[i])
		ix.docs[i] = doc
		ix.addDFLocked(doc)
		return
	}
	ix.positions[key] = len(ix.docs)
	ix.addDFLocked(doc)
	ix.docs = append(ix.docs, doc)
}

// addDFLocked raises the document frequency once per unique token of doc.
// Callers must hold ix.mu.
func (ix *EntityNgramIndex) addDFLocked(d entityDoc) {
	seen := make(map[string]struct{}, len(d.Ent)+len(d.Ngrams))
	for t := range d.Ent {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		ix.df[t]++
	}
	for t := range d.Ngrams {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		ix.df[t]++
	}
}

// dropDFLocked undoes one addDFLocked for a document that is being replaced.
// Callers must hold ix.mu.
func (ix *EntityNgramIndex) dropDFLocked(d entityDoc) {
	seen := make(map[string]struct{}, len(d.Ent)+len(d.Ngrams))
	drop := func(t string) {
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		if ix.df[t] > 1 {
			ix.df[t]--
			return
		}
		delete(ix.df, t)
	}
	for t := range d.Ent {
		drop(t)
	}
	for t := range d.Ngrams {
		drop(t)
	}
}

// AddPrecomputed is identical to Add for the entity index: it keeps no vectors.
func (ix *EntityNgramIndex) AddPrecomputed(e Entry, _ []float32) { ix.Add(e) }

// idf returns the BM25-lite inverse document frequency for token t.
func (ix *EntityNgramIndex) idf(t string) float64 {
	df := ix.df[t]
	if df == 0 {
		df = 1
	}
	return math.Log(1 + float64(len(ix.docs))/float64(df))
}

// scoreDoc combines the entity and n-gram contributions for a query against a
// single document. Entity hits are weighted entityWeight times higher than
// n-gram hits, so a symbol/path match dominates incidental word overlap.
func (ix *EntityNgramIndex) scoreDoc(d entityDoc, qEnt, qNg []string) float64 {
	var s float64
	for _, t := range qNg {
		if c, ok := d.Ngrams[t]; ok {
			s += float64(c) * ngramWeight * ix.idf(t)
		}
	}
	for _, t := range qEnt {
		if c, ok := d.Ent[t]; ok {
			s += float64(c) * entityWeight * ix.idf(t)
		}
	}
	return s
}

func (ix *EntityNgramIndex) ranked(sessionID, query string, n int) []RankedEntry {
	qNg := tokenizeNgram(query)
	qEnt := extractEntities(query)
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	type scored struct {
		e     Entry
		score float64
	}
	res := make([]scored, 0, len(qNg)+len(qEnt))
	for _, d := range ix.docs {
		if sessionID != "" && d.Entry.SessionID != sessionID {
			continue
		}
		if s := ix.scoreDoc(d, qEnt, qNg); s > 0 {
			res = append(res, scored{d.Entry, s})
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

// RankedSearch returns entity-weighted BM25-lite scored entries for query,
// capped at n, for RRF fusion with the other retrievers.
func (ix *EntityNgramIndex) RankedSearch(sessionID, query string, n int) []RankedEntry {
	return ix.ranked(sessionID, query, n)
}

// Search returns the top-k entries for query within sessionID.
func (ix *EntityNgramIndex) Search(sessionID, query string, k int) []Entry {
	r := ix.ranked(sessionID, query, k)
	out := make([]Entry, len(r))
	for i, re := range r {
		out[i] = re.Entry
	}
	return out
}
