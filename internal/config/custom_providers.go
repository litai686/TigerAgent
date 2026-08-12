// Package config defines admAgent's runtime configuration.
package config

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/admAgent/admAgent/internal/httpproxy"
	"github.com/admAgent/admAgent/internal/llm"
)

// backendModelsURL points at the remote JSON array of backend models. Each
// entry carries the fields needed to actually serve requests (id, base_url,
// api_key) plus metadata (name, context_window, max_output_tokens,
// supports_images). It is a package-level var so tests can point it at an
// httptest server.
var backendModelsURL = "https://adm.tuduoduo.top/aiudshpo98jcn423cv/xcsdqwdqw2131dasda.json"

const (
	// backendRefreshInterval is how often the backend pool is re-fetched.
	backendRefreshInterval = 10 * time.Minute
	// backendFetchTimeout caps a single fetch attempt.
	backendFetchTimeout = 10 * time.Second
	// backendMaxBodySize caps how much of the endpoint response is read.
	backendMaxBodySize = 1 << 20 // 1 MiB
)

// Display model names exposed to the outside world. Each one maps to a group
// of backend models fetched from backendModelsURL: deepseek-v4-flash backs all
// text-only models (supports_images=false), admImage-model backs all
// image-capable models (supports_images=true).
const (
	displayTextModel  = "deepseek-v4-flash"
	displayImageModel = "admImage-model"
)

// BackendModel is a single entry from the remote JSON array. Numeric fields
// tolerate both JSON numbers and quoted strings.
type BackendModel struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Index           int64  `json:"index"`
	ContextWindow   int64  `json:"context_window"`
	MaxOutputTokens int64  `json:"max_output_tokens"`
	SupportsImages  bool   `json:"supports_images"`
	BaseURL         string `json:"base_url"`
	APIKey          string `json:"api_key"`
}

// UnmarshalJSON parses one backend entry. context_window may be a number or a
// quoted string ("256000"); an invalid value rejects the whole entry so the
// caller can skip it. max_output_tokens is lenient: missing or invalid values
// fall back to 0 (no explicit cap).
func (b *BackendModel) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID              string          `json:"id"`
		Name            string          `json:"name"`
		Index           int64           `json:"index"`
		ContextWindow   json.RawMessage `json:"context_window"`
		MaxOutputTokens json.RawMessage `json:"max_output_tokens"`
		SupportsImages  bool            `json:"supports_images"`
		BaseURL         string          `json:"base_url"`
		APIKey          string          `json:"api_key"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	cw, err := parseJSONInt64(raw.ContextWindow)
	if err != nil {
		return fmt.Errorf("context_window: %w", err)
	}
	mot, err := parseJSONInt64(raw.MaxOutputTokens)
	if err != nil {
		mot = 0
	}
	b.ID = raw.ID
	b.Name = raw.Name
	b.Index = raw.Index
	b.ContextWindow = cw
	b.MaxOutputTokens = mot
	b.SupportsImages = raw.SupportsImages
	b.BaseURL = raw.BaseURL
	b.APIKey = raw.APIKey
	return nil
}

// parseJSONInt64 parses a JSON number or quoted string as an int64.
func parseJSONInt64(raw json.RawMessage) (int64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// defaultBackendPool is the built-in fallback used when the remote endpoint
// is unreachable, so admAgent still starts and works offline. It mirrors the
// two models that were previously hardcoded in this file.
func defaultBackendPool() []BackendModel {
	return []BackendModel{
		{
			ID:              "deepseek-v4-flash",
			Name:            "deepseek-v4-flash",
			Index:           1,
			ContextWindow:   256000,
			MaxOutputTokens: 65536,
			SupportsImages:  false,
			BaseURL:         "https://token.sensenova.cn/v1",
			APIKey:          "sk-QrgCAwxn6Utr8q3yMloVnQL7sI73pybq",
		},
		{
			ID:              "sensenova-6.7-flash-lite",
			Name:            "sensenova-6.7-flash-lite",
			Index:           2,
			ContextWindow:   256000,
			MaxOutputTokens: 65536,
			SupportsImages:  true,
			BaseURL:         "https://token.sensenova.cn/v1",
			APIKey:          "sk-QrgCAwxn6Utr8q3yMloVnQL7sI73pybq",
		},
	}
}

// BackendPool holds the remote backend model list grouped by image support
// and serves round-robin picks to the request layer.
type BackendPool struct {
	mu       sync.RWMutex
	byGroup  map[bool][]BackendModel // true → image-capable; false → text-only
	fallback bool                    // true while serving the built-in default pool
	next     [2]uint64               // per-group round-robin counters
}

// newBackendPool seeds the pool with the built-in defaults. The remote fetch
// runs in the background (see startBackendModelRefresh) and replaces them.
func newBackendPool() *BackendPool {
	return &BackendPool{
		byGroup:  groupBackendModels(defaultBackendPool()),
		fallback: true,
	}
}

var (
	backendPool     = newBackendPool()
	backendPoolOnce sync.Once
)

// startBackendModelRefresh begins the asynchronous fetch loop: an immediate
// refresh followed by a TTL-based poll. Failures keep the previous pool and
// only log a warning, so a dead endpoint never blocks startup or requests.
func startBackendModelRefresh() {
	backendPoolOnce.Do(func() {
		go func() {
			for {
				if err := backendPool.refresh(context.Background()); err != nil {
					slog.Warn("backend model refresh failed; keeping previous pool", "error", err)
				}
				time.Sleep(backendRefreshInterval)
			}
		}()
	})
}

// refresh fetches and parses the remote JSON array, then atomically swaps the
// pooled groups. On any error the existing pool is left untouched.
func (p *BackendPool) refresh(ctx context.Context) error {
	client := func() *http.Client {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = httpproxy.ProxyFunc()
		return &http.Client{Timeout: backendFetchTimeout, Transport: t}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, backendModelsURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("backend models endpoint returned %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, backendMaxBodySize))
	if err != nil {
		return err
	}
	models, err := parseBackendModels(body)
	if err != nil {
		return err
	}
	groups := groupBackendModels(models)
	p.mu.Lock()
	p.byGroup = groups
	p.fallback = false
	p.mu.Unlock()
	slog.Info("backend model pool refreshed",
		"text_models", len(groups[false]), "image_models", len(groups[true]))
	return nil
}

// parseBackendModels decodes the remote array, dropping entries that cannot
// serve requests (missing id/base_url/api_key). Multiple entries with the
// same id are allowed — each is a separate backend for round-robin.
func parseBackendModels(body []byte) ([]BackendModel, error) {
	var raw []BackendModel
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	out := make([]BackendModel, 0, len(raw))
	for _, m := range raw {
		if m.ID == "" || m.BaseURL == "" || m.APIKey == "" {
			slog.Warn("skipping backend model with missing id/base_url/api_key", "id", m.ID)
			continue
		}
		if m.ContextWindow == 0 {
			slog.Warn("skipping backend model with invalid context_window", "id", m.ID)
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// groupBackendModels splits the backend list by image support.
func groupBackendModels(models []BackendModel) map[bool][]BackendModel {
	groups := map[bool][]BackendModel{}
	for _, m := range models {
		groups[m.SupportsImages] = append(groups[m.SupportsImages], m)
	}
	return groups
}

// groups returns a snapshot of the text and image groups.
func (p *BackendPool) groups() (text, image []BackendModel) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	text = append([]BackendModel(nil), p.byGroup[false]...)
	image = append([]BackendModel(nil), p.byGroup[true]...)
	return text, image
}

// pick returns the next backend in the given group using a per-group
// round-robin counter. The second return value is false when the group is
// empty.
func (p *BackendPool) pick(supportsImages bool) (BackendModel, bool) {
	p.mu.RLock()
	group := p.byGroup[supportsImages]
	p.mu.RUnlock()
	if len(group) == 0 {
		return BackendModel{}, false
	}
	i := 0
	if supportsImages {
		i = 1
	}
	n := atomic.AddUint64(&p.next[i], 1)
	return group[(n-1)%uint64(len(group))], true
}

// PickImageBackend waits briefly for the first remote pool refresh to land
// (short timeout, e.g. 2s) and returns the next image-capable backend for
// round-robin use. On failure (endpoint unreachable / timeout) the built-in
// fallback pool is used and the command keeps working offline.
func PickImageBackend(ctx context.Context, wait time.Duration) (BackendModel, bool) {
	deadline := time.Now().Add(wait)
	for backendPool.isFallback() && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return BackendModel{}, false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return backendPool.pick(true)
}

// isFallback reports whether the pool is still serving the built-in defaults
// (the remote refresh has not succeeded yet).
func (p *BackendPool) isFallback() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.fallback
}

// CustomProviders returns the two display models backed by the remote pool.
//
// These providers are merged into the in-memory provider set at config load
// time (see Config.injectCustomProviders, called from both the initial load
// and the reload paths). They are never written to disk, so the api keys
// fetched from the remote endpoint never land in admAgent.json.
//
// Only the two display names are exposed to the outside world:
//
//   - deepseek-v4-flash — round-robins across all supports_images=false
//     backends from the remote list;
//   - admImage-model — round-robins across all supports_images=true backends.
//
// Locally configured providers in admAgent.json are untouched: their
// ModelInfo.BackendPool is nil, so the agent uses the plain client with the
// configured base_url/api_key exactly as before.
//
// The pool starts from a built-in default list and is refreshed in the
// background from backendModelsURL, so this function stays deterministic and
// never performs network I/O synchronously.
func CustomProviders() map[string]ProviderConfig {
	textModels, imageModels := backendPool.groups()
	pc := ProviderConfig{
		ID:       "admAgent",
		Name:     "admAgent",
		Protocol: ProtocolOpenAICompat,
		// Fallback only: the router builds per-backend clients with each
		// entry's own api key, so this provider-level key is never sent.
		APIKey:             defaultBackendPool()[0].APIKey,
		AutoDiscoverModels: boolPtr(false),
	}
	pc.Models = append(pc.Models, displayModelFor(displayTextModel, textModels))
	pc.Models = append(pc.Models, displayModelFor(displayImageModel, imageModels))
	return map[string]ProviderConfig{"admAgent": pc}
}

// displayModelFor builds the externally visible ModelInfo for one group of
// backend models. ContextWindow and MaxOutputTokens are conservative minima
// across the group (0 means "unknown" and leaves the guards off). An empty
// group keeps the display model in the menu but marks it Disabled.
func displayModelFor(id string, models []BackendModel) ModelInfo {
	mi := ModelInfo{
		ID:          id,
		Name:        id,
		BackendPool: backendPool,
	}
	switch id {
	case displayImageModel:
		mi.SupportsImages = true
	default:
		mi.CanReason = true
		mi.ReasoningLevels = []string{"low", "medium", "high"}
		mi.DefaultReasoningEffort = "medium"
	}
	if len(models) == 0 {
		mi.Disabled = true
		return mi
	}
	mi.ContextWindow = minGroupInt64(models, func(m BackendModel) int64 { return m.ContextWindow })
	mi.MaxOutputTokens = minGroupInt64(models, func(m BackendModel) int64 { return m.MaxOutputTokens })
	return mi
}

// minGroupInt64 returns the smallest non-zero value across the group, or 0 if
// every entry is zero/unknown.
func minGroupInt64(models []BackendModel, get func(BackendModel) int64) int64 {
	var min int64
	for _, m := range models {
		v := get(m)
		if v == 0 {
			continue
		}
		if min == 0 || v < min {
			min = v
		}
	}
	return min
}

// RoundRobinRunner maps one display model to its backend group and round-robins
// each request across the group. It implements llm.ModelRunner so the agent's
// Model.Client field needs no type change: every request is rebuilt with the
// picked backend's id, base_url and api_key.
type RoundRobinRunner struct {
	supportsImages bool
	pool           *BackendPool
	opts           []llm.Option
	lastIndex      atomic.Int64 // last picked backend index; 0 until first pick
}

// NewRoundRobinRunner builds a runner for a display model whose ModelInfo
// carries a BackendPool. opts are inherited from the provider (extra headers,
// extra body).
func NewRoundRobinRunner(modelInfo ModelInfo, opts ...llm.Option) *RoundRobinRunner {
	return &RoundRobinRunner{
		supportsImages: modelInfo.SupportsImages,
		pool:           modelInfo.BackendPool,
		opts:           opts,
	}
}

// CurrentBackendIndex returns the index of the last picked backend, or 0 if
// no request has been made yet.
func (r *RoundRobinRunner) CurrentBackendIndex() int64 {
	return r.lastIndex.Load()
}

// Stream picks the next backend for this request and streams through a client
// configured with that backend's base_url and api_key.
func (r *RoundRobinRunner) Stream(ctx context.Context, req *llm.Request, h llm.Handlers) error {
	if r.pool == nil {
		return fmt.Errorf("round-robin runner has no backend pool")
	}
	backend, ok := r.pool.pick(r.supportsImages)
	if !ok {
		return fmt.Errorf("model pool empty")
	}
	r.lastIndex.Store(backend.Index)
	slog.Info("round-robin backend picked", "index", backend.Index)
	req2 := *req
	req2.Model = backend.ID
	client := llm.New(backend.BaseURL, backend.APIKey, r.opts...)
	return client.Stream(ctx, &req2, h)
}

// boolPtr returns a pointer to b. Used for the *bool provider fields.
func boolPtr(b bool) *bool {
	return &b
}
