package discover

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/httpproxy"
)

// Model is the catwalk-free representation of a discovered model. The
// discover package intentionally defines its own model type rather than
// reusing config.ModelInfo because config imports discover (so discover
// cannot import config without creating an import cycle). config
// converts between the two at the call boundary.
type Model struct {
	// ID is the model identifier returned by the provider's /models endpoint.
	ID string `json:"id"`
	// Name is a human-readable label; defaults to ID when empty.
	Name string `json:"name,omitempty"`

	// ContextWindow is the total token window (prompt + completion).
	ContextWindow int64 `json:"context_window,omitempty"`
	// DefaultMaxTokens caps a single response when not set by the user.
	DefaultMaxTokens int64 `json:"default_max_tokens,omitempty"`
	// MaxOutputTokens is the hard ceiling on a single response's length
	// for this model, as enforced by the provider.
	MaxOutputTokens int64 `json:"max_output_tokens,omitempty"`
	// DefaultReasoningEffort is the provider's default reasoning level.
	DefaultReasoningEffort string `json:"default_reasoning_effort,omitempty"`
	// ReasoningLevels enumerates the reasoning levels the model accepts.
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`

	// SupportsImages indicates the model accepts image inputs.
	SupportsImages bool `json:"supports_images,omitempty"`
	// CanReason indicates the model supports a reasoning/thinking mode.
	CanReason bool `json:"can_reason,omitempty"`

	// CostPer1MIn / CostPer1MOut are used for usage cost estimation.
	CostPer1MIn  float64 `json:"cost_per_1m_in,omitempty"`
	CostPer1MOut float64 `json:"cost_per_1m_out,omitempty"`
}

// httpClient is shared across all discovery and enrichment calls. It
// has a reasonable timeout so individual requests cannot block forever
// even if the caller forgets to set a context deadline.
var httpClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = httpproxy.ProxyFunc()
	return &http.Client{Timeout: 10 * time.Second, Transport: t}
}()

// stripV1Suffix removes a trailing /v1 from a base URL. Enricher
// endpoints (e.g. Ollama's /api/show, LM Studio's /api/v1/models) are
// served at the server root, not under the OpenAI-compatible /v1
// prefix. Since provider configs typically include /v1 in the base URL
// for chat completions, enrichers must strip it before constructing
// their own request paths.
func stripV1Suffix(baseURL string) string {
	return strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
}

// deriveLocalDefaultMaxTokens fills default_max_tokens from the discovered
// context window for locally served models when neither the user nor the
// stack's API provided one. Local serving stacks (Ollama, LM Studio,
// llama.cpp) apply their own tiny server-side default (frequently 2048) when
// a request omits max_tokens, truncating generation mid-reasoning — or, for
// reasoning models, burning the whole budget on thinking and ending the turn
// with no output. Deriving 30% of the window keeps the value
// parameter-driven (the window comes from the stack's own API) and preserves
// the 70% input / 30% output split enforced by the agent's pre-send guard.
func deriveLocalDefaultMaxTokens(models []Model) {
	for i := range models {
		if models[i].DefaultMaxTokens == 0 && models[i].ContextWindow > 0 {
			models[i].DefaultMaxTokens = int64(float64(models[i].ContextWindow) * 0.30)
		}
	}
}

// doRequest builds and executes an authenticated HTTP request using the
// shared client. It resolves variable references in the base URL, API
// key, and extra headers via the provided Resolver. The path is joined
// to the base URL with proper slash handling.
func doRequest(ctx context.Context, method, baseURL, path, apiKey string, extraHeaders map[string]string, resolver Resolver, body any) (*http.Response, error) {
	resolvedBase, _ := resolver.ResolveValue(baseURL)
	resolvedKey, _ := resolver.ResolveValue(apiKey)

	url := strings.TrimRight(resolvedBase, "/") + "/" + strings.TrimLeft(path, "/")

	var reqBody *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshaling request body: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}

	var req *http.Request
	var err error
	if reqBody != nil {
		req, err = http.NewRequestWithContext(ctx, method, url, reqBody)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, url, nil)
	}
	if err != nil {
		return nil, err
	}

	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if resolvedKey != "" {
		req.Header.Set("Authorization", "Bearer "+resolvedKey)
	}
	for k, v := range extraHeaders {
		resolved, err := resolver.ResolveValue(v)
		if err != nil || resolved == "" {
			continue
		}
		req.Header.Set(k, resolved)
	}

	return httpClient.Do(req)
}

// Config holds the provider configuration needed for model discovery.
type Config struct {
	ID           string
	BaseURL      string
	APIKey       string
	ExtraHeaders map[string]string
	// ExistingModelIDs holds the model IDs already configured by the
	// user. IDs present in this list are skipped during discovery so
	// user-specified models take precedence.
	ExistingModelIDs []string
}

// Resolver resolves variable references (e.g. $ENV_VAR) in config values.
type Resolver interface {
	ResolveValue(val string) (string, error)
}

type modelsResponse struct {
	Data []struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	} `json:"data"`
}

// DiscoverModels fetches available models from the provider's /models endpoint.
// It uses the provided context for cancellation and timeout; callers should set
// a deadline (e.g. context.WithTimeout) to avoid blocking indefinitely.
// Models whose IDs already appear in cfg.ExistingModelIDs are skipped —
// user-specified models take precedence.
func DiscoverModels(ctx context.Context, cfg Config, resolver Resolver) ([]Model, error) {
	resp, err := doRequest(ctx, http.MethodGet, cfg.BaseURL, "/models", cfg.APIKey, cfg.ExtraHeaders, resolver, nil)
	if err != nil {
		return nil, fmt.Errorf("discover models for provider %s: %w", cfg.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discover models for provider %s: %s", cfg.ID, resp.Status)
	}

	var modelsResp modelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&modelsResp); err != nil {
		return nil, fmt.Errorf("discover models for provider %s: %w", cfg.ID, err)
	}

	// Build set of existing model IDs to skip.
	existing := make(map[string]struct{}, len(cfg.ExistingModelIDs))
	for _, id := range cfg.ExistingModelIDs {
		existing[id] = struct{}{}
	}

	// Append discovered models not already configured.
	var result []Model
	for _, e := range modelsResp.Data {
		if _, ok := existing[e.ID]; ok {
			continue
		}
		result = append(result, Model{
			ID:   e.ID,
			Name: e.ID,
		})
	}

	return result, nil
}
