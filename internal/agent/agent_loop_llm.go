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

	"github.com/admAgent/admAgent/internal/agent/tools"
	"github.com/admAgent/admAgent/internal/llm"
	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/admAgent/admAgent/internal/session"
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

// dbgLoopWrite emits a one-line agentic-loop trace to ~/admAgent_loop.log when
// ADMAGENT_DBG_LOOP is set in the environment. It exists purely for local-model
// debugging ("what did the model actually receive / return?") and is a no-op
// otherwise, so the release binary is completely unaffected.
var (
	dbgLoopFile *os.File
	dbgLoopOnce sync.Once
)

func dbgLoopWrite(format string, args ...any) {
	if os.Getenv("ADMAGENT_DBG_LOOP") == "" {
		return
	}
	dbgLoopOnce.Do(func() {
		home, herr := os.UserHomeDir()
		if herr != nil {
			home = os.TempDir()
		}
		path := filepath.Join(home, "admAgent_loop.log")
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
		stepMessages := make([]llm.Message, 0, len(messages)+3+len(nudges))
		if promptPrefix != "" {
			stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: promptPrefix})
		}
		stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: systemPrompt})

		// ---- Rail 3 auto-recall ----
		// Re-surface compressed-away history relevant to the current user
		// request so the Salience Gate's archived detail is not lost. The query
		// is the latest user message; the recall is recomputed every step and
		// injected as a wire-only system message (never persisted), keeping
		// working memory lean while still giving the model its lost context.
		if recalled := a.recallContextForStep(call.SessionID, messages); recalled != "" {
			stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: recalled})
		}

		stepMessages = append(stepMessages, normalizeMessagesForWire(messages)...)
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
				a.sessions.UpdateRuntimeUsage(genCtx, call.SessionID, updatedSession.ContextTokens, updatedSession.Cost, updatedSession.EstimatedUsage)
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
		// Decide how to handle this step's finish reason.
		//
		// A truncated generation (finish_reason="length") that ALSO produced
		// tool calls must execute those calls before resuming: an assistant
		// message carrying tool_calls must be followed by a tool_result, and
		// resuming without executing leaves a dangling tool_use. The next step
		// would then append a second assistant message, leaving the wire
		// request ending with "2 or more assistant messages at the end of the
		// list" — which the provider rejects with HTTP 400. So for
		// length+tool_calls we fall through to the tool-execution block below
		// and let the loop continue naturally. A length finish with only text
		// is a genuine resume.
		endTurn := false
		switch lastStep.Response.FinishReason {
		case fantasy.FinishReasonToolCalls:
			// Productive step: execute the tool calls below, then continue.
		case fantasy.FinishReasonLength:
			if len(stepToolCallOrder) > 0 {
				slog.Warn("agent loop: model hit max_tokens mid tool call, executing tool calls before resuming",
					"step", stepIdx+1, "model", modelID,
					"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
				// Fall through to tool execution; the loop continues.
			} else if stepText.Len() > 0 {
				slog.Warn("agent loop: model hit max_tokens, resuming generation",
					"step", stepIdx+1, "model", modelID,
					"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
				continue
			} else {
				slog.Warn("agent loop: model hit max_tokens with no output, ending turn",
					"step", stepIdx+1, "model", modelID)
				endTurn = true
			}
		case fantasy.FinishReasonStop:
			// Local / small models occasionally emit a fully empty "stop"
			// response (no text AND no tool calls) mid-task instead of a real
			// final answer. Treat it as a transient failure and retry with a
			// nudge rather than silently ending the turn with no output.
			if stepText.Len() == 0 && len(stepToolCallOrder) == 0 &&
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
			if stepText.Len() == 0 && len(stepToolCallOrder) == 0 {
				slog.Warn("agent loop: model repeatedly returned empty stop, ending turn with no output",
					"attempts", emptyStopRetries, "model", modelID, "step", stepIdx+1)
				endTurn = true
			} else if !a.disableNarrativeStopRetry &&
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
			} else if !a.disableNarrativeStopRetry &&
				stepText.Len() > 0 && len(stepToolCallOrder) == 0 && !actedThisRun {
				slog.Warn("agent loop: model repeatedly returned narrative stop without tools, ending turn",
					"attempts", narrativeStopRetries, "model", modelID, "step", stepIdx+1)
			}
			slog.Info("agent loop: ending turn",
				"finish_reason", lastStep.Response.FinishReason,
				"steps", stepIdx+1, "model", modelID)
			endTurn = true
		default:
			slog.Info("agent loop: ending turn",
				"finish_reason", lastStep.Response.FinishReason,
				"steps", stepIdx+1, "model", modelID)
			endTurn = true
		}
		if endTurn {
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

// recallContextForStep returns a formatted system-message body containing the
// most relevant archived history for the current user request, or "" when
// recall is disabled, no manager is wired, or nothing has been archived yet.
func (a *sessionAgent) recallContextForStep(sessionID string, messages []llm.Message) string {
	if a.disableContextRecall || a.ctxMgr == nil {
		return ""
	}
	q := latestUserQuery(messages)
	if q == "" {
		return ""
	}
	k := a.contextRecallK
	if k <= 0 {
		k = 4
	}
	text := a.ctxMgr.RecallText(sessionID, q, k)
	if text == "" {
		return ""
	}
	return "## Recalled archived history (Rail 3)\n" +
		"The following context was compressed earlier in this session. It may be relevant to the current request; use it if helpful:\n\n" + text
}

// latestUserQuery returns the text of the most recent user-role message in the
// running conversation. That message is the user's actual request and becomes
// the auto-recall query (tool results and assistant turns are ignored so the
// recall stays aligned with the user's intent across multi-step runs).
func latestUserQuery(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != llm.RoleUser {
			continue
		}
		if m.RawText != "" {
			return m.RawText
		}
		return contentText(m.Content)
	}
	return ""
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
			lm := llm.Message{Role: llm.RoleTool, RawText: fantasyToolResultText(m)}
			// The ToolCallID on a tool result message is critical for
			// pairing it with the corresponding assistant tool call.
			// normalizeMessagesForWire uses it to avoid injecting a
			// synthetic "interrupted" result for tool calls that actually
			// completed. fantasyToolResultText discards it, so copy the
			// first ToolResultPart's ToolCallID into the llm.Message.
			for _, p := range m.Content {
				if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok && tr.ToolCallID != "" {
					lm.ToolCallID = tr.ToolCallID
					break
				}
			}
			out = append(out, lm)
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

// normalizeMessagesForWire repairs a conversation so it always satisfies the
// OpenAI-compatible chat protocol before being sent to the provider:
//
//   - Consecutive assistant messages that BOTH carry real content are merged
//     into one. A max_tokens "resume" can otherwise append a second assistant
//     message right after the first, leaving the request ending with "2 or
//     more assistant messages at the end of the list" — which the provider
//     rejects with HTTP 400. Empty assistant turns (e.g. an empty-stop retry)
//     are deliberately left separate so the model still sees them as history.
//   - An assistant message that carries tool calls is always followed by a
//     tool result for each call. Any call with no result (e.g. one produced
//     by a truncated generation that was never executed) gets a synthetic
//     tool result injected so the request is never rejected for a dangling
//     tool_use block.
//
// The repair runs on a copy of the running conversation; the canonical
// session history is untouched.
func normalizeMessagesForWire(msgs []llm.Message) []llm.Message {
	if len(msgs) == 0 {
		return msgs
	}

	// 1. Merge consecutive assistant messages into a single assistant message,
	//    but ONLY when both carry real content. Empty assistant turns (e.g. a
	//    degenerate empty-stop retry) are kept separate on purpose: they are a
	//    truthful part of the running history the model should see, and
	//    collapsing them would change the assistant-turn count that nudges and
	//    some provider mocks rely on.
	merged := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == llm.RoleAssistant && len(merged) > 0 &&
			merged[len(merged)-1].Role == llm.RoleAssistant &&
			messageHasContent(merged[len(merged)-1]) && messageHasContent(m) {
			mergeAssistantInto(&merged[len(merged)-1], m)
			continue
		}
		merged = append(merged, m)
	}

	// 2. Ensure every assistant tool call has a following tool result,
	//    injecting a synthetic result for any that are missing.
	resultIDs := make(map[string]struct{}, len(merged))
	for _, m := range merged {
		if m.Role == llm.RoleTool && m.ToolCallID != "" {
			resultIDs[m.ToolCallID] = struct{}{}
		}
	}

	out := make([]llm.Message, 0, len(merged))
	for i := 0; i < len(merged); i++ {
		m := merged[i]
		out = append(out, m)
		if m.Role != llm.RoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}
		for _, tc := range m.ToolCalls {
			if _, ok := resultIDs[tc.ID]; ok {
				continue
			}
			out = append(out, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: tc.ID,
				RawText:    "Tool call was interrupted and did not produce a result, you may retry this call if the result is still needed.",
			})
			resultIDs[tc.ID] = struct{}{}
		}
	}
	return out
}

// mergeAssistantInto folds a later assistant message into the previous one,
// concatenating text and accumulating tool calls so the two never appear as
// separate consecutive assistant messages on the wire.
func mergeAssistantInto(prev *llm.Message, m llm.Message) {
	if m.RawText != "" {
		if prev.RawText != "" {
			prev.RawText += "\n" + m.RawText
		} else {
			prev.RawText = m.RawText
		}
	} else if len(m.Content) > 0 {
		if prev.RawText != "" {
			prev.RawText += "\n" + contentText(m.Content)
		} else if len(prev.Content) > 0 {
			prev.Content = append(prev.Content, m.Content...)
		} else {
			prev.Content = m.Content
		}
	}
	prev.ToolCalls = append(prev.ToolCalls, m.ToolCalls...)
}

// contentText renders the text parts of a message as a single string.
func contentText(parts []llm.ContentPart) string {
	var sb strings.Builder
	for _, p := range parts {
		if p.Type == llm.PartText {
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

// messageHasContent reports whether an assistant message carries any real
// payload (text, multimodal content, or tool calls). Empty assistant turns
// produced by degenerate empty-stop responses return false.
func messageHasContent(m llm.Message) bool {
	return m.RawText != "" || len(m.ToolCalls) > 0 || len(m.Content) > 0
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
