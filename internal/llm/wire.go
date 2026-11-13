package llm

import (
	"encoding/json"
	"strings"
)

// wire* types describe the exact JSON sent to /chat/completions. They differ
// from the public types in how tool calls and content are shaped (OpenAI
// expects nested function objects and content as either a string or an
// array of typed parts).

type wireRequest struct {
	Model            string          `json:"model"`
	Messages         []wireMessage   `json:"messages"`
	Tools            []wireTool      `json:"tools,omitempty"`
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
}

type wireMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
	// Reasoning carries the assistant's chain-of-thought (reasoning_content)
	// from a thinking-mode response. nil → field omitted (default behaviour for
	// non-thinking providers); non-nil → field always emitted, including an
	// explicit empty string when the assistant turn produced no reasoning text.
	// The latter is required by DeepSeek-style gateways in thinking mode: when
	// an assistant message carries tool_calls, the wire request must include
	// reasoning_content verbatim, otherwise the gateway rejects the request
	// with HTTP 400 / code 400001 ("reasoning_content must be passed back to
	// the API"). See toWireMessage for the emission rule.
	Reasoning  *string        `json:"reasoning_content,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type wireContentPart struct {
	Type     string     `json:"type"`
	Text     string     `json:"text,omitempty"`
	ImageURL *wireImage `json:"image_url,omitempty"`
}

type wireImage struct {
	URL string `json:"url"`
}

type wireToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string           `json:"type"`
	Function wireToolFunction `json:"function"`
}

type wireToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// toWire converts a public Request into the OpenAI wire representation.
func (c *Client) toWire(req *Request) *wireRequest {
	out := &wireRequest{
		Model:            req.Model,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		TopK:             req.TopK,
		MaxTokens:        req.MaxTokens,
		FrequencyPenalty: req.FrequencyPenalty,
		PresencePenalty:  req.PresencePenalty,
		Stop:             req.Stop,
		ReasoningEffort:  req.ReasoningEffort,
		Thinking:         req.Thinking,
		ResponseFormat:   req.ResponseFormat,
		Stream:           true,
	}
	if req.StreamOptions != nil {
		out.StreamOptions = req.StreamOptions
	}

	for _, m := range req.Messages {
		out.Messages = append(out.Messages, c.toWireMessage(m))
	}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, wireTool{
			Type: "function",
			Function: wireToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.InputSchema,
			},
		})
	}
	return out
}

func (c *Client) toWireMessage(m Message) wireMessage {
	wm := wireMessage{Role: string(m.Role), ToolCallID: m.ToolCallID}

	// Reasoning: always emit on the wire for an assistant message that carries
	// tool_calls, even when its reasoning text is empty. DeepSeek-style
	// gateways (and any provider that serves a "thinking" model through the
	// OpenAI /chat/completions surface) reject tool-call requests with HTTP 400
	// / code 400001 unless reasoning_content is present verbatim for every
	// assistant message in the conversation — not just the ones that streamed
	// reasoning before their tool calls. Using *string lets us emit an explicit
	// "" (non-nil pointer) when the field would otherwise be omitted by the
	// "omitempty" tag, while still leaving non-assistant or tool-less messages
	// alone. See wireMessage Reasoning docs for the full rationale.
	switch {
	case m.Role == RoleAssistant && len(m.ToolCalls) > 0:
		r := m.Reasoning
		wm.Reasoning = &r
	case m.Reasoning != "":
		r := m.Reasoning
		wm.Reasoning = &r
	}

	// Content: prefer RawText, else a single text part becomes a string,
	// otherwise an array (needed when images are present).
	if m.RawText != "" {
		wm.Content = m.RawText
	} else if len(m.Content) == 1 && m.Content[0].Type == PartText {
		wm.Content = m.Content[0].Text
	} else if len(m.Content) > 0 {
		hasImage := false
		for _, p := range m.Content {
			if p.Type == PartImage {
				hasImage = true
				break
			}
		}
		if hasImage {
			// Preserve the original text/image interleaving so multimodal
			// messages keep their semantic order (e.g. caption, image, question).
			parts := make([]wireContentPart, 0, len(m.Content))
			for _, p := range m.Content {
				switch p.Type {
				case PartText:
					if p.Text != "" {
						parts = append(parts, wireContentPart{Type: "text", Text: p.Text})
					}
				case PartImage:
					parts = append(parts, wireContentPart{
						Type:     "image_url",
						ImageURL: &wireImage{URL: p.ImageURL},
					})
				}
			}
			wm.Content = parts
		} else {
			// Text-only: join parts with a newline so adjacent segments do
			// not run together into a single word.
			var sb strings.Builder
			for _, p := range m.Content {
				if p.Type != PartText {
					continue
				}
				if sb.Len() > 0 {
					sb.WriteString("\n")
				}
				sb.WriteString(p.Text)
			}
			wm.Content = sb.String()
		}
	} else {
		wm.Content = ""
	}

	for _, tc := range m.ToolCalls {
		wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
			ID:   tc.ID,
			Type: "function",
			Function: wireFunction{
				Name:      tc.Name,
				Arguments: string(tc.Input),
			},
		})
	}
	return wm
}
