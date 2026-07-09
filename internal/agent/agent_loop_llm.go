package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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

// maxEmptyStopRetries bounds how many times we re-prompt a model that returns
// a degenerate empty "stop" response (no text AND no tool calls) before
// giving up. Small local models (e.g. qwen9B) occasionally emit an empty
// completion mid-task instead of a real final answer; a nudge usually coaxes
// the actual result out, so we retry rather than silently ending the turn
// with no output.
const maxEmptyStopRetries = 3

// dbgLoopWrite emits a one-line agentic-loop trace to ~/crush_loop.log when
// CRUSH_DBG_LOOP is set in the environment. It exists purely for local-model
// debugging ("what did the model actually receive / return?") and is a no-op
// otherwise, so the release binary is completely unaffected.
var (
	dbgLoopFile *os.File
	dbgLoopOnce sync.Once
)

func dbgLoopWrite(format string, args ...any) {
	if os.Getenv("CRUSH_DBG_LOOP") == "" {
		return
	}
	dbgLoopOnce.Do(func() {
		home, herr := os.UserHomeDir()
		if herr != nil {
			home = os.TempDir()
		}
		path := filepath.Join(home, "crush_loop.log")
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			dbgLoopFile = f
		}
	})
	if dbgLoopFile != nil {
		_, _ = fmt.Fprintf(dbgLoopFile, format+"\n", args...)
	}
}

// derefMaxTokens safely renders the *int64 max-token cap for debug logging.
func derefMaxTokens(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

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
	llmTools := buildLLMTools(agentTools)

	var steps []fantasy.StepResult
	var totalText strings.Builder
	sessionLock := sync.Mutex{}
	sanitizedToolCalls := make(map[string]bool)
	// nudges are synthetic user messages appended to the wire request only
	// (never persisted to the session) to recover from empty-stop failures.
	var nudges []llm.Message
	emptyStopRetries := 0
	// narrativeStopRetries mirrors emptyStopRetries for the "narrate and stop"
	// failure mode: the model returns real text but no tool calls and finishes,
	// instead of actually executing tools. We only retry when the model has not
	// used any tool at all this run (actedThisRun stays false), because a stop
	// after genuine tool use is a legitimate "summarize results" finish.
	narrativeStopRetries := 0
	actedThisRun := false
	narrativeMax := a.maxNarrativeStopRetries
	if narrativeMax <= 0 {
		narrativeMax = 2
	}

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
		stepMessages := make([]llm.Message, 0, len(messages)+2+len(nudges))
		if promptPrefix != "" {
			stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: promptPrefix})
		}
		stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: systemPrompt})
		stepMessages = append(stepMessages, messages...)
		stepMessages = append(stepMessages, nudges...)

		// ---- Pre-send context guard ----
		// Trigger summarization BEFORE sending a request that would overflow
		// the context window. The original check only ran in StepFinish (after
		// streaming), so an over-budget request was already sent — causing
		// interruptions on small local models. Breaking here hands control back
		// to the caller, which runs Summarize before the next turn.
		if cw := int64(largeModel.ModelInfo.ContextWindow); cw != 0 && !a.disableAutoSummarize {
			ratio := a.summarizeRatio
			if ratio <= 0 {
				ratio = smallContextWindowRatio
			}
			tokens := currentSession.CompletionTokens + currentSession.PromptTokens
			if cw-tokens <= int64(float64(cw)*ratio) {
				dbgLoopWrite("[loop] GUARD summarize trigger step=%d used=%d cw=%d ratio=%.2f", stepIdx+1, tokens, cw, ratio)
				shouldSummarize = true
				break
			}
		}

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
				var finishReason message.FinishReason
				var fr fantasy.FinishReason
				switch step.FinishReason {
				case llm.FinishReasonLength:
					finishReason = message.FinishReasonMaxTokens
					fr = fantasy.FinishReasonLength
				case llm.FinishReasonStop:
					finishReason = message.FinishReasonEndTurn
					fr = fantasy.FinishReasonStop
				case llm.FinishReasonToolCalls:
					finishReason = message.FinishReasonToolUse
					fr = fantasy.FinishReasonToolCalls
				default:
					finishReason = message.FinishReasonUnknown
					fr = fantasy.FinishReasonUnknown
				}
				(*currentAssistant).AddFinish(finishReason, "", "")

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
			// Record the current request's context size. Each main-loop
			// step resends the full conversation, so this input token count
			// is the live context window usage the TUI should display
			// (distinct from the cumulative PromptTokens running total).
			updatedSession.ContextTokens = usage.InputTokens + usage.CacheReadTokens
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
					r := a.summarizeRatio
					if r <= 0 {
						r = smallContextWindowRatio
					}
					threshold = int64(float64(cw) * r)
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

	dbgLoopWrite("[loop] STEP step=%d model=%s max_tokens=%d tools=%d messages=%d nudges=%d",
		stepIdx+1, modelID, derefMaxTokens(maxOutputTokens), len(llmTools), len(stepMessages), len(nudges))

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
		if len(stepToolCallOrder) > 0 {
			actedThisRun = true
		}

		lastStep := steps[len(steps)-1]
	dbgLoopWrite("[loop] END step=%d model=%s finish_reason=%q max_tokens=%d text_bytes=%d tool_calls=%d pt=%d ct=%d",
		stepIdx+1, modelID, lastStep.Response.FinishReason, derefMaxTokens(maxOutputTokens), stepText.Len(), len(stepToolCallOrder),
		currentSession.PromptTokens, currentSession.CompletionTokens)
		if lastStep.Response.FinishReason != fantasy.FinishReasonToolCalls {
			// A truncated generation (the model hit its per-response token
			// cap, finish_reason="length") should resume rather than silently
			// end the turn. Local / openai-compat models frequently run with a
			// tiny max_tokens default and hit this during "analyze the project"
			// style tasks. Resume only when the model actually produced output
			// this step, otherwise it is genuinely stuck and we bail out.
			if lastStep.Response.FinishReason == fantasy.FinishReasonLength &&
				(stepText.Len() > 0 || len(stepToolCallOrder) > 0) {
				slog.Warn("agent loop: model hit max_tokens, resuming generation",
					"step", stepIdx+1, "model", modelID,
					"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
				continue
			}
			// Local / small models occasionally emit a fully empty "stop"
			// response (no text AND no tool calls) mid-task instead of a real
			// final answer. Treat it as a transient failure and retry with a
			// nudge rather than silently ending the turn with no output.
			if lastStep.Response.FinishReason == fantasy.FinishReasonStop &&
				stepText.Len() == 0 && len(stepToolCallOrder) == 0 &&
				emptyStopRetries < maxEmptyStopRetries {
				emptyStopRetries++
				dbgLoopWrite("[loop] EMPTY_STOP_RETRY attempt=%d step=%d", emptyStopRetries, stepIdx+1)
				slog.Warn("agent loop: model returned empty stop, retrying with nudge",
					"attempt", emptyStopRetries, "model", modelID, "step", stepIdx+1)
				nudges = []llm.Message{{
					Role:    llm.RoleUser,
					RawText: "You returned an empty response. Continue the task: either call a tool to gather more information, or write your final answer now.",
				}}
				continue
			}
			if lastStep.Response.FinishReason == fantasy.FinishReasonStop &&
				stepText.Len() == 0 && len(stepToolCallOrder) == 0 {
				slog.Warn("agent loop: model repeatedly returned empty stop, ending turn with no output",
					"attempts", emptyStopRetries, "model", modelID, "step", stepIdx+1)
			}
			// Local / small models sometimes "narrate and stop": they return a
			// non-empty finish_reason="stop" with NO tool calls instead of
			// actually executing tools to do the work (a weaker variant of the
			// empty-stop failure mode). If the model has not used any tool at all
			// this run, it is very likely giving up early on a coding task rather
			// than completing it, so nudge it to act. We deliberately do NOT retry
			// when the model acted earlier this run — a stop after real tool use is
			// a legitimate "summarize results" finish, not a failure.
			if !a.disableNarrativeStopRetry &&
				lastStep.Response.FinishReason == fantasy.FinishReasonStop &&
				stepText.Len() > 0 && len(stepToolCallOrder) == 0 &&
				!actedThisRun && narrativeStopRetries < narrativeMax {
				narrativeStopRetries++
				dbgLoopWrite("[loop] NARRATIVE_STOP_RETRY attempt=%d step=%d", narrativeStopRetries, stepIdx+1)
				slog.Warn("agent loop: model returned narrative stop without tools, retrying with nudge",
					"attempt", narrativeStopRetries, "model", modelID, "step", stepIdx+1)
				nudges = []llm.Message{{
					Role:    llm.RoleUser,
					RawText: "You stopped and replied with text but called no tools. As a coding agent you must actually execute tools (read files, search, run shell, edit code) to complete the task — do not just describe what to do. Continue now by calling the appropriate tool.",
				}}
				continue
			}
			if !a.disableNarrativeStopRetry &&
				lastStep.Response.FinishReason == fantasy.FinishReasonStop &&
				stepText.Len() > 0 && len(stepToolCallOrder) == 0 && !actedThisRun {
				slog.Warn("agent loop: model repeatedly returned narrative stop without tools, ending turn",
					"attempts", narrativeStopRetries, "model", modelID, "step", stepIdx+1)
			}
			slog.Info("agent loop: ending turn",
				"finish_reason", lastStep.Response.FinishReason,
				"steps", stepIdx+1, "model", modelID)
			break
		}

		// A productive step clears any pending nudges so they don't accumulate
		// in the (wire-only) request history on subsequent steps.
		nudges = nil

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
			// Tool results become the NEXT request's input, but the last
			// request's usage was measured before they were appended, so the
			// session token estimate undercounts. Fold their size in now so
			// the pre-send guard sees the true next-request size and triggers
			// summarization before overflow.
			currentSession.PromptTokens += approxTokenCount(content)
			continue
			}

		resp, runErr := tool.Run(stepCtx, fantasy.ToolCall{ID: tc.ID, Name: tc.Name, Input: string(tc.Input)})
		if runErr != nil {
			resp = fantasy.NewTextErrorResponse(fmt.Sprintf("tool execution error: %v", runErr))
		}
		// Compress oversized tool results at ingress so a single huge result
		// (e.g. a large grep/view) can never enter history raw and blow the
		// context window. The compressed text replaces the raw content; the
		// original can be re-fetched by re-running the tool if exact data is
		// needed later.
		if !resp.IsError && a.toolResultCompressEnabled {
			thr := a.toolResultCompressThreshold
			if thr <= 0 {
				thr = 8000
			}
			if est := approxTokenCount(resp.Content); est > int64(thr) {
				dbgLoopWrite("[loop] COMPRESS tool=%s raw=%d tokens -> compressing", tc.Name, est)
				if compressed, cErr := a.compressToolResult(genCtx, resp.Content); cErr == nil && compressed != "" {
					resp.Content = fmt.Sprintf("[compressed tool output, ~%d→%d tokens]\n%s",
						est, approxTokenCount(compressed), compressed)
					dbgLoopWrite("[loop] COMPRESS done tool=%s raw=%d -> %d tokens", tc.Name, est, approxTokenCount(compressed))
				} else {
					dbgLoopWrite("[loop] COMPRESS FAILED tool=%s raw=%d err=%v", tc.Name, est, cErr)
				}
			}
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
		// Tool results become the NEXT request's input, but the last request's
		// usage was measured before they were appended, so the session token
		// estimate undercounts. Fold their size in now so the pre-send guard
		// sees the true next-request size and triggers summarization before
		// overflow. (resp.Content is already the final stored form, including
		// any ingress compression, so this matches what the next request sends.)
		currentSession.PromptTokens += approxTokenCount(resp.Content)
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

// buildLLMTools converts the agent's tool catalogue into the OpenAI-compatible
// tool definitions sent over the wire. The local fantasy mirror emits each
// tool's parameters as a flat map (no type/object/properties/required
// wrappers) so ToolInfo stays byte-identical to the original fantasy path.
// OpenAI and most OpenAI-compatible local servers REQUIRE the standard shape
// {"type":"object","properties":{...},"required":[...]}, so we wrap it here.
// Without the "required" array, weak local models treat every parameter as
// optional and emit empty arguments — surfacing as "file_path is required" /
// "missing command" / "prompt is required".
func buildLLMTools(agentTools []fantasy.AgentTool) []llm.Tool {
	llmTools := make([]llm.Tool, 0, len(agentTools))
	for _, t := range agentTools {
		info := t.Info()
		params := info.Parameters
		if params == nil {
			params = map[string]any{}
		}
		wrapped := map[string]any{
			"type":       "object",
			"properties": params,
		}
		if len(info.Required) > 0 {
			wrapped["required"] = info.Required
		}
		schema, err := json.Marshal(wrapped)
		if err != nil {
			schema = []byte("{}")
		}
		llmTools = append(llmTools, llm.Tool{
			Name:        info.Name,
			Description: info.Description,
			InputSchema: schema,
		})
	}
	return llmTools
}
