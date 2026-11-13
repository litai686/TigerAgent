package eval

import (
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

// ErrNoCloudModel is returned when the loaded config has no cloud provider to
// evaluate against. Callers map it to the suite's "skipped" exit code instead
// of a failure: a machine without credentials must not look like a regression.
var ErrNoCloudModel = errors.New("no cloud model configured (the suite never evaluates local models)")

// ModelRef identifies the model a suite run is bound to.
type ModelRef struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (m ModelRef) String() string { return m.Provider + "/" + m.Model }

// Key is a filesystem-safe identifier for baseline and result file names.
func (m ModelRef) Key() string {
	replacer := strings.NewReplacer("/", "-", "\\", "-", ":", "-", " ", "-")
	return replacer.Replace(m.Provider + "-" + m.Model)
}

// ResolveCloudModel picks the model the suite runs against: the configured
// active model when that is a cloud provider, otherwise the first enabled
// cloud provider's first model.
//
// The fallback exists because config.defaultActiveModel intentionally prefers
// the "local" provider, so "whatever is active" would silently evaluate a
// llama-server model — the one thing this suite excludes. A run that cannot
// resolve a cloud model must be reported as skipped, never as passed.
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
		// A provider that cannot authenticate would fail every task and turn a
		// missing credential into a reported regression; the suite's contract is
		// "skipped" (exit 2) in that case.
		if !hasCredentials(provider) {
			continue
		}
		return ModelRef{Provider: provider.ID, Model: provider.Models[0].ID}, nil
	}
	return ModelRef{}, ErrNoCloudModel
}

// hasCredentials reports whether a provider looks able to authenticate. Config
// loading already drops providers with neither a key nor an endpoint; what
// remains can still be a keyless custom endpoint (usually self-hosted), which
// this suite treats as unevaluable rather than as a guaranteed failure.
func hasCredentials(provider config.ProviderConfig) bool {
	if strings.TrimSpace(provider.APIKey) != "" {
		return true
	}
	switch provider.Protocol {
	case config.ProtocolBedrock:
		// Bedrock also accepts ambient AWS credentials.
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

// isLocalProvider reports whether a provider serves models from this machine.
// The check is deliberately host-based rather than name-based so a renamed
// llama-server provider still counts as local.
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
