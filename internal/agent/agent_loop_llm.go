package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	fantasy "github.com/charmbracelet/crush/internal/llm/agent"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/llm"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/session"
)

// maxAgentSteps bounds the agentic loop so a stuck model (e.g. one that keeps
// emitting tool calls) cannot loop forever. fantasy previously relied on
// StopWhen conditions; this is a hard safety cap.
const maxAgentSteps = 64

// runMainLoopWithLLM is the Phase 1 agentic loop. It replaces fantasy.Agent:
// it drives our own config-driven, OpenAI-compatible llm.Client, executes the
// registered fantasy.AgentTool tools, re-injects their results, and repeats
// until the model stops or a StopWhen condition fires. The return type is kept
// as *fantasy.AgentResult so the coordinator / backend / app are untouched.
//
// shouldSummarize mirrors the original StopWhen behaviour: when the context
// window is near full it is set and the caller (Run) performs the summarise
// hand-off.
func (a *sessionAgent) runMainLoopWithLLM(
	genCtx context.Context,
	call SessionAgentCall,
	largeModel Model,
	systemPrompt string,
	promptPrefix string,
	agentTools []fantasy.AgentTool,
	history []fantasy.Message,
	files []fantasy.FilePart,
	maxOutputTokens *int64,
	currentAssistant **message.Message,
	currentSession *session.Session,
) (result *fantasy.AgentResult, shouldSummarize bool, retErr error) {
	client := largeModel.Client
	if client == nil {
		return nil, false, fmt.Errorf("llm: model client is nil; cannot run agentic loop")
	}
	modelID := largeModel.ModelCfg.Model

	// Seed the running conversation with the prior history and the current
	// user prompt. The loop appends assistant + tool messages as it iterates.
	messages := fantasyMessagesToLLM(history)
	messages = append(messages, a.buildCurrentUserMessage(call, files))

	// Build the tool catalogue once. (MCP tool changes mid-run are rare; the
	// previous fantasy path re-snapshotted per step, which we approximate with
	// a single copy for Phase 1.)
	llmTools := make([]llm.Tool, 0, len(agentTools))
	for _, t := range agentTools {
		info := t.Info()
		schema, err := json.Marshal(info.Parameters)
		if err != nil {
			schema = []byte("{}")
		}
		llmTools = append(llmTools, llm.Tool{
			Name:        info.Name,
			Description: info.Description,
			InputSchema: schema,
		})
	}

	var steps []fantasy.StepResult
	var totalText strings.Builder
	sessionLock := sync.Mutex{}
	sanitizedToolCalls := make(map[string]bool)

	for stepIdx := 0; stepIdx < maxAgentSteps; stepIdx++ {
		// ---- PrepareStep equivalent ----
		// Fold any queued follow-up prompts into this turn.
		fold, canceledRunIDs := a.drainQueueForStep(call.SessionID)
		a.publishCanceledQueueDrops(canceledRunIDs)
		for _, queued := range fold {
			if _, createErr := a.createUserMessage(genCtx, queued); createErr != nil {
				return nil, shouldSummarize, createErr
			}
			messages = append(messages, a.buildCurrentUserMessage(queued, nil))
		}

		// Compose the request: optional prompt prefix, system prompt, then the
		// running conversation. Provider options / cache control are ignored for
		// the OpenAI-compatible transport.
		stepMessages := make([]llm.Message, 0, len(messages)+2)
		if promptPrefix != "" {
			stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: promptPrefix})
		}
		stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: systemPrompt})
		stepMessages = append(stepMessages, messages...)

		// Create the assistant message for this step.
		assistantMsg, err := a.messages.Create(genCtx, call.SessionID, message.CreateMessageParams{
			Role:     message.Assistant,
			Parts:    []message.ContentPart{},
			Model:    largeModel.ModelCfg.Model,
			Provider: largeModel.ModelCfg.Provider,
		})
		if err != nil {
			return nil, shouldSummarize, err
		}
		stepCtx := context.WithValue(genCtx, tools.MessageIDContextKey, assistantMsg.ID)
		stepCtx = context.WithValue(stepCtx, tools.SupportsImagesContextKey, largeModel.ModelInfo.SupportsImages)
		stepCtx = context.WithValue(stepCtx, tools.ModelNameContextKey, largeModel.ModelInfo.Name)
		*currentAssistant = &assistantMsg

		// ---- Stream one generation step ----
		req := &llm.Request{
			Model:            modelID,
			Messages:         stepMessages,
			Tools:            llmTools,
			Temperature:      call.Temperature,
			TopP:             call.TopP,
			TopK:             call.TopK,
			MaxTokens:        maxOutputTokens,
			FrequencyPenalty: call.FrequencyPenalty,
			PresencePenalty:  call.PresencePenalty,
		}

		pendingToolCalls := map[string]llm.ToolCall{}
		stepToolCallOrder := []string{}
		var stepText strings.Builder

		handlers := llm.Handlers{
			ReasoningDelta: func(_ string, text string) error {
				(*currentAssistant).AppendReasoningContent(text)
				return a.messages.Update(genCtx, **currentAssistant)
			},
			TextDelta: func(_ string, text string) error {
				if len((*currentAssistant).Parts) == 0 {
					text = strings.TrimPrefix(text, "\n")
				}
				(*currentAssistant).AppendContent(text)
				stepText.WriteString(text)
				totalText.WriteString(text)
				return a.messages.Update(genCtx, **currentAssistant)
			},
			ToolInputStart: func(id string, toolName string) error {
				tc := message.ToolCall{ID: id, Name: toolName, ProviderExecuted: false, Finished: false}
				(*currentAssistant).AddToolCall(tc)
				if _, ok := pendingToolCalls[id]; !ok {
					pendingToolCalls[id] = llm.ToolCall{ID: id, Name: toolName, Input: json.RawMessage("{}")}
					stepToolCallOrder = append(stepToolCallOrder, id)
				}
				return a.messages.Update(genCtx, **currentAssistant)
			},
			ToolCall: func(tc llm.ToolCallContent) error {
				input, wasSanitized := sanitizeToolInput(tc.ToolName, tc.ToolCallID, string(tc.Input))
				if wasSanitized {
					sanitizedToolCalls[tc.ToolCallID] = true
				}
				mtc := message.ToolCall{ID: tc.ToolCallID, Name: tc.ToolName, Input: string(input), ProviderExecuted: false, Finished: true}
				(*currentAssistant).AddToolCall(mtc)
				if _, ok := pendingToolCalls[tc.ToolCallID]; !ok {
					stepToolCallOrder = append(stepToolCallOrder, tc.ToolCallID)
				}
				pendingToolCalls[tc.ToolCallID] = llm.ToolCall{ID: tc.ToolCallID, Name: tc.ToolName, Input: json.RawMessage(input)}
				return a.messages.Update(genCtx, **currentAssistant)
			},
			StepFinish: func(step llm.StepResult) error {
				finishReason := message.FinishReasonUnknown
				switch step.FinishReason {
				case llm.FinishReasonLength:
					finishReason = message.FinishReasonMaxTokens
				case llm.FinishReasonStop:
					finishReason = message.FinishReasonEndTurn
				case llm.FinishReasonToolCalls:
					finishReason = message.FinishReasonToolUse
				}
				(*currentAssistant).AddFinish(finishReason, "", "")

				fr := fantasy.FinishReason(step.FinishReason)
				stepResult := fantasy.StepResult{
					Response: fantasy.Response{
						FinishReason: fr,
						Usage: fantasy.Usage{
							InputTokens:  int64(step.Usage.PromptTokens),
							OutputTokens: int64(step.Usage.CompletionTokens),
						},
					},
				}
				steps = append(steps, stepResult)

				sessionLock.Lock()
				updatedSession, getErr := a.sessions.Get(genCtx, call.SessionID)
				if getErr != nil {
					sessionLock.Unlock()
					return getErr
				}
				usage, estimated := fallbackStepUsage(nil, stepResult)
				a.updateSessionUsage(largeModel, &updatedSession, usage, a.openrouterCost(stepResult.ProviderMetadata), estimated)
				extractHyperCredits(stepResult.ProviderMetadata)
				sessionLock.Unlock()

				// StopWhen #1: auto-summarize when the context window is near full.
				cw := int64(largeModel.ModelInfo.ContextWindow)
				if cw != 0 && !a.disableAutoSummarize {
					tokens := updatedSession.CompletionTokens + updatedSession.PromptTokens
					remaining := cw - tokens
					var threshold int64
					if cw > largeContextWindowThreshold {
						threshold = largeContextWindowBuffer
					} else {
						threshold = int64(float64(cw) * smallContextWindowRatio)
					}
					if remaining <= threshold {
						shouldSummarize = true
					}
				}

				*currentSession = updatedSession
				return a.messages.Update(genCtx, **currentAssistant)
			},
			Retry: func(err *llm.Error, delaySeconds float64) {
				slog.Warn("Provider request failed, retrying", "error", err.Message, "delay", delaySeconds)
			},
		}

		if err := client.Stream(stepCtx, req, handlers); err != nil {
			return nil, shouldSummarize, err
		}

		// Append the assistant turn to the running conversation for the next step.
		assistantLLM := llm.Message{Role: llm.RoleAssistant}
		if stepText.Len() > 0 {
			assistantLLM.RawText = stepText.String()
		}
		for _, id := range stepToolCallOrder {
			assistantLLM.ToolCalls = append(assistantLLM.ToolCalls, pendingToolCalls[id])
		}
		messages = append(messages, assistantLLM)

		lastStep := steps[len(steps)-1]
		if lastStep.Response.FinishReason != fantasy.FinishReasonToolCalls {
			break
		}

		// ---- Execute tool calls ----
		stopTurn := false
		for _, id := range stepToolCallOrder {
			tc := pendingToolCalls[id]
			var tool fantasy.AgentTool
			for _, t := range agentTools {
				if t.Info().Name == tc.Name {
					tool = t
					break
				}
			}
			if tool == nil {
				content := "Tool not found: " + tc.Name
				if sanitizedToolCalls[tc.ID] {
					content = "Tool call failed: arguments were not valid JSON. Please check your tool call format and try again."
				}
				tr := message.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: content, IsError: true}
				if _, createErr := a.messages.Create(genCtx, call.SessionID, message.CreateMessageParams{
					Role:  message.Tool,
					Parts: []message.ContentPart{tr},
				}); createErr != nil {
					return nil, shouldSummarize, createErr
				}
				messages = append(messages, llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, RawText: content})
				continue
			}

			resp, runErr := tool.Run(stepCtx, fantasy.ToolCall{ID: tc.ID, Name: tc.Name, Input: string(tc.Input)})
			if runErr != nil {
				resp = fantasy.NewTextErrorResponse(fmt.Sprintf("tool execution error: %v", runErr))
			}
			if sanitizedToolCalls[tc.ID] {
				resp.Content = "Tool call failed: arguments were not valid JSON. Please check your tool call format and try again."
				resp.IsError = true
			}
			if resp.StopTurn {
				stopTurn = true
			}
			tr := toolResponseToToolResult(resp, tc.ID, tc.Name)
			if _, createErr := a.messages.Create(genCtx, call.SessionID, message.CreateMessageParams{
				Role:  message.Tool,
				Parts: []message.ContentPart{tr},
			}); createErr != nil {
				return nil, shouldSummarize, createErr
			}
			messages = append(messages, llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, RawText: resp.Content})
		}

		if stopTurn {
			break
		}

		// StopWhen #2: bail out of obviously stuck tool-call loops.
		if hasRepeatedToolCalls(steps, loopDetectionWindowSize, loopDetectionMaxRepeats) {
			break
		}
		// StopWhen #1 (context-window auto-summarize) takes effect after the
		// tools for this step have executed, matching fantasy's ordering.
		if shouldSummarize {
			break
		}
	}

	// Assemble the fantasy.AgentResult expected by the coordinator / backend.
	var totalUsage fantasy.Usage
	var lastResponse fantasy.Response
	if len(steps) > 0 {
		lastResponse = steps[len(steps)-1].Response
		for _, s := range steps {
			totalUsage.InputTokens += s.Response.Usage.InputTokens
			totalUsage.OutputTokens += s.Response.Usage.OutputTokens
		}
		totalUsage.TotalTokens = totalUsage.InputTokens + totalUsage.OutputTokens
	}
	lastResponse.Content = fantasy.ResponseContent{
		fantasy.TextContent{Text: totalText.String()},
	}
	result = &fantasy.AgentResult{
		Steps:      steps,
		Response:   lastResponse,
		TotalUsage: totalUsage,
	}
	return result, shouldSummarize, nil
}

// buildCurrentUserMessage turns the current user prompt (plus any image
// attachments supplied as fantasy.FilePart) into a single llm user message.
func (a *sessionAgent) buildCurrentUserMessage(call SessionAgentCall, files []fantasy.FilePart) llm.Message {
	parts := filePartsToLLMContent(files)
	text := message.PromptWithTextAttachments(call.Prompt, call.Attachments)
	msg := llm.Message{Role: llm.RoleUser}
	if len(parts) == 0 {
		msg.RawText = text
		return msg
	}
	if text != "" {
		parts = append([]llm.ContentPart{{Type: llm.PartText, Text: text}}, parts...)
	}
	msg.Content = parts
	return msg
}

// fantasyMessagesToLLM converts a fantasy message history into the llm wire
// representation. It is a faithful best-effort conversion: text and reasoning
// become text parts, tool calls become llm.ToolCall values, and tool-result
// parts are emitted as separate "tool" role messages (required by the OpenAI
// protocol). Multimodal history is approximated (images become data URIs).
func fantasyMessagesToLLM(msgs []fantasy.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == fantasy.MessageRoleTool {
			out = append(out, llm.Message{Role: llm.RoleTool, RawText: fantasyToolResultText(m)})
			continue
		}

		lm := llm.Message{Role: llm.Role(m.Role)}
		var tcParts []llm.ToolCall
		var textParts []llm.ContentPart
		for _, p := range m.Content {
			switch part := p.(type) {
			case fantasy.TextPart:
				textParts = append(textParts, llm.ContentPart{Type: llm.PartText, Text: part.Text})
			case fantasy.ReasoningPart:
				textParts = append(textParts, llm.ContentPart{Type: llm.PartText, Text: part.Text})
			case fantasy.FilePart:
				if isImageMedia(part.MediaType) {
					textParts = append(textParts, llm.ContentPart{Type: llm.PartImage, ImageURL: dataURI(part.MediaType, part.Data)})
				}
			case fantasy.ToolCallPart:
				tcParts = append(tcParts, llm.ToolCall{
					ID:    part.ToolCallID,
					Name:  part.ToolName,
					Input: json.RawMessage(part.Input),
				})
			case fantasy.ToolResultPart:
				out = append(out, llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: part.ToolCallID,
					RawText:    fantasyToolResultPartText(part),
				})
			}
		}

		if len(tcParts) > 0 {
			lm.ToolCalls = tcParts
			// When tool calls are present, assistant content must be a plain
			// string (or empty) for the OpenAI protocol.
			var sb strings.Builder
			for _, p := range textParts {
				if p.Type == llm.PartText {
					sb.WriteString(p.Text)
				}
			}
			lm.RawText = sb.String()
		} else if len(textParts) == 1 && textParts[0].Type == llm.PartText {
			lm.RawText = textParts[0].Text
		} else if len(textParts) > 0 {
			lm.Content = textParts
		}
		out = append(out, lm)
	}
	return out
}

// filePartsToLLMContent converts image attachments into llm image content parts.
func filePartsToLLMContent(files []fantasy.FilePart) []llm.ContentPart {
	parts := make([]llm.ContentPart, 0, len(files))
	for _, f := range files {
		if isImageMedia(f.MediaType) {
			parts = append(parts, llm.ContentPart{
				Type:     llm.PartImage,
				ImageURL: dataURI(f.MediaType, f.Data),
			})
		}
	}
	return parts
}

// toolResponseToToolResult maps a fantasy.ToolResponse (the result of executing
// a tool) into the message.ToolResult persisted to the session.
func toolResponseToToolResult(resp fantasy.ToolResponse, toolCallID, name string) message.ToolResult {
	tr := message.ToolResult{
		ToolCallID: toolCallID,
		Name:       name,
		Content:    resp.Content,
		IsError:    resp.IsError,
	}
	if len(resp.Data) > 0 {
		tr.Data = base64.StdEncoding.EncodeToString(resp.Data)
		tr.MIMEType = resp.MediaType
	}
	return tr
}

func isImageMedia(mediaType string) bool {
	return strings.HasPrefix(mediaType, "image/")
}

func dataURI(mediaType string, data []byte) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// fantasyToolResultText extracts the textual content of a tool-role message.
func fantasyToolResultText(m fantasy.Message) string {
	var sb strings.Builder
	for _, p := range m.Content {
		if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok {
			sb.WriteString(fantasyToolResultPartText(tr))
			sb.WriteString("\n")
		} else if tp, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
			sb.WriteString(tp.Text)
		}
	}
	return strings.TrimSpace(sb.String())
}

// fantasyToolResultPartText extracts the text of a single tool result part.
func fantasyToolResultPartText(part fantasy.ToolResultPart) string {
	switch out := part.Output.(type) {
	case fantasy.ToolResultOutputContentText:
		return out.Text
	case fantasy.ToolResultOutputContentError:
		return out.Error.Error()
	case fantasy.ToolResultOutputContentMedia:
		if out.Text != "" {
			return out.Text
		}
		return "[media content]"
	}
	return ""
}
