package message

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/stringext"
)

type MessageRole string

const (
	Assistant MessageRole = "assistant"
	User      MessageRole = "user"
	System    MessageRole = "system"
	Tool      MessageRole = "tool"
)

// mediaLoadFailedPlaceholder is the text substituted for image data that
// cannot be decoded during session replay.
const mediaLoadFailedPlaceholder = "[Image data could not be loaded]"

type FinishReason string

const (
	FinishReasonEndTurn   FinishReason = "end_turn"
	FinishReasonMaxTokens FinishReason = "max_tokens"
	FinishReasonToolUse   FinishReason = "tool_use"
	FinishReasonCanceled  FinishReason = "canceled"
	FinishReasonError     FinishReason = "error"

	// Should never happen
	FinishReasonUnknown FinishReason = "unknown"
)

type ContentPart interface {
	isPart()
}

type ReasoningContent struct {
	Thinking         string                      `json:"thinking"`
	Signature        string                      `json:"signature"`
	ThoughtSignature string                      `json:"thought_signature"` // Used for google
	ToolID           string                      `json:"tool_id"`           // Used for openrouter google models
	ResponsesData    *ResponsesReasoningMetadata `json:"responses_data"`
	StartedAt        int64                       `json:"started_at,omitempty"`
	FinishedAt       int64                       `json:"finished_at,omitempty"`
}

func (tc ReasoningContent) String() string {
	return tc.Thinking
}
func (ReasoningContent) isPart() {}

// ResponsesReasoningMetadata mirrors the OpenAI Responses API reasoning
// metadata that was previously supplied by fantasy's openai provider. It is
// kept as a plain struct with the same JSON shape so persisted session data
// remains readable after the external fantasy module was removed. tigerAgent now
// talks to its own OpenAI-compatible transport, which does not consume this
// provider-specific metadata.
type ResponsesReasoningMetadata struct {
	ItemID           string   `json:"item_id"`
	EncryptedContent *string  `json:"encrypted_content"`
	Summary          []string `json:"summary"`
}

type TextContent struct {
	Text string `json:"text"`
}

func (tc TextContent) String() string {
	return tc.Text
}

func (TextContent) isPart() {}

type ImageURLContent struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

func (iuc ImageURLContent) String() string {
	return iuc.URL
}

func (ImageURLContent) isPart() {}

type BinaryContent struct {
	Path     string `json:"path"`
	MIMEType string `json:"mime_type"`
	Data     []byte `json:"data"`
}

func (bc BinaryContent) String(p string) string {
	base64Encoded := base64.StdEncoding.EncodeToString(bc.Data)
	if p == "openai" {
		return "data:" + bc.MIMEType + ";base64," + base64Encoded
	}
	return base64Encoded
}

func (BinaryContent) isPart() {}

type ToolCall struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Input            string `json:"input"`
	ProviderExecuted bool   `json:"provider_executed"`
	Finished         bool   `json:"finished"`
}

func (ToolCall) isPart() {}

type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	Content    string `json:"content"`
	Data       string `json:"data"`
	MIMEType   string `json:"mime_type"`
	Metadata   string `json:"metadata"`
	IsError    bool   `json:"is_error"`
}

func (ToolResult) isPart() {}

type Finish struct {
	Reason  FinishReason `json:"reason"`
	Time    int64        `json:"time"`
	Message string       `json:"message,omitempty"`
	Details string       `json:"details,omitempty"`
}

func (Finish) isPart() {}

// ShellCommand stores a bang-mode shell command and its output as a
// distinct content part so it can be reconstructed on session restore.
type ShellCommand struct {
	Command  string `json:"command"`
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

func (ShellCommand) isPart() {}

// DecisionCandidate is one candidate of a choice-style decision result.
type DecisionCandidate struct {
	Value     string `json:"value,omitempty"`
	Label     string `json:"label,omitempty"`
	Rationale string `json:"rationale,omitempty"`
}

// DecisionContent carries one validated structured decision result
// (choice / bool / score) produced by the server-side decision mode
// (internal/agent/decision_turn.go). Keeping it as a dedicated part — instead
// of leaving the raw JSON in the assistant text — keeps the conversation
// readable for every client: the TUI ignores unknown parts, and the desktop
// renders a card instead of the JSON blob.
type DecisionContent struct {
	Kind       string              `json:"kind"`             // choice | bool | score
	Mode       string              `json:"mode,omitempty"`   // requested mode: auto | choice | bool | score
	Reason     string              `json:"reason,omitempty"` // model's justification
	Selected   string              `json:"selected,omitempty"`
	Candidates []DecisionCandidate `json:"candidates,omitempty"`
	Value      *bool               `json:"value,omitempty"` // bool kind (pointer so false is emitted)
	Score      *float64            `json:"score,omitempty"`
	Min        *float64            `json:"min,omitempty"`
	Max        *float64            `json:"max,omitempty"`
	Level      string              `json:"level,omitempty"`
	// Raw keeps the model's original JSON body for diagnostics and for clients
	// that need to render something they do not understand yet.
	Raw string `json:"raw,omitempty"`
}

func (dc DecisionContent) String() string {
	return dc.Kind
}

func (DecisionContent) isPart() {}

// decisionReasonLimit caps the justification carried into context so a long
// conversation cannot accumulate unbounded replay text.
const decisionReasonLimit = 200

// formatDecisionNumber renders a score bound the way a person would write it:
// no trailing ".0", no scientific notation. strconv (not "%.4g" + trimming)
// because trimming trailing zeros turned 10 into "1" and 0 into an empty string.
func formatDecisionNumber(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// truncateDecisionNote clips s to limit runes, marking the cut with an ellipsis.
func truncateDecisionNote(s string, limit int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return strings.TrimSpace(string(r[:limit])) + "…"
}

// decisionOutcome describes, in one plain clause, what the decision actually
// was. It is deliberately prose: models mimic the shape of what they read in
// their own history, so any schema-like or JSON-like form here leaks back into
// later normal-mode answers.
func (dc DecisionContent) decisionOutcome() string {
	switch dc.Kind {
	case "choice":
		picked := dc.Selected
		if picked == "" {
			return "I picked one of the options I had listed"
		}
		out := "I picked " + quoteDecisionNote(picked)
		if len(dc.Candidates) > 1 {
			labels := make([]string, 0, len(dc.Candidates))
			for _, c := range dc.Candidates {
				label := c.Label
				if label == "" {
					label = c.Value
				}
				if label == "" {
					continue
				}
				labels = append(labels, quoteDecisionNote(truncateDecisionNote(label, 40)))
			}
			if len(labels) > 1 {
				out += " out of " + strings.Join(labels, ", ")
			}
		}
		return out
	case "bool":
		if dc.Value == nil {
			return "I answered a yes/no question"
		}
		if *dc.Value {
			return "I answered a yes/no question with yes"
		}
		return "I answered a yes/no question with no"
	case "score":
		if dc.Score == nil {
			return "I gave a rating"
		}
		out := "I gave a rating of " + formatDecisionNumber(*dc.Score)
		if dc.Min != nil && dc.Max != nil {
			out += " on a " + formatDecisionNumber(*dc.Min) + " to " + formatDecisionNumber(*dc.Max) + " scale"
		}
		if dc.Level != "" {
			out += ", which I graded as " + dc.Level
		}
		return out
	default:
		return "I had made a structured decision"
	}
}

// quoteDecisionNote wraps a value in quotes, dropping any quote characters the
// model may have put there so the clause stays readable.
func quoteDecisionNote(s string) string {
	return `"` + strings.NewReplacer(`"`, "", "\n", " ", "\r", " ").Replace(s) + `"`
}

// ContextText renders the decision as a plain-language note for the model's own
// history (the wire conversation), so a follow-up question can reference the
// previous decision. Clients keep rendering the card from the structured
// fields instead.
//
// The shape matters more than the wording. This string is the ONLY part of a
// decision message the model can read, so it cannot be dropped — but every
// earlier version (bare "[decision result (kind)] {json}", then a sentence
// disclaiming that the JSON is "not an output format") still got copied
// verbatim into later normal-mode answers, which surfaced as raw JSON behind a
// decision label in the chat. Models imitate what they read, so the note now
// reads as an English footnote in prose: no tag, no marker, no JSON, and no
// word that names an output format.
func (dc DecisionContent) ContextText() string {
	outcome := dc.decisionOutcome()
	note := "Note on my earlier reply: " + outcome + "."
	if reason := truncateDecisionNote(dc.Reason, decisionReasonLimit); reason != "" {
		note += " My reasoning at the time: " + reason + "."
	}
	note += " If the user follows up on that, keep answering consistently with it."
	return note
}

// DecisionContent returns the message's decision result, if any.
func (m *Message) DecisionContent() (DecisionContent, bool) {
	for _, part := range m.Parts {
		if c, ok := part.(DecisionContent); ok {
			return c, true
		}
	}
	return DecisionContent{}, false
}

// HasDecisionResult reports whether the message carries a structured decision
// result.
func (m *Message) HasDecisionResult() bool {
	_, ok := m.DecisionContent()
	return ok
}

// SetDecisionResult rewrites the message so the structured result travels as a
// dedicated decision part while the assistant text keeps only what the model
// wrote outside the result block. It is idempotent: an existing decision part
// is replaced, and a second call with an empty remainder drops the text part.
func (m *Message) SetDecisionResult(dc DecisionContent, remainder string) {
	parts := make([]ContentPart, 0, len(m.Parts)+2)
	textWritten := false
	finishIdx := -1
	for _, p := range m.Parts {
		if _, ok := p.(DecisionContent); ok {
			continue // replaced below
		}
		if _, ok := p.(TextContent); ok {
			if remainder != "" && !textWritten {
				parts = append(parts, TextContent{Text: remainder})
				textWritten = true
			}
			continue
		}
		if _, ok := p.(Finish); ok {
			// The finish marker stays last: the decision part is inserted before it.
			finishIdx = len(parts)
		}
		parts = append(parts, p)
	}
	if remainder != "" && !textWritten {
		// No text part existed (the model answered straight with the JSON).
		parts = append([]ContentPart{TextContent{Text: remainder}}, parts...)
		if finishIdx >= 0 {
			finishIdx++
		}
	}
	if finishIdx >= 0 && finishIdx <= len(parts) {
		parts = append(parts[:finishIdx], append([]ContentPart{dc}, parts[finishIdx:]...)...)
	} else {
		parts = append(parts, dc)
	}
	m.Parts = parts
}

// HasShellCommand reports whether the message contains any ShellCommand parts.
func (m *Message) HasShellCommand() bool {
	for _, part := range m.Parts {
		if _, ok := part.(ShellCommand); ok {
			return true
		}
	}
	return false
}

// ShellCommands returns all ShellCommand parts from the message.
func (m *Message) ShellCommands() []ShellCommand {
	var cmds []ShellCommand
	for _, part := range m.Parts {
		if sc, ok := part.(ShellCommand); ok {
			cmds = append(cmds, sc)
		}
	}
	return cmds
}

type Message struct {
	ID               string
	Role             MessageRole
	SessionID        string
	Parts            []ContentPart
	Model            string
	Provider         string
	CreatedAt        int64
	UpdatedAt        int64
	IsSummaryMessage bool
	IsCompressed     bool
}

func (m *Message) Content() TextContent {
	for _, part := range m.Parts {
		if c, ok := part.(TextContent); ok {
			return c
		}
	}
	return TextContent{}
}

func (m *Message) ReasoningContent() ReasoningContent {
	for _, part := range m.Parts {
		if c, ok := part.(ReasoningContent); ok {
			return c
		}
	}
	return ReasoningContent{}
}

func (m *Message) ImageURLContent() []ImageURLContent {
	imageURLContents := make([]ImageURLContent, 0)
	for _, part := range m.Parts {
		if c, ok := part.(ImageURLContent); ok {
			imageURLContents = append(imageURLContents, c)
		}
	}
	return imageURLContents
}

func (m *Message) BinaryContent() []BinaryContent {
	binaryContents := make([]BinaryContent, 0)
	for _, part := range m.Parts {
		if c, ok := part.(BinaryContent); ok {
			binaryContents = append(binaryContents, c)
		}
	}
	return binaryContents
}

func (m *Message) ToolCalls() []ToolCall {
	toolCalls := make([]ToolCall, 0)
	for _, part := range m.Parts {
		if c, ok := part.(ToolCall); ok {
			toolCalls = append(toolCalls, c)
		}
	}
	return toolCalls
}

func (m *Message) ToolResults() []ToolResult {
	toolResults := make([]ToolResult, 0)
	for _, part := range m.Parts {
		if c, ok := part.(ToolResult); ok {
			toolResults = append(toolResults, c)
		}
	}
	return toolResults
}

func (m *Message) IsFinished() bool {
	for _, part := range m.Parts {
		if _, ok := part.(Finish); ok {
			return true
		}
	}
	return false
}

func (m *Message) FinishPart() *Finish {
	for _, part := range m.Parts {
		if c, ok := part.(Finish); ok {
			return &c
		}
	}
	return nil
}

func (m *Message) FinishReason() FinishReason {
	for _, part := range m.Parts {
		if c, ok := part.(Finish); ok {
			return c.Reason
		}
	}
	return ""
}

func (m *Message) IsThinking() bool {
	if m.ReasoningContent().Thinking != "" && m.Content().Text == "" && !m.IsFinished() {
		return true
	}
	return false
}

func (m *Message) AppendContent(delta string) {
	found := false
	for i, part := range m.Parts {
		if c, ok := part.(TextContent); ok {
			m.Parts[i] = TextContent{Text: c.Text + delta}
			found = true
		}
	}
	if !found {
		m.Parts = append(m.Parts, TextContent{Text: delta})
	}
}

// PrependContent inserts delta at the front of the message's text content,
// creating a TextContent part if none exists. Used to inject a protected
// anchor block ahead of a compressed summary so it always leads the context.
func (m *Message) PrependContent(delta string) {
	for i, part := range m.Parts {
		if c, ok := part.(TextContent); ok {
			m.Parts[i] = TextContent{Text: delta + c.Text}
			return
		}
	}
	m.Parts = append([]ContentPart{TextContent{Text: delta}}, m.Parts...)
}

func (m *Message) AppendReasoningContent(delta string) {
	found := false
	for i, part := range m.Parts {
		if c, ok := part.(ReasoningContent); ok {
			m.Parts[i] = ReasoningContent{
				Thinking:   c.Thinking + delta,
				Signature:  c.Signature,
				StartedAt:  c.StartedAt,
				FinishedAt: c.FinishedAt,
			}
			found = true
		}
	}
	if !found {
		m.Parts = append(m.Parts, ReasoningContent{
			Thinking:  delta,
			StartedAt: time.Now().Unix(),
		})
	}
}

func (m *Message) AppendThoughtSignature(signature string, toolCallID string) {
	for i, part := range m.Parts {
		if c, ok := part.(ReasoningContent); ok {
			m.Parts[i] = ReasoningContent{
				Thinking:         c.Thinking,
				ThoughtSignature: c.ThoughtSignature + signature,
				ToolID:           toolCallID,
				Signature:        c.Signature,
				StartedAt:        c.StartedAt,
				FinishedAt:       c.FinishedAt,
			}
			return
		}
	}
	m.Parts = append(m.Parts, ReasoningContent{ThoughtSignature: signature})
}

func (m *Message) AppendReasoningSignature(signature string) {
	for i, part := range m.Parts {
		if c, ok := part.(ReasoningContent); ok {
			m.Parts[i] = ReasoningContent{
				Thinking:   c.Thinking,
				Signature:  c.Signature + signature,
				StartedAt:  c.StartedAt,
				FinishedAt: c.FinishedAt,
			}
			return
		}
	}
	m.Parts = append(m.Parts, ReasoningContent{Signature: signature})
}

func (m *Message) SetReasoningResponsesData(data *ResponsesReasoningMetadata) {
	for i, part := range m.Parts {
		if c, ok := part.(ReasoningContent); ok {
			m.Parts[i] = ReasoningContent{
				Thinking:      c.Thinking,
				ResponsesData: data,
				StartedAt:     c.StartedAt,
				FinishedAt:    c.FinishedAt,
			}
			return
		}
	}
}

func (m *Message) FinishThinking() {
	for i, part := range m.Parts {
		if c, ok := part.(ReasoningContent); ok {
			if c.FinishedAt == 0 {
				m.Parts[i] = ReasoningContent{
					Thinking:   c.Thinking,
					Signature:  c.Signature,
					StartedAt:  c.StartedAt,
					FinishedAt: time.Now().Unix(),
				}
			}
			return
		}
	}
}

func (m *Message) ThinkingDuration() time.Duration {
	reasoning := m.ReasoningContent()
	if reasoning.StartedAt == 0 {
		return 0
	}

	endTime := reasoning.FinishedAt
	if endTime == 0 {
		endTime = time.Now().Unix()
	}

	return time.Duration(endTime-reasoning.StartedAt) * time.Second
}

func (m *Message) FinishToolCall(toolCallID string) {
	for i, part := range m.Parts {
		if c, ok := part.(ToolCall); ok {
			if c.ID == toolCallID {
				m.Parts[i] = ToolCall{
					ID:       c.ID,
					Name:     c.Name,
					Input:    c.Input,
					Finished: true,
				}
				return
			}
		}
	}
}

func (m *Message) AppendToolCallInput(toolCallID string, inputDelta string) {
	for i, part := range m.Parts {
		if c, ok := part.(ToolCall); ok {
			if c.ID == toolCallID {
				m.Parts[i] = ToolCall{
					ID:       c.ID,
					Name:     c.Name,
					Input:    c.Input + inputDelta,
					Finished: c.Finished,
				}
				return
			}
		}
	}
}

func (m *Message) AddToolCall(tc ToolCall) {
	for i, part := range m.Parts {
		if c, ok := part.(ToolCall); ok {
			if c.ID == tc.ID {
				m.Parts[i] = tc
				return
			}
		}
	}
	m.Parts = append(m.Parts, tc)
}

func (m *Message) SetToolCalls(tc []ToolCall) {
	// remove any existing tool call part it could have multiple
	parts := make([]ContentPart, 0)
	for _, part := range m.Parts {
		if _, ok := part.(ToolCall); ok {
			continue
		}
		parts = append(parts, part)
	}
	m.Parts = parts
	for _, toolCall := range tc {
		m.Parts = append(m.Parts, toolCall)
	}
}

func (m *Message) AddToolResult(tr ToolResult) {
	m.Parts = append(m.Parts, tr)
}

func (m *Message) SetToolResults(tr []ToolResult) {
	for _, toolResult := range tr {
		m.Parts = append(m.Parts, toolResult)
	}
}

// Clone returns a deep copy of the message with an independent Parts slice.
// This prevents race conditions when the message is modified concurrently.
func (m *Message) Clone() Message {
	clone := *m
	clone.Parts = make([]ContentPart, len(m.Parts))
	copy(clone.Parts, m.Parts)
	return clone
}

func (m *Message) AddFinish(reason FinishReason, message, details string) {
	// remove any existing finish part
	for i, part := range m.Parts {
		if _, ok := part.(Finish); ok {
			m.Parts = slices.Delete(m.Parts, i, i+1)
			break
		}
	}
	m.Parts = append(m.Parts, Finish{Reason: reason, Time: time.Now().Unix(), Message: message, Details: details})
}

func (m *Message) AddImageURL(url, detail string) {
	m.Parts = append(m.Parts, ImageURLContent{URL: url, Detail: detail})
}

func (m *Message) AddBinary(mimeType string, data []byte) {
	m.Parts = append(m.Parts, BinaryContent{MIMEType: mimeType, Data: data})
}

func PromptWithTextAttachments(prompt string, attachments []Attachment) string {
	var sb strings.Builder
	sb.WriteString(prompt)
	addedAttachments := false
	for _, content := range attachments {
		if !content.IsText() {
			continue
		}
		if !addedAttachments {
			sb.WriteString("\n<system_info>The files below have been attached by the user, consider them in your response</system_info>\n")
			addedAttachments = true
		}
		if content.FilePath != "" {
			fmt.Fprintf(&sb, "<file path='%s'>\n", content.FilePath)
		} else {
			sb.WriteString("<file>\n")
		}
		sb.WriteString("\n")
		sb.Write(content.Content)
		sb.WriteString("\n</file>\n")
	}
	return sb.String()
}

func (m *Message) ToAIMessage() []fantasy.Message {
	var messages []fantasy.Message
	switch m.Role {
	case User:
		var parts []fantasy.MessagePart
		text := strings.TrimSpace(m.Content().Text)
		var textAttachments []Attachment
		for _, content := range m.BinaryContent() {
			if !IsTextMime(content.MIMEType) {
				continue
			}
			textAttachments = append(textAttachments, Attachment{
				FilePath: content.Path,
				MimeType: content.MIMEType,
				Content:  content.Data,
			})
		}
		text = PromptWithTextAttachments(text, textAttachments)
		// 历史图片缓存占位提示：base64 不逐轮重放（避免上下文膨胀），图片
		// Data 落库恒为空、路径随消息持久化；模型需要再次引用该图片时只能
		// 由用户重新发送（vision 子命令已删除），此处仅保留轻量占位避免
		// 纯图片消息重放成空 content（部分 LLM API 拒绝）。
		for _, content := range m.BinaryContent() {
			if IsTextMime(content.MIMEType) || len(content.Data) > 0 || content.Path == "" {
				continue
			}
			if !strings.HasPrefix(content.MIMEType, "image/") {
				continue
			}
			if _, err := os.Stat(content.Path); err != nil {
				continue
			}
			hint := fmt.Sprintf("[图片 '%s' 已发送（历史轮次，缓存于 %s）；如需再次识别请由用户重新发送图片]",
				filepath.Base(content.Path), filepath.ToSlash(content.Path))
			if text != "" {
				text += "\n" + hint
			} else {
				text = hint
			}
		}
		// Include bang-mode shell commands as context for the agent.
		for _, sc := range m.ShellCommands() {
			shellText := fmt.Sprintf("$ %s\n%s\n(exit code %d)", sc.Command, ansi.Strip(sc.Output), sc.ExitCode)
			if text != "" {
				text += "\n\n" + shellText
			} else {
				text = shellText
			}
		}
		if text != "" {
			parts = append(parts, fantasy.TextPart{Text: text})
		}
		for _, content := range m.BinaryContent() {
			// skip text attachments (already inlined into the prompt above)
			if IsTextMime(content.MIMEType) {
				continue
			}
			// 历史图片 Data 恒为空（落盘路径模式，见 ingestAttachments /
			// createUserMessage）：不构造空 FilePart（否则模型会收到空的
			// data:image 部分），识别已在服务端 ingest 时直调处理。
			if len(content.Data) == 0 {
				continue
			}
			parts = append(parts, fantasy.FilePart{
				Filename:  content.Path,
				Data:      content.Data,
				MediaType: content.MIMEType,
			})
		}
		messages = append(messages, fantasy.Message{
			Role:    fantasy.MessageRoleUser,
			Content: parts,
		})
	case Assistant:
		var parts []fantasy.MessagePart
		text := strings.TrimSpace(m.Content().Text)
		if text != "" {
			parts = append(parts, fantasy.TextPart{Text: text})
		}
		// A structured decision result travels as its own part (clients render a
		// card), but the model must still be able to see its previous decisions
		// when the user follows up. Feed a compact text form back into context —
		// before P2 that JSON lived in the assistant text and was replayed.
		if dc, ok := m.DecisionContent(); ok {
			if replay := dc.ContextText(); replay != "" {
				parts = append(parts, fantasy.TextPart{Text: replay})
			}
		}
		reasoning := m.ReasoningContent()
		if reasoning.Thinking != "" {
			// OpenAI-only transport: reasoning is preserved as plain text. The
			// previous provider-specific metadata (anthropic signature, OpenAI
			// responses data, Google thought signature) is not consumable by
			// the chat/completions protocol and is dropped here.
			parts = append(parts, fantasy.ReasoningPart{Text: reasoning.Thinking})
		}
		for _, call := range m.ToolCalls() {
			parts = append(parts, fantasy.ToolCallPart{
				ToolCallID:       call.ID,
				ToolName:         call.Name,
				Input:            call.Input,
				ProviderExecuted: call.ProviderExecuted,
			})
		}
		messages = append(messages, fantasy.Message{
			Role:    fantasy.MessageRoleAssistant,
			Content: parts,
		})
	case Tool:
		var parts []fantasy.MessagePart
		for _, result := range m.ToolResults() {
			var content fantasy.ToolResultOutputContent
			if result.IsError {
				content = fantasy.ToolResultOutputContentError{
					Error: errors.New(result.Content),
				}
			} else if result.Data != "" {
				if stringext.IsValidBase64(result.Data) {
					content = fantasy.ToolResultOutputContentMedia{
						Data:      result.Data,
						MediaType: result.MIMEType,
					}
				} else {
					content = fantasy.ToolResultOutputContentText{
						Text: mediaLoadFailedPlaceholder,
					}
				}
			} else {
				content = fantasy.ToolResultOutputContentText{
					Text: result.Content,
				}
			}
			parts = append(parts, fantasy.ToolResultPart{
				ToolCallID: result.ToolCallID,
				Output:     content,
			})
		}
		messages = append(messages, fantasy.Message{
			Role:    fantasy.MessageRoleTool,
			Content: parts,
		})
	}
	return messages
}
