package llmagent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
)

// ToolInfo represents tool metadata, matching the fantasy pattern.
type ToolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	Required    []string       `json:"required"`
	// Schema, when set, is the tool's complete JSON Schema as supplied by its
	// source (today only MCP servers fill it in). It travels to the wire
	// unchanged, because rebuilding a schema from Parameters alone silently
	// drops every sibling keyword: "$defs" (leaving "$ref" dangling),
	// root-level "allOf"/"anyOf", "additionalProperties".
	Schema   map[string]any `json:"schema,omitempty"`
	Parallel bool           `json:"parallel"` // Whether this tool can run in parallel with other tools
}

// ToolCall represents a tool invocation, matching the fantasy pattern.
type ToolCall struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Input string `json:"input"`
}

// ToolResponse represents the response from a tool execution.
type ToolResponse struct {
	Type       string `json:"type"`
	Content    string `json:"content"`
	// Data contains binary data for image/media responses (e.g., image bytes, audio data).
	Data []byte `json:"data,omitempty"`
	// MediaType specifies the MIME type of the media (e.g., "image/png", "audio/wav").
	MediaType string `json:"media_type,omitempty"`
	Metadata   string `json:"metadata,omitempty"`
	IsError    bool   `json:"is_error"`
	StopTurn   bool   `json:"stop_turn,omitempty"`
}

// NewTextResponse creates a text response.
func NewTextResponse(content string) ToolResponse {
	return ToolResponse{
		Type:    "text",
		Content: content,
	}
}

// NewTextErrorResponse creates an error response.
func NewTextErrorResponse(content string) ToolResponse {
	return ToolResponse{
		Type:    "text",
		Content: content,
		IsError: true,
	}
}

// NewImageResponse creates an image response with binary data.
func NewImageResponse(data []byte, mediaType string) ToolResponse {
	return ToolResponse{
		Type:      "image",
		Data:      data,
		MediaType: mediaType,
	}
}

// NewMediaResponse creates a media response with binary data (e.g., audio, video).
func NewMediaResponse(data []byte, mediaType string) ToolResponse {
	return ToolResponse{
		Type:      "media",
		Data:      data,
		MediaType: mediaType,
	}
}

// WithResponseMetadata adds metadata to a response.
func WithResponseMetadata(response ToolResponse, metadata any) ToolResponse {
	if metadata != nil {
		metadataBytes, err := json.Marshal(metadata)
		if err != nil {
			return response
		}
		response.Metadata = string(metadataBytes)
	}
	return response
}

// AgentTool represents a tool that can be called by a language model. This
// matches the fantasy.AgentTool interface so existing tool implementations (and
// the agent loop) only needed an import-path swap.
type AgentTool interface {
	Info() ToolInfo
	Run(ctx context.Context, params ToolCall) (ToolResponse, error)
	ProviderOptions() ProviderOptions
	SetProviderOptions(opts ProviderOptions)
}

// NewAgentTool creates a typed tool from a function with automatic schema
// generation. This is the recommended way to create tools.
func NewAgentTool[TInput any](
	name string,
	description string,
	fn func(ctx context.Context, input TInput, call ToolCall) (ToolResponse, error),
) AgentTool {
	var input TInput
	schema := Generate(reflect.TypeOf(input))
	if schema.Required == nil {
		// Initialise here (not lazily in Info) so the shared wrapper is never
		// mutated after construction; tools are used concurrently.
		schema.Required = []string{}
	}

	return &funcToolWrapper[TInput]{
		name:        name,
		description: description,
		fn:          fn,
		schema:      schema,
		parallel:    false, // Default to sequential execution
	}
}

// NewParallelAgentTool creates a typed tool from a function with automatic
// schema generation. This also marks a tool as safe to run in parallel with
// other tools.
func NewParallelAgentTool[TInput any](
	name string,
	description string,
	fn func(ctx context.Context, input TInput, call ToolCall) (ToolResponse, error),
) AgentTool {
	tool := NewAgentTool(name, description, fn)
	// Try to use the SetParallel method if available
	if setter, ok := tool.(interface{ SetParallel(bool) }); ok {
		setter.SetParallel(true)
	}
	return tool
}

// funcToolWrapper wraps a function to implement the AgentTool interface.
type funcToolWrapper[TInput any] struct {
	name            string
	description     string
	fn              func(ctx context.Context, input TInput, call ToolCall) (ToolResponse, error)
	schema          Schema
	providerOptions ProviderOptions
	parallel        bool
}

func (w *funcToolWrapper[TInput]) SetProviderOptions(opts ProviderOptions) {
	w.providerOptions = opts
}

func (w *funcToolWrapper[TInput]) ProviderOptions() ProviderOptions {
	return w.providerOptions
}

func (w *funcToolWrapper[TInput]) SetParallel(parallel bool) {
	w.parallel = parallel
}

func (w *funcToolWrapper[TInput]) Info() ToolInfo {
	return ToolInfo{
		Name:        w.name,
		Description: w.description,
		Parameters:  ToParameters(w.schema),
		Required:    w.schema.Required,
		Parallel:    w.parallel,
	}
}

func (w *funcToolWrapper[TInput]) Run(ctx context.Context, params ToolCall) (ToolResponse, error) {
	var input TInput
	if err := json.Unmarshal([]byte(params.Input), &input); err != nil {
		return NewTextErrorResponse(fmt.Sprintf("invalid parameters: %s", err)), nil
	}

	return w.fn(ctx, input, params)
}
