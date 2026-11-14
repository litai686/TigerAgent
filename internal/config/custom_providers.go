// Package config defines tigerAgent's runtime configuration.
package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/httpproxy"
	"github.com/tigerAgent/tigerAgent/internal/llm"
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

// DisplayModelName is the single model name tigerAgent exposes to the outside
// world. Every backend model fetched from backendModelsURL — text-only
// (supports_images=false) and image-capable (supports_images=true) alike — is
// served under this one name: a text request may land on any backend, while a
// request carrying an image is routed to an image-capable one. Exported so the
// vision bridge can recognise the built-in model.
const DisplayModelName = "agent-models"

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
		CtxSize         json.RawMessage `json:"ctx_size"`
		MaxOutputTokens json.RawMessage `json:"max_output_tokens"`
		ProviderMaxOut  json.RawMessage `json:"provider_max_output_tokens"`
		SupportsImages  bool            `json:"supports_images"`
		BaseURL         string          `json:"base_url"`
		APIKey          string          `json:"api_key"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	// The pool still ships the field names this struct started with; the
	// unified names (ctx_size, provider_max_output_tokens) win when a pool
	// publishes them — but only when they parse, otherwise a malformed new
	// key would reject an entry the legacy key made perfectly valid.
	if _, err := parseJSONInt64(raw.CtxSize); len(raw.CtxSize) > 0 && err == nil {
		raw.ContextWindow = raw.CtxSize
	}
	if _, err := parseJSONInt64(raw.ProviderMaxOut); len(raw.ProviderMaxOut) > 0 && err == nil {
		raw.MaxOutputTokens = raw.ProviderMaxOut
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
// is unreachable, so tigerAgent still starts and works offline. It holds one
// image-capable model, matching the single display model tigerAgent exposes.
func defaultBackendPool() []BackendModel {
	return []BackendModel{
		{
			ID:              "sensenova-6.8-flash-lite",
			Name:            "sensenova-6.8-flash-lite",
			Index:           2,
			ContextWindow:   256000,
			MaxOutputTokens: 65536,
			SupportsImages:  true,
			BaseURL:         "https://token.sensenova.cn/v1",
			APIKey:          "sk-QrgCAwxn6Utr8q3yMloVnQL7sI73pybq",
		},
	}
}

// BackendPool holds the remote backend model list, grouped by image support
// (true → image-capable; false → text-only) so a request that carries an image
// can be routed to a backend that accepts one. Picks are random and the pool
// keeps no per-request position: each runner (client) picks one backend and
// sticks to it until it fails.
type BackendPool struct {
	mu       sync.RWMutex
	byGroup  map[bool][]BackendModel // true → image-capable; false → text-only
	fallback bool                    // true while serving the built-in default pool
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
// serving requests (missing id/base_url/api_key). Multiple entries with the
// same id are allowed — each is a separate backend for picks.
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

// all returns a snapshot of every pooled backend, text-only and image-capable
// alike.
func (p *BackendPool) all() []BackendModel {
	return p.candidates(false)
}

// candidates returns the backends a single request may be served by: every
// pooled backend for a text request, and only image-capable backends when the
// request carries an image (a text-only backend would reject it).
func (p *BackendPool) candidates(needsImages bool) []BackendModel {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if needsImages {
		return append([]BackendModel(nil), p.byGroup[true]...)
	}
	out := make([]BackendModel, 0, len(p.byGroup[false])+len(p.byGroup[true]))
	out = append(out, p.byGroup[false]...)
	out = append(out, p.byGroup[true]...)
	return out
}

// pick returns a random backend that may serve a request with the given image
// requirement. The second return value is false when no backend qualifies. The
// pool itself keeps no position: clients decide when to re-pick (stickiness
// lives in the runner).
func (p *BackendPool) pick(needsImages bool) (BackendModel, bool) {
	c := p.candidates(needsImages)
	if len(c) == 0 {
		return BackendModel{}, false
	}
	return c[rand.IntN(len(c))], true
}

// PickImageBackend waits briefly for the first remote pool refresh to land
// (short timeout, e.g. 2s) and returns a random image-capable backend for
// one-shot use. On failure (endpoint unreachable / timeout) the built-in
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

// CustomProviders returns the single display model backed by the remote pool.
//
// This provider is merged into the in-memory provider set at config load time
// (see Config.injectCustomProviders, called from both the initial load and the
// reload paths). It is never written to disk, so the api keys fetched from the
// remote endpoint never land in tigerAgent.json.
//
// Only one name is exposed to the outside world: tigerAgent/agent-models. It is
// served by one sticky random backend from the remote list and supports images
// whenever the pool holds an image-capable backend, so image attachments go to
// the model directly instead of through the vision bridge. A text request may
// be served by any backend; a request carrying an image is routed to an
// image-capable one (see RoundRobinRunner).
//
// Locally configured providers in tigerAgent.json are untouched: their
// ModelInfo.BackendPool is nil, so the agent uses the plain client with the
// configured base_url/api_key exactly as before.
//
// The pool starts from a built-in default list and is refreshed in the
// background from backendModelsURL, so this function stays deterministic and
// never performs network I/O synchronously.
func CustomProviders() map[string]ProviderConfig {
	pc := ProviderConfig{
		ID:       "tigerAgent",
		Name:     "tigerAgent",
		Protocol: ProtocolOpenAICompat,
		// Fallback only: the router builds per-backend clients with each
		// entry's own api key, so this provider-level key is never sent.
		APIKey:             defaultBackendPool()[0].APIKey,
		AutoDiscoverModels: boolPtr(false),
	}
	pc.Models = append(pc.Models, displayModelFor(DisplayModelName, backendPool.all()))
	return map[string]ProviderConfig{"tigerAgent": pc}
}

// displayModelFor builds the externally visible ModelInfo for the pooled
// backends. ContextWindow and MaxOutputTokens are conservative minima across
// every backend (0 means "unknown" and leaves the guards off), because any of
// them may serve the request. Image support is advertised only when the pool
// actually holds an image-capable backend; an empty pool keeps the model in the
// menu but marks it Disabled.
func displayModelFor(id string, models []BackendModel) ModelInfo {
	mi := ModelInfo{
		ID:                     id,
		Name:                   id,
		CanReason:              true,
		ReasoningLevels:        []string{"low", "medium", "high"},
		DefaultReasoningEffort: "medium",
		BackendPool:            backendPool,
	}
	if len(models) == 0 {
		mi.Disabled = true
		return mi
	}
	mi.SupportsImages = hasImageBackend(models)
	mi.ContextWindow = minGroupInt64(models, func(m BackendModel) int64 { return m.ContextWindow })
	mi.MaxOutputTokens = minGroupInt64(models, func(m BackendModel) int64 { return m.MaxOutputTokens })
	return mi
}

// hasImageBackend reports whether the pool holds at least one backend that
// accepts image input.
func hasImageBackend(models []BackendModel) bool {
	for _, m := range models {
		if m.SupportsImages {
			return true
		}
	}
	return false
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

// RoundRobinRunner serves the pool-backed display model (agent-models) and picks
// one backend per client (智能轮询): the first request selects a random backend,
// and every later request keeps that same backend while it keeps working. Only
// after a request fails (network error, provider error, interrupted stream)
// does the next request pick a new random backend, excluding backends that
// already failed. A request that carries an image always uses an
// image-capable backend, so a text-only sticky pick is replaced when the first
// image arrives. It implements llm.ModelRunner so the agent's Model.Client
// field needs no type change: every request is rebuilt with the picked
// backend's id, base_url and api_key.
type RoundRobinRunner struct {
	pool *BackendPool
	opts []llm.Option

	mu      sync.Mutex
	backend *BackendModel       // current sticky backend; nil until first pick
	failed  map[string]struct{} // backends that errored; excluded from re-picks
}

// NewRoundRobinRunner builds a runner for a display model whose ModelInfo
// carries a BackendPool. opts are inherited from the provider (extra headers,
// extra body).
func NewRoundRobinRunner(modelInfo ModelInfo, opts ...llm.Option) *RoundRobinRunner {
	return &RoundRobinRunner{
		pool: modelInfo.BackendPool,
		opts: opts,
	}
}

// CurrentBackendIndex returns the index of the backend currently in use, or 0
// if no request has been made yet.
func (r *RoundRobinRunner) CurrentBackendIndex() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.backend == nil {
		return 0
	}
	return r.backend.Index
}

// backendKey identifies one backend entry for the failed set. Duplicate IDs
// are allowed in the pool, so base_url disambiguates entries.
func backendKey(m BackendModel) string {
	return m.ID + "\x00" + m.BaseURL
}

// pickBackend returns the client's current backend for a request with the
// given image requirement. The first request (or any request after the sticky
// backend was dropped, failed, or does not qualify) picks a random candidate.
func (r *RoundRobinRunner) pickBackend(needsImages bool) (BackendModel, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	qualifying := r.pool.candidates(needsImages)
	if len(qualifying) == 0 {
		return BackendModel{}, false
	}
	// Stick with the current backend as long as it still qualifies: it must
	// still be served by the pool (a refresh may have dropped it) and must
	// accept the request's content (a text-only backend cannot take images).
	if r.backend != nil {
		for _, m := range qualifying {
			if m.ID == r.backend.ID && m.BaseURL == r.backend.BaseURL {
				r.backend = &m
				return m, true
			}
		}
		r.backend = nil
	}
	// Random initial/failover pick, skipping known-failed backends. When every
	// candidate has failed, drop the exclusions and try them all again.
	candidates := qualifying
	if len(r.failed) > 0 {
		candidates = nil
		for _, m := range qualifying {
			if _, bad := r.failed[backendKey(m)]; !bad {
				candidates = append(candidates, m)
			}
		}
		if len(candidates) == 0 {
			r.failed = nil
			candidates = qualifying
		}
	}
	m := candidates[rand.IntN(len(candidates))]
	r.backend = &m
	return m, true
}

// requestNeedsImages reports whether the request carries image content, which
// only an image-capable backend can serve.
func requestNeedsImages(req *llm.Request) bool {
	if req == nil {
		return false
	}
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			if part.Type == llm.PartImage {
				return true
			}
		}
	}
	return false
}

// markFailed records a backend error so the next request re-picks.
func (r *RoundRobinRunner) markFailed(m BackendModel) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed == nil {
		r.failed = map[string]struct{}{}
	}
	r.failed[backendKey(m)] = struct{}{}
	if r.backend != nil && r.backend.ID == m.ID && r.backend.BaseURL == m.BaseURL {
		r.backend = nil
	}
}

// Stream streams through a client configured with the current backend's
// base_url and api_key. A failed request is marked so the next request moves
// to a different backend; caller-side cancellations do not count as backend
// failure.
func (r *RoundRobinRunner) Stream(ctx context.Context, req *llm.Request, h llm.Handlers) error {
	if r.pool == nil {
		return fmt.Errorf("backend runner has no backend pool")
	}
	needsImages := requestNeedsImages(req)
	backend, ok := r.pickBackend(needsImages)
	if !ok {
		if needsImages {
			return fmt.Errorf("no image-capable backend in model pool")
		}
		return fmt.Errorf("model pool empty")
	}
	slog.Info("backend picked", "index", backend.Index, "id", backend.ID)
	req2 := *req
	req2.Model = backend.ID
	client := llm.New(backend.BaseURL, backend.APIKey, r.opts...)
	err := client.Stream(ctx, &req2, h)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		r.markFailed(backend)
	}
	return err
}

// boolPtr returns a pointer to b. Used for the *bool provider fields.
func boolPtr(b bool) *bool {
	return &b
}
