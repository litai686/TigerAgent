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

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type PartType string

const (
	PartText  PartType = "text"
	PartImage PartType = "image"
)

type ContentPart struct {
	Type PartType `json:"type"`

	Text string `json:"text,omitempty"`

	ImageURL string `json:"image_url,omitempty"`
}

type Message struct {
	Role    Role          `json:"role"`
	Content []ContentPart `json:"content,omitempty"`
	RawText string        `json:"-"`

	Reasoning string `json:"reasoning_content,omitempty"`

	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type FinishReason string

const (
	FinishReasonStop      FinishReason = "stop"
	FinishReasonLength    FinishReason = "length"
	FinishReasonToolCalls FinishReason = "tool_calls"
	FinishReasonUnknown   FinishReason = "unknown"
)

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	CachedTokens     int `json:"cached_tokens"`
}

type ReasoningContent struct {
	Text      string `json:"text"`
	Signature string `json:"signature,omitempty"`
	ToolID    string `json:"tool_id,omitempty"`
}

type ToolCallContent struct {
	ToolCallID string          `json:"tool_call_id"`
	ToolName   string          `json:"tool_name"`
	Input      json.RawMessage `json:"input"`
}

type Warning struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type StepResult struct {
	Content      []ContentPart `json:"content,omitempty"`
	FinishReason FinishReason  `json:"finish_reason"`
	Usage        Usage         `json:"usage"`
	Warnings     []Warning     `json:"warnings,omitempty"`
}

type Thinking struct {
	Type string `json:"type"`
}

type ResponseFormat struct {
	Type string `json:"type"`

	JSONSchema *JSONSchemaFormat `json:"json_schema,omitempty"`
}

type JSONSchemaFormat struct {
	Name   string `json:"name"`
	Schema any    `json:"schema"`
	Strict bool   `json:"strict,omitempty"`
}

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

	Headers map[string]string `json:"-"`
}

type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type Handlers struct {
	ReasoningStart func(id string, r ReasoningContent) error
	ReasoningDelta func(id string, text string) error
	ReasoningEnd   func(id string, r ReasoningContent) error
	TextDelta      func(id string, text string) error
	ToolInputStart func(id string, toolName string) error
	ToolCall       func(tc ToolCallContent) error
	StepFinish     func(s StepResult) error
	Retry          func(err *Error, delaySeconds float64)
}

type Error struct {
	StatusCode int    `json:"status_code,omitempty"`
	Title      string `json:"title,omitempty"`
	Message    string `json:"message"`
	Retryable  bool   `json:"-"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return e.Title
	}
	return e.Message
}

type ModelRunner interface {
	Stream(ctx context.Context, req *Request, h Handlers) error
}
