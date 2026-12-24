// Package llmagent is a self-contained, dependency-free mirror of the subset
// of the external "charm.land/fantasy" module that tigerAgent actually uses.
//
// It exists so tigerAgent can talk directly to its own OpenAI-compatible
// transport (internal/llm) without pulling in the multi-provider fantasy
// framework. The type and method names intentionally match fantasy's public
// API so the surrounding call sites only needed an import-path swap.
//
// Everything here depends only on the standard library (plus reflect for the
// tool-schema generator in schema.go); there are no vendor SDK imports.
package llmagent

// ProviderOptions carries provider-specific options. In the original fantasy
// module this was a map of provider-name -> typed option structs; since tigerAgent
// now speaks OpenAI only, it is just an open map. It is kept as a named type so
// the AgentTool interface and tool metadata fields read naturally.
type ProviderOptions = map[string]any

// ProviderMetadata carries provider-specific response metadata, keyed by
// provider id. With a single OpenAI-compatible transport there is no structured
// provider metadata, so this is an open map (mirroring fantasy's
// map[string]ProviderMetadataData alias shape) for API parity.
type ProviderMetadata = map[string]any

// FinishReason represents why a language model finished generating a response.
type FinishReason string

const (
	FinishReasonStop          FinishReason = "stop"
	FinishReasonLength        FinishReason = "length"
	FinishReasonContentFilter FinishReason = "content-filter"
	FinishReasonToolCalls     FinishReason = "tool-calls"
	FinishReasonError         FinishReason = "error"
	FinishReasonOther         FinishReason = "other"
	FinishReasonUnknown       FinishReason = "unknown"
)

type MessageRole string

const (
	MessageRoleSystem    MessageRole = "system"
	MessageRoleUser      MessageRole = "user"
	MessageRoleAssistant MessageRole = "assistant"
	MessageRoleTool      MessageRole = "tool"
)

type ContentType string

const (
	ContentTypeText       ContentType = "text"
	ContentTypeReasoning  ContentType = "reasoning"
	ContentTypeFile       ContentType = "file"
	ContentTypeSource     ContentType = "source"
	ContentTypeToolCall   ContentType = "tool-call"
	ContentTypeToolResult ContentType = "tool-result"
)

type ToolResultContentType string

const (
	ToolResultContentTypeText  ToolResultContentType = "text"
	ToolResultContentTypeError ToolResultContentType = "error"
	ToolResultContentTypeMedia ToolResultContentType = "media"
)

type MessagePart interface {
	GetType() ContentType
}

type Content interface {
	GetType() ContentType
}

func AsMessagePart[T MessagePart](content MessagePart) (T, bool) {
	var zero T
	if content == nil {
		return zero, false
	}
	switch v := any(content).(type) {
	case T:
		return v, true
	case *T:
		return *v, true
	default:
		return zero, false
	}
}

func AsContentType[T Content](content Content) (T, bool) {
	var zero T
	if content == nil {
		return zero, false
	}
	switch v := any(content).(type) {
	case T:
		return v, true
	case *T:
		return *v, true
	default:
		return zero, false
	}
}

type TextPart struct {
	Text string `json:"text"`
}

func (t TextPart) GetType() ContentType { return ContentTypeText }

type ReasoningPart struct {
	Text string `json:"text"`
}

func (r ReasoningPart) GetType() ContentType { return ContentTypeReasoning }

type FilePart struct {
	Filename  string `json:"filename"`
	Data      []byte `json:"data"`
	MediaType string `json:"media_type"`
}

func (f FilePart) GetType() ContentType { return ContentTypeFile }

type ToolCallPart struct {
	ToolCallID       string `json:"tool_call_id"`
	ToolName         string `json:"tool_name"`
	Input            string `json:"input"`
	ProviderExecuted bool   `json:"provider_executed"`
}

func (t ToolCallPart) GetType() ContentType { return ContentTypeToolCall }

type ToolResultPart struct {
	ToolCallID       string                  `json:"tool_call_id"`
	Output           ToolResultOutputContent `json:"output"`
	ProviderExecuted bool                    `json:"provider_executed"`
	ProviderOptions  ProviderOptions         `json:"provider_options"`
}

func (t ToolResultPart) GetType() ContentType { return ContentTypeToolResult }

type ToolResultOutputContent interface {
	GetType() ToolResultContentType
}

type ToolResultOutputContentText struct {
	Text string `json:"text"`
}

func (t ToolResultOutputContentText) GetType() ToolResultContentType {
	return ToolResultContentTypeText
}

type ToolResultOutputContentError struct {
	Error error `json:"error"`
}

func (t ToolResultOutputContentError) GetType() ToolResultContentType {
	return ToolResultContentTypeError
}

type ToolResultOutputContentMedia struct {
	Data      string `json:"data"`
	MediaType string `json:"media_type"`
	Text      string `json:"text,omitempty"`
}

func (t ToolResultOutputContentMedia) GetType() ToolResultContentType {
	return ToolResultContentTypeMedia
}

func AsToolResultOutputType[T ToolResultOutputContent](content ToolResultOutputContent) (T, bool) {
	var zero T
	if content == nil {
		return zero, false
	}
	switch v := any(content).(type) {
	case T:
		return v, true
	case *T:
		return *v, true
	default:
		return zero, false
	}
}

type TextContent struct {
	Text string `json:"text"`
}

func (t TextContent) GetType() ContentType { return ContentTypeText }

type ReasoningContent struct {
	Text string `json:"text"`
}

func (r ReasoningContent) GetType() ContentType { return ContentTypeReasoning }

type ToolCallContent struct {
	ToolCallID       string `json:"tool_call_id"`
	ToolName         string `json:"tool_name"`
	Input            string `json:"input"`
	ProviderExecuted bool   `json:"provider_executed"`
	Invalid          bool   `json:"invalid,omitempty"`
	ValidationError  error  `json:"validation_error,omitempty"`
}

func (t ToolCallContent) GetType() ContentType { return ContentTypeToolCall }

type ToolResultContent struct {
	ToolCallID       string                  `json:"tool_call_id"`
	ToolName         string                  `json:"tool_name"`
	Result           ToolResultOutputContent `json:"result"`
	ClientMetadata   string                  `json:"client_metadata"`
	ProviderExecuted bool                    `json:"provider_executed"`
	StopTurn         bool                    `json:"stop_turn,omitempty"`
}

func (t ToolResultContent) GetType() ContentType { return ContentTypeToolResult }

type Message struct {
	Role    MessageRole   `json:"role"`
	Content []MessagePart `json:"content"`
}

func NewUserMessage(prompt string, files ...FilePart) Message {
	content := make([]MessagePart, 0, len(files)+1)
	content = append(content, TextPart{Text: prompt})
	for _, f := range files {
		content = append(content, f)
	}
	return Message{Role: MessageRoleUser, Content: content}
}

type ResponseContent []Content

func (r ResponseContent) Text() string {
	for _, c := range r {
		if c.GetType() == ContentTypeText {
			if tc, ok := AsContentType[TextContent](c); ok {
				return tc.Text
			}
		}
	}
	return ""
}

func (r ResponseContent) ToolCalls() []ToolCallContent {
	var out []ToolCallContent
	for _, c := range r {
		if c.GetType() == ContentTypeToolCall {
			if tc, ok := AsContentType[ToolCallContent](c); ok {
				out = append(out, tc)
			}
		}
	}
	return out
}

func (r ResponseContent) ToolResults() []ToolResultContent {
	var out []ToolResultContent
	for _, c := range r {
		if c.GetType() == ContentTypeToolResult {
			if tc, ok := AsContentType[ToolResultContent](c); ok {
				out = append(out, tc)
			}
		}
	}
	return out
}

type Usage struct {
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	ReasoningTokens     int64 `json:"reasoning_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
}

type Response struct {
	Content          ResponseContent  `json:"content"`
	FinishReason     FinishReason     `json:"finish_reason"`
	Usage            Usage            `json:"usage"`
	ProviderMetadata ProviderMetadata `json:"provider_metadata"`
}

type StepResult struct {
	Response
	Messages []Message
}

type AgentResult struct {
	Steps      []StepResult
	Response   Response
	TotalUsage Usage
}
