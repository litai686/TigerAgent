package context

import (
	"context"
	"strings"
	"sync"
)

type QueryExpander interface {
	Expand(ctx context.Context, query string) ([]string, error)
}

type NoopExpander struct{}

func (NoopExpander) Expand(_ context.Context, _ string) ([]string, error) { return nil, nil }

type CompletionFunc func(ctx context.Context, prompt string) (string, error)

type LLMExpander struct {
	Complete    CompletionFunc
	MaxVariants int

	mu    sync.Mutex
	cache map[string][]string
}

const expanderCacheLimit = 256

func NewLLMExpander(fn CompletionFunc) *LLMExpander {
	return &LLMExpander{Complete: fn, MaxVariants: 5, cache: make(map[string][]string)}
}

const llmExpandPrompt = `You are helping a code assistant recall relevant past discussion from its archive. Given the user's current request, write up to 5 alternative phrasings or narrower sub-questions that would help retrieve the matching archived history (file paths, function names, error codes, symbols, decisions). Prefer concrete entities over paraphrase. Output one phrase per line, no numbering, no explanation.`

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

type HeuristicExpander struct{}

func (HeuristicExpander) Expand(_ context.Context, query string) ([]string, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	var vars []string
	if ents := extractEntities(query); len(ents) > 0 {
		vars = append(vars, strings.Join(dedup(ents), " "))
	}
	if exp := expandSynonyms(query); exp != query {
		vars = append(vars, exp)
	}
	return vars, nil
}

func expandSynonyms(q string) string {
	out := q
	for cn, en := range synonymDict {
		if strings.Contains(out, cn) {
			out = strings.ReplaceAll(out, cn, en)
		}
	}
	return out
}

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
