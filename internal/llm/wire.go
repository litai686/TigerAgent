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
	Model           string          `json:"model"`
	Messages        []wireMessage   `json:"messages"`
	Tools           []wireTool      `json:"tools,omitempty"`
	Temperature     *float64        `json:"temperature,omitempty"`
	TopP            *float64        `json:"top_p,omitempty"`
	TopK            *int64          `json:"top_k,omitempty"`
	MaxTokens       *int64          `json:"max_tokens,omitempty"`
	FrequencyPenalty *float64       `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64        `json:"presence_penalty,omitempty"`
	Stop            []string        `json:"stop,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
	Stream          bool            `json:"stream"`
	StreamOptions   *StreamOptions  `json:"stream_options,omitempty"`
}

type wireMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content"`
	Reasoning  string           `json:"reasoning_content,omitempty"`
	ToolCalls  []wireToolCall   `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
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
	ID       string        `json:"id"`
	Type     string        `json:"type"`
	Function wireFunction  `json:"function"`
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
	wm := wireMessage{Role: string(m.Role), ToolCallID: m.ToolCallID, Reasoning: m.Reasoning}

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
