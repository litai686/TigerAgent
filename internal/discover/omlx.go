package discover

import (
	"context"
	"encoding/json"
	"net/http"
)

func init() {
	RegisterEnricher("omlx", &omlxEnricher{})
}

type omlxModelsStatusResponse struct {
	Models []omlxModelStatus `json:"models"`
}

type omlxModelStatus struct {
	ID               string `json:"id"`
	MaxContextWindow *int64 `json:"max_context_window"`
	MaxTokens        *int64 `json:"max_tokens"`
}

type omlxEnricher struct{}

func (e *omlxEnricher) EnrichModels(ctx context.Context, cfg Config, resolver Resolver, models []Model) ([]Model, error) {
	resp, err := doRequest(ctx, http.MethodGet, cfg.BaseURL, "/models/status", cfg.APIKey, cfg.ExtraHeaders, resolver, nil)
	if err != nil {
		return models, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return models, nil
	}

	var statusResp omlxModelsStatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&statusResp); err != nil {
		return models, nil
	}

	metaByID := make(map[string]omlxModelStatus, len(statusResp.Models))
	for _, m := range statusResp.Models {
		metaByID[m.ID] = m
	}

	for i := range models {
		meta, ok := metaByID[models[i].ID]
		if !ok {
			continue
		}
		if models[i].ContextWindow == 0 && meta.MaxContextWindow != nil {
			models[i].ContextWindow = *meta.MaxContextWindow
		}
		if models[i].DefaultMaxTokens == 0 && meta.MaxTokens != nil {
			models[i].DefaultMaxTokens = *meta.MaxTokens
		}
		if models[i].MaxOutputTokens == 0 && meta.MaxTokens != nil {
			models[i].MaxOutputTokens = *meta.MaxTokens
		}
	}

	return models, nil
}
