package discover

import (
	"context"
	"encoding/json"
	"net/http"
)

func init() {
	RegisterEnricher("llamacpp", &llamacppEnricher{})
}

type llamacppModelsResponse struct {
	Data []llamacppModelEntry `json:"data"`
}

type llamacppModelEntry struct {
	ID   string       `json:"id"`
	Meta llamacppMeta `json:"meta"`
}

type llamacppMeta struct {
	NCtx      int64 `json:"n_ctx"`
	NCtxTrain int64 `json:"n_ctx_train"`
	NParams   int64 `json:"n_params"`
	Size      int64 `json:"size"`
}

type llamacppEnricher struct{}

func (e *llamacppEnricher) EnrichModels(ctx context.Context, cfg Config, resolver Resolver, models []Model) ([]Model, error) {
	resp, err := doRequest(ctx, http.MethodGet, cfg.BaseURL, "/v1/models", cfg.APIKey, cfg.ExtraHeaders, resolver, nil)
	if err != nil {
		return models, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return models, nil
	}

	var modelsResp llamacppModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&modelsResp); err != nil {
		return models, nil
	}

	metaByID := make(map[string]llamacppMeta, len(modelsResp.Data))
	for _, m := range modelsResp.Data {
		metaByID[m.ID] = m.Meta
	}

	for i := range models {
		meta, ok := metaByID[models[i].ID]
		if !ok {
			continue
		}

		if models[i].ContextWindow == 0 {
			if meta.NCtx > 0 {
				models[i].ContextWindow = meta.NCtx
			} else if meta.NCtxTrain > 0 {
				models[i].ContextWindow = meta.NCtxTrain
			}
		}
	}
	deriveLocalDefaultMaxTokens(models)

	return models, nil
}
