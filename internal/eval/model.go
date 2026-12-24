package eval

import (
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

var ErrNoCloudModel = errors.New("no cloud model configured (the suite never evaluates local models)")

type ModelRef struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (m ModelRef) String() string { return m.Provider + "/" + m.Model }

func (m ModelRef) Key() string {
	replacer := strings.NewReplacer("/", "-", "\\", "-", ":", "-", " ", "-")
	return replacer.Replace(m.Provider + "-" + m.Model)
}

func ResolveCloudModel(cfg *config.Config) (ModelRef, error) {
	if cfg == nil {
		return ModelRef{}, ErrNoCloudModel
	}
	if ref, ok := cloudModel(cfg, cfg.ActiveModel.Provider, cfg.ActiveModel.Model); ok {
		return ref, nil
	}

	providers := cfg.EnabledProviders()
	slices.SortFunc(providers, func(a, b config.ProviderConfig) int {
		return strings.Compare(a.ID, b.ID)
	})
	for _, provider := range providers {
		if isLocalProvider(provider) || len(provider.Models) == 0 {
			continue
		}
		if !hasCredentials(provider) {
			continue
		}
		return ModelRef{Provider: provider.ID, Model: provider.Models[0].ID}, nil
	}
	return ModelRef{}, ErrNoCloudModel
}

func hasCredentials(provider config.ProviderConfig) bool {
	if strings.TrimSpace(provider.APIKey) != "" {
		return true
	}
	switch provider.Protocol {
	case config.ProtocolBedrock:
		if os.Getenv("AWS_BEARER_TOKEN_BEDROCK") != "" {
			return true
		}
		return os.Getenv("AWS_ACCESS_KEY_ID") != "" && os.Getenv("AWS_SECRET_ACCESS_KEY") != ""
	}
	return false
}

func cloudModel(cfg *config.Config, providerID, modelID string) (ModelRef, bool) {
	if providerID == "" || modelID == "" {
		return ModelRef{}, false
	}
	provider, ok := cfg.Providers.Get(providerID)
	if !ok || isLocalProvider(provider) || !hasCredentials(provider) {
		return ModelRef{}, false
	}
	for _, model := range provider.Models {
		if model.ID == modelID {
			return ModelRef{Provider: providerID, Model: modelID}, true
		}
	}
	return ModelRef{}, false
}

func isLocalProvider(provider config.ProviderConfig) bool {
	if strings.EqualFold(provider.ID, "local") {
		return true
	}
	endpoint, err := url.Parse(provider.BaseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(endpoint.Hostname())
	switch host {
	case "localhost", "127.0.0.1", "0.0.0.0", "::1", "host.docker.internal":
		return true
	}
	return strings.HasSuffix(host, ".local")
}
