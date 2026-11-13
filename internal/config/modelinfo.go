package config

import "encoding/json"

// ModelInfo describes a single model's capabilities and pricing. It is the
// config-driven replacement for the previous catwalk.Model metadata: instead
// of being fetched from an embedded/remote vendor catalog, every field is
// supplied by the user in tigerAgent.json (or discovered at runtime). Only the
// fields tigerAgent actually consumes are represented here.
//
// Phase 0: this type is introduced but not yet wired in. Later phases migrate
// ProviderConfig.Models and the agent's Model.CatwalkCfg over to ModelInfo.
type ModelInfo struct {
	// ID is the model identifier sent to the provider API. Required.
	ID string `json:"id"`
	// Name is a human-readable label for UI display.
	Name string `json:"name,omitempty"`

	// ContextWindow is the total token window (prompt + completion). The
	// config key is ctx_size; the older context_window is still accepted.
	ContextWindow int64 `json:"ctx_size,omitempty"`
	// DefaultMaxTokens is the model's output-token budget (config key
	// output_tokens; the older default_max_tokens is still accepted). Zero
	// means "derive it": the room left in the window once the compaction
	// threshold (options.max_summarize_tokens) is respected. The value is
	// informational — requests never carry max_tokens, so it cannot bound what
	// the provider generates (it is surfaced in the step log).
	DefaultMaxTokens int64 `json:"output_tokens,omitempty"`
	// MaxOutputTokens is the hard ceiling on a single response's length for
	// this model, as enforced by the provider. It is metadata, not a user
	// setting: requests never derive max_tokens from it, DefaultMaxTokens is
	// only clamped to it so a misconfigured value is not rejected by the API;
	// when both are unset the parameter is omitted and the provider's own
	// default applies. Both provider_max_output_tokens and the older
	// max_output_tokens are accepted.
	MaxOutputTokens int64 `json:"provider_max_output_tokens,omitempty"`
	// DefaultReasoningEffort is the provider's default reasoning level
	// (e.g. "low"/"medium"/"high" for OpenAI reasoning models).
	DefaultReasoningEffort string `json:"default_reasoning_effort,omitempty"`
	// ReasoningLevels enumerates the reasoning levels the model accepts.
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`

	// SupportsImages indicates the model accepts image inputs.
	SupportsImages bool `json:"supports_images,omitempty"`
	// CanReason indicates the model supports a reasoning/thinking mode.
	CanReason bool `json:"can_reason,omitempty"`

	// BackendPool marks a display model backed by the remote backend pool.
	// Non-nil means requests for this model are served by the pool with one
	// sticky random backend per client (see RoundRobinRunner). Locally
	// configured models always have a nil pool and are served as configured.
	BackendPool *BackendPool `json:"-"`
	// Disabled marks a display model whose backend group is currently empty.
	// It stays visible in menus but must not be selected.
	Disabled bool `json:"-"`

	// CostPer1MIn / CostPer1MOut are used for usage cost estimation.
	CostPer1MIn  float64 `json:"cost_per_1m_in,omitempty"`
	CostPer1MOut float64 `json:"cost_per_1m_out,omitempty"`

	// CostPer1MInCached / CostPer1MOutCached are the cached-token prices
	// used for usage cost estimation when the provider reports cache
	// creation/read token counts.
	CostPer1MInCached  float64 `json:"cost_per_1m_in_cached,omitempty"`
	CostPer1MOutCached float64 `json:"cost_per_1m_out_cached,omitempty"`

	// Options carries provider-specific extensions.
	Options ModelInfoOptions `json:"options,omitempty"`

	// The three fields below are the pre-unification spellings. They exist as
	// real fields for one release so the generated JSON schema stays valid for
	// a config written by a desktop build that still dual-writes them. They are
	// never written back: they stay empty unless the input carried them.
	LegacyContextWindow    int64 `json:"context_window,omitempty" jsonschema:"description=Deprecated: use ctx_size"`
	LegacyDefaultMaxTokens int64 `json:"default_max_tokens,omitempty" jsonschema:"description=Deprecated: use output_tokens"`
	LegacyMaxOutputTokens  int64 `json:"max_output_tokens,omitempty" jsonschema:"description=Deprecated: use provider_max_output_tokens"`
}

// UnmarshalJSON accepts the current keys (ctx_size, output_tokens,
// provider_max_output_tokens) and the names this struct used before the
// vocabulary was unified (context_window, default_max_tokens,
// max_output_tokens), so an existing tigerAgent.json keeps working unchanged.
// A unified key wins only when it is non-zero: an explicit `"ctx_size": 0`
// (or a legacy-only file) falls back to the deprecated spelling rather than
// dropping a value the file does carry.
func (m *ModelInfo) UnmarshalJSON(data []byte) error {
	type plain ModelInfo
	if err := json.Unmarshal(data, (*plain)(m)); err != nil {
		return err
	}
	if m.ContextWindow == 0 {
		m.ContextWindow = m.LegacyContextWindow
	}
	if m.DefaultMaxTokens == 0 {
		m.DefaultMaxTokens = m.LegacyDefaultMaxTokens
	}
	if m.MaxOutputTokens == 0 {
		m.MaxOutputTokens = m.LegacyMaxOutputTokens
	}
	return nil
}

// ModelInfoOptions holds provider-specific model options.
type ModelInfoOptions struct {
	// ProviderOptions is merged into the request/provider options.
	ProviderOptions map[string]any `json:"provider_options,omitempty"`

	// The following optional scalars override the per-request sampling
	// parameters when the user has not set them. They mirror the fields
	// previously carried by catwalk's ModelOptions and let a model entry
	// in tigerAgent.json pin sensible defaults (e.g. a reasoning model's
	// temperature) without a vendor catalog.
	Temperature      *float64 `json:"temperature,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	TopK             *int64   `json:"top_k,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
}
