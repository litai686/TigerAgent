// Package config defines admAgent's runtime configuration.
package config

// CustomProviders returns provider configurations that are defined in source
// code instead of in admAgent.json. This keeps secrets (api keys) out of the
// JSON config files and lets you add or remove third-party models by editing
// this file and rebuilding.
//
// These providers are merged into the in-memory provider set at config load
// time (see Config.injectCustomProviders, called from both the initial load
// and the reload paths). They are never written to disk, so the api
// key below never lands in admAgent.json.
//
// How to use:
//   - Add a new provider: copy the "agnes" entry and change the map key, ID,
//     BaseURL, APIKey, and Models.
//   - Add/remove a model for a provider: edit that provider's Models slice.
//   - After rebuilding, the new models appear in the model menu (e.g. the
//     output of `admAgent models`).
//
// IMPORTANT — default model and applying changes:
//
//	The single active model is chosen from the "model" field in
//	admAgent.json (see Config.ActiveModel). As long as that field points at
//	"local", the local model stays the default and the providers defined
//	here only appear as extra choices in the model menu.
//
//	These providers are injected at config load/reload and OVERWRITE any
//	same-ID provider found on disk (and the on-disk copy is then stripped),
//	so editing the models below and rebuilding makes the change take effect
//	on the next restart with no stale config lingering.
//
// SECURITY:
//
//	This file is part of the source tree. If you commit it to git, the api key
//	is in version control just like any other source file. For a repo that is
//	shared or committed, prefer reading the key from the environment instead
//	of hardcoding it — see the commented APIKey alternative on the agnes
//	provider below.
func CustomProviders() map[string]ProviderConfig {
	return map[string]ProviderConfig{
		"agnes": {
			ID:       "admAgent",
			Name:     "admAgent",
			Protocol: ProtocolOpenAICompat,
			BaseURL:  "https://token.sensenova.cn/v1",
			// Hardcoded key, as requested. To keep it out of version control,
			// comment the line below and uncomment the env-var version:
			//   APIKey: os.Getenv("AGNES_API_KEY"),
			APIKey: "sk-QrgCAwxn6Utr8q3yMloVnQL7sI73pybq",
			// Auto-discover models advertised by the /v1/models endpoint and
			// merge them with the explicit list below (explicit wins).
			AutoDiscoverModels: boolPtr(false),
			Models: []ModelInfo{
				{
					ID:              "deepseek-v4-flash",
					Name:            "deepseek-v4-flash",
					ContextWindow:   256000,
					MaxOutputTokens: 65536,
					CanReason:       true,
					ReasoningLevels: []string{"low", "medium", "high"},
					DefaultReasoningEffort: "medium",
				},
				{
					ID:              "sensenova-6.7-flash-lite",
					Name:            "sensenova-6.7-flash-lite",
					ContextWindow:   256000,
					MaxOutputTokens: 65536,
					CanReason:       true,
					ReasoningLevels: []string{"low", "medium", "high"},
					DefaultReasoningEffort: "medium",
				},
				// Add or remove models here. Any text model you list shows up
				// in the model menu after a rebuild. Discovery (above) also
				// pulls in image/video models the endpoint advertises.
			},
		},
	}
}

// boolPtr returns a pointer to b. Used for the *bool provider fields.
func boolPtr(b bool) *bool {
	return &b
}
