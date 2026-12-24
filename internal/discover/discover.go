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

type Model struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`

	ContextWindow          int64    `json:"context_window,omitempty"`
	DefaultMaxTokens       int64    `json:"default_max_tokens,omitempty"`
	MaxOutputTokens        int64    `json:"max_output_tokens,omitempty"`
	DefaultReasoningEffort string   `json:"default_reasoning_effort,omitempty"`
	ReasoningLevels        []string `json:"reasoning_levels,omitempty"`

	SupportsImages bool `json:"supports_images,omitempty"`
	CanReason      bool `json:"can_reason,omitempty"`

	CostPer1MIn  float64 `json:"cost_per_1m_in,omitempty"`
	CostPer1MOut float64 `json:"cost_per_1m_out,omitempty"`
}

var httpClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = httpproxy.ProxyFunc()
	return &http.Client{Timeout: 10 * time.Second, Transport: t}
}()

func stripV1Suffix(baseURL string) string {
	return strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
}

func deriveLocalDefaultMaxTokens(models []Model) {
	for i := range models {
		if models[i].DefaultMaxTokens == 0 && models[i].ContextWindow > 0 {
			models[i].DefaultMaxTokens = int64(float64(models[i].ContextWindow) * 0.30)
		}
	}
}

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

type Config struct {
	ID               string
	BaseURL          string
	APIKey           string
	ExtraHeaders     map[string]string
	ExistingModelIDs []string
}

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

	existing := make(map[string]struct{}, len(cfg.ExistingModelIDs))
	for _, id := range cfg.ExistingModelIDs {
		existing[id] = struct{}{}
	}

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
