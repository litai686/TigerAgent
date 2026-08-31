package config

// ModelInfo describes a single model's capabilities and pricing. It is the
// config-driven replacement for the previous catwalk.Model metadata: instead
// of being fetched from an embedded/remote vendor catalog, every field is
// supplied by the user in admAgent.json (or discovered at runtime). Only the
// fields admAgent actually consumes are represented here.
//
// Phase 0: this type is introduced but not yet wired in. Later phases migrate
// ProviderConfig.Models and the agent's Model.CatwalkCfg over to ModelInfo.
type ModelInfo struct {
	// ID is the model identifier sent to the provider API. Required.
	ID string `json:"id"`
	// Name is a human-readable label for UI display.
	Name string `json:"name,omitempty"`

	// ContextWindow is the total token window (prompt + completion).
	ContextWindow int64 `json:"context_window,omitempty"`
	// DefaultMaxTokens caps a single response when the user does not set one.
	DefaultMaxTokens int64 `json:"default_max_tokens,omitempty"`
	// MaxOutputTokens is the hard ceiling on a single response's length for
	// this model, as enforced by the provider. Requests never derive
	// max_tokens in code — only default_max_tokens (when set) is sent,
	// clamped to this ceiling so a misconfigured value is not rejected by
	// the API; when both are unset the parameter is omitted and the
	// provider's own default applies.
	MaxOutputTokens int64 `json:"max_output_tokens,omitempty"`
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
}

// ModelInfoOptions holds provider-specific model options.
type ModelInfoOptions struct {
	// ProviderOptions is merged into the request/provider options.
	ProviderOptions map[string]any `json:"provider_options,omitempty"`

	// The following optional scalars override the per-request sampling
	// parameters when the user has not set them. They mirror the fields
	// previously carried by catwalk's ModelOptions and let a model entry
	// in admAgent.json pin sensible defaults (e.g. a reasoning model's
	// temperature) without a vendor catalog.
	Temperature      *float64 `json:"temperature,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	TopK             *int64   `json:"top_k,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
}
