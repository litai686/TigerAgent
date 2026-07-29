package context

import (
	"context"
	"strings"
	"sync"
)

// QueryExpander rewrites a user's recall query into alternative phrasings or
// sub-questions before retrieval. This is the "LLM query expansion" lever that
// closes the paraphrase gap embedding models are usually bought to solve: a
// user asking "撤销上次提交" should still recall the archived "revert HEAD~1"
// detail. Expansion runs per submit (only when there is archived history worth
// searching) and every variant is fused via RRF, so a relevant doc that ranks
// in ANY variant surfaces.
type QueryExpander interface {
	Expand(ctx context.Context, query string) ([]string, error)
}

// NoopExpander performs no expansion. It is the default (nil expander is also
// treated as no-op) so recall behavior is unchanged unless one is configured.
type NoopExpander struct{}

// Expand returns no variants.
func (NoopExpander) Expand(_ context.Context, _ string) ([]string, error) { return nil, nil }

// CompletionFunc is a minimal model-call seam so the LLM expander stays
// decoupled from any specific client/provider. The caller wires it to its
// large model's completion endpoint.
type CompletionFunc func(ctx context.Context, prompt string) (string, error)

// LLMExpander is the production query expander: it asks the existing model to
// generate 3-5 alternative phrasings / sub-questions for the user's request so
// sparse retrieval can surface paraphrased history. It is safe by contract:
// any error or empty result degrades to the original query (no recall loss).
// Results are cached per query so repeated submits are free.
type LLMExpander struct {
	Complete CompletionFunc
	// MaxVariants caps how many lines are kept (default 5).
	MaxVariants int

	mu    sync.Mutex
	cache map[string][]string
}

// expanderCacheLimit bounds the per-query result cache. Queries embed the
// user's full request text and are mostly unique, so without a cap the cache
// is a slow one-way memory leak in a long-lived process. When the limit is
// hit the cache is simply reset (hit rate is near zero anyway).
const expanderCacheLimit = 256

// NewLLMExpander builds an LLM-backed expander around a completion function.
func NewLLMExpander(fn CompletionFunc) *LLMExpander {
	return &LLMExpander{Complete: fn, MaxVariants: 5, cache: make(map[string][]string)}
}

const llmExpandPrompt = `You are helping a code assistant recall relevant past discussion from its archive. Given the user's current request, write up to 5 alternative phrasings or narrower sub-questions that would help retrieve the matching archived history (file paths, function names, error codes, symbols, decisions). Prefer concrete entities over paraphrase. Output one phrase per line, no numbering, no explanation.`

// Expand asks the model for query variants and returns the parsed lines.
func (e *LLMExpander) Expand(ctx context.Context, query string) ([]string, error) {
	if e.Complete == nil || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	e.mu.Lock()
	if v, ok := e.cache[query]; ok {
		e.mu.Unlock()
		return v, nil
	}
	e.mu.Unlock()

	prompt := llmExpandPrompt + "\n\nUser request: " + query
	raw, err := e.Complete(ctx, prompt)
	if err != nil {
		return nil, err
	}
	vars := parseExpandLines(raw, e.MaxVariants)
	e.mu.Lock()
	if len(e.cache) >= expanderCacheLimit {
		e.cache = make(map[string][]string)
	}
	e.cache[query] = vars
	e.mu.Unlock()
	return vars, nil
}

// parseExpandLines extracts non-empty, de-duplicated variant lines, trimming
// markdown bullets/numbering the model may add.
func parseExpandLines(raw string, max int) []string {
	var out []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		t := strings.TrimSpace(line)
		t = strings.TrimLeft(t, "-*•0123456789.)\t ")
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if max > 0 && len(out) >= max {
			break
		}
	}
	return out
}

// HeuristicExpander is an offline, dependency-free approximation of LLM
// expansion used for replay/evaluation and as a zero-cost fallback. It derives
// variants that exercise the entity index: an "entities only" focus query, and
// a synonym-expanded query using a small CN<->EN code-term dictionary so
// cross-lingual paraphrase (超时 -> timeout) is recovered without a model.
type HeuristicExpander struct{}

// Expand returns entity-focused and synonym-expanded query variants.
func (HeuristicExpander) Expand(_ context.Context, query string) ([]string, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	var vars []string
	// 1) Entities-only focus query: drop filler, keep the symbols/paths that
	// identify the topic. This aligns the query to the high-weight entity index.
	if ents := extractEntities(query); len(ents) > 0 {
		vars = append(vars, strings.Join(dedup(ents), " "))
	}
	// 2) Synonym-expanded query: replace known CN<->EN code terms so a
	// Chinese phrasing still matches an English-archived entity.
	if exp := expandSynonyms(query); exp != query {
		vars = append(vars, exp)
	}
	return vars, nil
}

// expandSynonyms applies the built-in bilingual code-term dictionary.
func expandSynonyms(q string) string {
	out := q
	for cn, en := range synonymDict {
		if strings.Contains(out, cn) {
			out = strings.ReplaceAll(out, cn, en)
		}
	}
	return out
}

// synonymDict is a tiny CN<->EN code-term map demonstrating cross-lingual
// paraphrase recovery offline. Production uses the LLM expander, which handles
// arbitrary phrasing; this keeps the replay self-contained and reproducible.
var synonymDict = map[string]string{
	"超时":  "timeout",
	"重试":  "retry",
	"连接":  "connection",
	"错误":  "error",
	"失败":  "failed",
	"配置":  "config",
	"上下文": "context",
	"压缩":  "compress",
	"注入":  "inject",
	"归档":  "archive",
}

func dedup(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
