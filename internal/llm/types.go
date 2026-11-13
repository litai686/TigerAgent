// Package llm implements a minimal, self-contained OpenAI-compatible client
// used by tigerAgent to talk to large language models.
//
// It intentionally has NO dependency on third-party LLM SDKs (e.g. fantasy or
// catwalk). All model/provider behaviour is driven by configuration: a base
// URL, an API key (or custom auth headers) and an optional request body. This
// replaces the previous vendor-specific provider layer with a single,
// config-driven transport that speaks the OpenAI /chat/completions protocol
// (including Server-Sent-Events streaming, tool calling and reasoning).
package llm

import (
	"context"
	"encoding/json"
)

// Role identifies the author of a message in the OpenAI chat protocol.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// PartType distinguishes the kind of content carried by a ContentPart.
type PartType string

const (
	// PartText is a plain text segment.
	PartText PartType = "text"
	// PartImage is an image referenced by URL (http(s) or data: URI).
	PartImage PartType = "image"
)

// ContentPart is a single piece of a message's content. A message may carry
// several parts (e.g. text plus images for vision models).
type ContentPart struct {
	Type PartType `json:"type"`

	// Text is used when Type == PartText.
	Text string `json:"text,omitempty"`

	// ImageURL is used when Type == PartImage. It should be a fully
	// qualified http(s) URL or a data: URI.
	ImageURL string `json:"image_url,omitempty"`
}

// Message is a single chat message. For assistant messages that requested tool
// calls, ToolCalls carries the calls; for tool-result messages, ToolCallID
// ties the result back to the originating call.
type Message struct {
	Role    Role          `json:"role"`
	Content []ContentPart `json:"content,omitempty"`
	// RawText is a convenience field: when set and Content is empty it is
	// serialised as a plain string body (the common case).
	RawText string `json:"-"`

	// Reasoning carries the assistant's chain-of-thought (reasoning_content)
	// from a thinking-mode response. Thinking-mode providers require it to be
	// passed back verbatim in every subsequent request, especially when tool
	// calls are involved, otherwise they reject the request with a 400.
	Reasoning string `json:"reasoning_content,omitempty"`

	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// Tool describes a function the model may call. InputSchema must be a valid
// JSON Schema object describing the function's parameters.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// ToolCall is a single invocation the model requested. Input is the raw JSON
// arguments object for the call.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// FinishReason tells the agent why a generation step ended.
type FinishReason string

const (
	FinishReasonStop      FinishReason = "stop"
	FinishReasonLength    FinishReason = "length"
	FinishReasonToolCalls FinishReason = "tool_calls"
	FinishReasonUnknown   FinishReason = "unknown"
)

// Usage reports token accounting for a step.
type Usage struct {
	// PromptTokens is the provider's full prompt size (cached + uncached).
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	// CachedTokens is the part of PromptTokens served from the provider's
	// prompt cache. Providers that report it (DeepSeek prompt_cache_hit_tokens,
	// OpenAI prompt_tokens_details.cached_tokens) bill those tokens at the
	// cache-read rate, so it is the only way to see whether the stable request
	// prefix is actually being reused.
	CachedTokens int `json:"cached_tokens"`
}

// ReasoningContent carries a reasoning/thinking segment. Signature and ToolID
// are populated only by providers that expose them; they are ignored by the
// generic OpenAI transport.
type ReasoningContent struct {
	Text      string `json:"text"`
	Signature string `json:"signature,omitempty"`
	ToolID    string `json:"tool_id,omitempty"`
}

// ToolCallContent is emitted when a complete tool call has been assembled from
// the stream.
type ToolCallContent struct {
	ToolCallID string          `json:"tool_call_id"`
	ToolName   string          `json:"tool_name"`
	Input      json.RawMessage `json:"input"`
}

// Warning is a non-fatal notice surfaced by the provider.
type Warning struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// StepResult summarises a single completed generation step.
type StepResult struct {
	Content      []ContentPart `json:"content,omitempty"`
	FinishReason FinishReason  `json:"finish_reason"`
	Usage        Usage         `json:"usage"`
	Warnings     []Warning     `json:"warnings,omitempty"`
}

// Request is the full payload sent to /chat/completions.
type Thinking struct {
	Type string `json:"type"`
}

// ResponseFormat mirrors the OpenAI-compatible response_format field. It is
// used by the server-side decision mode to request a JSON object shaped like
// the decision result; providers that reject or ignore it fall back to the
// prompt-only contract (see Client.Stream).
type ResponseFormat struct {
	Type string `json:"type"` // "json_schema" | "json_object"

	// JSONSchema carries the schema wrapper for type=json_schema. The provider
	// specific envelope (name/schema/strict) lives here so callers only supply
	// the raw JSON schema.
	JSONSchema *JSONSchemaFormat `json:"json_schema,omitempty"`
}

// JSONSchemaFormat is the json_schema envelope of the OpenAI-compatible API.
type JSONSchemaFormat struct {
	Name   string `json:"name"`
	Schema any    `json:"schema"`
	Strict bool   `json:"strict,omitempty"`
}

// JSONSchemaResponseFormat builds a json_schema response format for schema.
func JSONSchemaResponseFormat(name string, schema any) *ResponseFormat {
	return &ResponseFormat{
		Type:       "json_schema",
		JSONSchema: &JSONSchemaFormat{Name: name, Schema: schema},
	}
}

type Request struct {
	Model            string          `json:"model"`
	Messages         []Message       `json:"messages"`
	Tools            []Tool          `json:"tools,omitempty"`
	Temperature      *float64        `json:"temperature,omitempty"`
	TopP             *float64        `json:"top_p,omitempty"`
	TopK             *int64          `json:"top_k,omitempty"`
	MaxTokens        *int64          `json:"max_tokens,omitempty"`
	FrequencyPenalty *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64        `json:"presence_penalty,omitempty"`
	Stop             []string        `json:"stop,omitempty"`
	ReasoningEffort  string          `json:"reasoning_effort,omitempty"`
	Thinking         *Thinking       `json:"thinking,omitempty"`
	ResponseFormat   *ResponseFormat `json:"response_format,omitempty"`
	Stream           bool            `json:"stream"`
	StreamOptions    *StreamOptions  `json:"stream_options,omitempty"`

	// Headers are per-request HTTP headers merged on top of the client's
	// static headers. They are NOT serialised into the JSON body. Providers
	// that need per-conversation routing keys (e.g. opencode Console Go
	// requires x-opencode-session) use this to inject the value.
	Headers map[string]string `json:"-"`
}

// StreamOptions controls usage reporting on the final streamed chunk.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// Handlers receive streaming events as they arrive. Every field is optional;
// the client only invokes non-nil handlers. Returning a non-nil error from a
// handler aborts the stream and is propagated out of Stream.
type Handlers struct {
	// ReasoningStart fires when a reasoning segment begins (best-effort;
	// many providers only stream deltas).
	ReasoningStart func(id string, r ReasoningContent) error
	// ReasoningDelta fires for each incremental reasoning token.
	ReasoningDelta func(id string, text string) error
	// ReasoningEnd fires when a reasoning segment completes.
	ReasoningEnd func(id string, r ReasoningContent) error
	// TextDelta fires for each incremental response token.
	TextDelta func(id string, text string) error
	// ToolInputStart fires when the model names a tool it wants to call.
	ToolInputStart func(id string, toolName string) error
	// ToolCall fires once a tool call's arguments are fully assembled.
	ToolCall func(tc ToolCallContent) error
	// StepFinish fires exactly once when the step ends (stop/length/tool_calls).
	StepFinish func(s StepResult) error
	// Retry fires before a failed request is retried.
	Retry func(err *Error, delaySeconds float64)
}

// Error is a provider-level error carrying an optional HTTP status code so
// callers can decide whether to retry.
type Error struct {
	StatusCode int    `json:"status_code,omitempty"`
	Title      string `json:"title,omitempty"`
	Message    string `json:"message"`
	// Retryable indicates the client thinks a retry is worthwhile.
	Retryable bool `json:"-"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return e.Title
	}
	return e.Message
}

// ModelRunner is the minimal streaming contract the agent loop requires from a
// model transport. The concrete *Client satisfies it; tests may supply fakes
// or adapters (e.g. a wrapper around a fantasy.LanguageModel) so the same
// config-driven agentic loop drives both production and test models without a
// live HTTP transport.
type ModelRunner interface {
	Stream(ctx context.Context, req *Request, h Handlers) error
}
