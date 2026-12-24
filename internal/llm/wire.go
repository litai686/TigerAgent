package llm

import (
	"encoding/json"
	"strings"
)

type wireRequest struct {
	Request
	Messages []wireMessage `json:"messages"`
	Tools    []wireTool    `json:"tools,omitempty"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"`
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

func (c *Client) toWire(req *Request) *wireRequest {
	out := &wireRequest{Request: *req}
	out.Stream = true
	out.Request.Messages = nil
	out.Request.Tools = nil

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

	switch {
	case m.Role == RoleAssistant && len(m.ToolCalls) > 0:
		r := m.Reasoning
		wm.Reasoning = &r
	case m.Reasoning != "":
		r := m.Reasoning
		wm.Reasoning = &r
	}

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
