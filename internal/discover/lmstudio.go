package discover

import (
	"context"
	"encoding/json"
	"net/http"
)

func init() {
	RegisterEnricher("lmstudio", &lmstudioEnricher{})
}

type lmstudioModelsResponse struct {
	Models []lmstudioModelEntry `json:"models"`
}

type lmstudioModelEntry struct {
	Key              string             `json:"key"`
	DisplayName      string             `json:"display_name"`
	MaxContextLength int64              `json:"max_context_length"`
	LoadedInstances  []lmstudioInstance `json:"loaded_instances"`
}

type lmstudioInstance struct {
	Config lmstudioInstanceConfig `json:"config"`
}

type lmstudioInstanceConfig struct {
	ContextLength int64 `json:"context_length"`
}

type lmstudioEnricher struct{}

func (e *lmstudioEnricher) EnrichModels(ctx context.Context, cfg Config, resolver Resolver, models []Model) ([]Model, error) {
	resp, err := doRequest(ctx, http.MethodGet, stripV1Suffix(cfg.BaseURL), "/api/v1/models", cfg.APIKey, cfg.ExtraHeaders, resolver, nil)
	if err != nil {
		return models, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return models, nil
	}

	var modelsResp lmstudioModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&modelsResp); err != nil {
		return models, nil
	}

	metaByKey := make(map[string]lmstudioModelEntry, len(modelsResp.Models))
	for _, m := range modelsResp.Models {
		metaByKey[m.Key] = m
	}

	for i := range models {
		meta, ok := metaByKey[models[i].ID]
		if !ok {
			continue
		}

		if models[i].ContextWindow == 0 {
			if len(meta.LoadedInstances) > 0 && meta.LoadedInstances[0].Config.ContextLength > 0 {
				models[i].ContextWindow = meta.LoadedInstances[0].Config.ContextLength
			} else if meta.MaxContextLength > 0 {
				models[i].ContextWindow = meta.MaxContextLength
			}
		}

		if models[i].Name == models[i].ID && meta.DisplayName != "" {
			models[i].Name = meta.DisplayName
		}
	}
	deriveLocalDefaultMaxTokens(models)

	return models, nil
}
