package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/decision"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/session"
)

// decisionMaxAttempts bounds the decision turn: one attempt plus a single
// validation-driven retry. There is deliberately no nudge/step machinery here —
// a decision turn is a single answer, not an agentic loop.
const decisionMaxAttempts = 2

// runDecisionTurn is the server-side decision mode. It is a parallel pipeline
// to runMainLoopWithLLM, not a branch inside it: the main loop keeps its
// empty-stop / narrative-stop / degradation-watchdog recovery untouched, so
// ordinary turns (TUI + desktop chat) run exactly the code they ran before.
//
// The turn reuses the same plumbing as the main loop — history/attachment
// preparation, the message store (which publishes the SSE created/updated
// events itself), the session usage bookkeeping and the run-complete path —
// and owns only what is decision specific:
//
//   - the output contract (appended to the turn's system prompt, never to the
//     user message, so it stays out of history/titles/other clients),
//   - the result validation and its single corrective retry,
//   - the termination rule (a validated result ends the turn).
//
// The signature matches runMainLoopWithLLM so the caller can dispatch on it
// without touching anything downstream of the call site.
func (a *sessionAgent) runDecisionTurn(
	genCtx context.Context,
	call SessionAgentCall,
	largeModel Model,
	systemPrompt string,
	promptPrefix string,
	history []fantasy.Message,
	files []fantasy.FilePart,
	currentAssistant **message.Message,
	currentSession *session.Session,
) (result *fantasy.AgentResult, shouldSummarize bool, retErr error) {
	client := largeModel.Client
	if client == nil {
		return nil, false, fmt.Errorf("llm: model client is nil; cannot run decision turn")
	}
	if call.Decision == nil {
		return nil, false, fmt.Errorf("decision turn requires a decision spec")
	}
	spec := call.Decision.Normalize()
	if err := spec.Validate(); err != nil {
		return nil, false, err
	}

	modelID := largeModel.ModelCfg.Model

	// The contract is local to this turn: a.shared systemPrompt is never mutated.
	contractPrompt := systemPrompt + "\n\n" + decision.SystemPrompt(spec)

	// Seed the wire conversation exactly like the main loop does: prior history
	// plus the current user prompt (with this turn's inline image parts).
	messages := fantasyMessagesToLLM(history, largeModel.ModelInfo.SupportsImages)
	messages = append(messages, a.buildCurrentUserMessage(call, files))

	projectBlock := ""
	if a.ctxMgr != nil {
		projectBlock = a.ctxMgr.ProjectRender()
	}

	var sysBuilder strings.Builder
	appendSys := func(s string) {
		if s == "" {
			return
		}
		if sysBuilder.Len() > 0 {
			sysBuilder.WriteString("\n\n")
		}
		sysBuilder.WriteString(s)
	}
	appendSys(promptPrefix)
	appendSys(contractPrompt)
	appendSys(projectBlock)

	// Same 70% context guard the main loop uses: when the request would not
	// fit, hand the turn back to the caller for summarization instead of
	// sending it. No tool schemas are counted because a decision turn carries
	// no tools.
	submitted := approxTokenCount(promptPrefix) + approxTokenCount(contractPrompt) + approxTokenCount(projectBlock)
	for _, m := range messages {
		submitted += approxTokenCount(m.RawText) + approxTokenCount(contentText(m.Content))
	}
	if cw := int64(largeModel.ModelInfo.ContextWindow); cw != 0 && submitted > a.summarizeLimit(cw) {
		slog.Info("Decision turn: context over limit, deferring to summarize",
			"session", call.SessionID, "model", modelID, "submitted", submitted, "limit", a.summarizeLimit(cw))
		return nil, true, nil
	}

	stepMessages := make([]llm.Message, 0, len(messages)+3)
	if sysBuilder.Len() > 0 {
		stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: sysBuilder.String()})
	}
	stepMessages = append(stepMessages, normalizeMessagesForWire(messages)...)

	var (
		steps       []fantasy.StepResult
		totalText   strings.Builder
		lastParseEr error
	)
	// Report steps/text_bytes on agent.turn.end like the main loop does.
	// text_bytes is the raw streamed text (totalText): the decision payload is
	// stripped from the persisted message, so Content().Text is usually empty.
	defer func() {
		if result == nil {
			return
		}
		addTurnLoopStats(call.Trace, len(result.Steps), totalText.Len(), 0)
	}()
	// max_output_tokens is internal only (never sent): the provider decides
	// how much a decision turn may generate.
	// Structured output is probed per request. It is also dropped for the
	// remaining attempts when the provider rejects it: the llm client's own
	// probe only recognises rejections that name the parameter, so a provider
	// that refuses the request without naming it would otherwise fail the whole
	// turn. The prompt contract still enforces the output shape either way.
	structuredOutput := spec.StructuredOutput == decision.StructuredOutputAuto

	for attempt := 1; attempt <= decisionMaxAttempts; attempt++ {
		assistantMsg, err := a.messages.Create(genCtx, call.SessionID, message.CreateMessageParams{
			Role:     message.Assistant,
			Parts:    []message.ContentPart{},
			Model:    modelID,
			Provider: largeModel.ModelCfg.Provider,
		})
		if err != nil {
			return nil, false, err
		}
		*currentAssistant = &assistantMsg

		var attemptText strings.Builder
		attemptSubmitted := submitted
		req := &llm.Request{
			Model:            modelID,
			Messages:         stepMessages,
			Temperature:      call.Temperature,
			TopP:             call.TopP,
			TopK:             call.TopK,
			FrequencyPenalty: call.FrequencyPenalty,
			PresencePenalty:  call.PresencePenalty,
			// A decision turn must answer with exactly one JSON block and no
			// surrounding prose, so reasoning is disabled here rather than left to
			// the caller's model configuration: that configuration is app-wide
			// state the TUI clients never touch, and a user can re-enable
			// it mid-session. llm.Stream probes the alternative spelling
			// (thinking.disabled) and caches whichever the provider accepts.
			ReasoningEffort: "none",
		}
		// Structured output: ask the provider to constrain the answer to the
		// decision schema. Providers that reject response_format are retried
		// without it by the llm client (cached per base URL + model), leaving
		// the prompt contract as the fallback.
		if structuredOutput {
			req.ResponseFormat = llm.JSONSchemaResponseFormat("agent_decision_result", json.RawMessage(decision.JSONSchema(spec)))
		}
		applyOpenCodeSessionHeader(req, client, call.SessionID)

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
				attemptText.WriteString(text)
				totalText.WriteString(text)
				return a.messages.Update(genCtx, **currentAssistant)
			},
			StepFinish: func(step llm.StepResult) error {
				(*currentAssistant).AddFinish(decisionFinishReason(step.FinishReason), "", "")
				stepResult := fantasy.StepResult{
					Response: fantasy.Response{
						FinishReason: decisionFantasyFinishReason(step.FinishReason),
						Usage: fantasy.Usage{
							InputTokens:  int64(step.Usage.PromptTokens),
							OutputTokens: int64(step.Usage.CompletionTokens),
						},
					},
				}
				steps = append(steps, stepResult)

				// Mirror the main loop's usage bookkeeping so ContextTokens (the
				// anchor the 70% guard reads) stays honest for later turns.
				updatedSession, getErr := a.sessions.Get(genCtx, call.SessionID)
				if getErr != nil {
					return getErr
				}
				usage, estimated := fallbackStepUsage(nil, stepResult)
				if usageIsZero(usage) {
					usage = fantasy.Usage{
						InputTokens:  attemptSubmitted,
						OutputTokens: approxTokenCount(attemptText.String()),
					}
					usage.TotalTokens = usage.InputTokens + usage.OutputTokens
					estimated = true
				}
				updatedSession.ContextTokens = usage.InputTokens + usage.CacheReadTokens
				a.updateSessionUsage(largeModel, &updatedSession, usage, a.openrouterCost(stepResult.ProviderMetadata), estimated)
				*currentSession = updatedSession
				a.sessions.UpdateRuntimeUsage(genCtx, call.SessionID, updatedSession.ContextTokens, updatedSession.Cost, updatedSession.EstimatedUsage)
				return a.messages.Update(genCtx, **currentAssistant)
			},
			Retry: func(err *llm.Error, delaySeconds float64) {
				slog.Warn("Decision turn: provider request failed, retrying", "error", err.Message, "delay", delaySeconds)
			},
		}

		slog.Info("Decision turn request",
			"session", call.SessionID, "model", modelID, "mode", spec.Mode,
			"attempt", attempt, "est_input_tokens", submitted)

		streamErr := client.Stream(genCtx, req, handlers)
		if streamErr != nil && req.ReasoningEffort == "none" && llm.ThinkingModeUnsupported(streamErr) {
			// The provider refused every thinking spelling, so there is no way to
			// disable reasoning through the request body. Continue without the
			// parameter instead of failing the turn: the output contract — not
			// the request field — is what keeps the answer to a single block.
			slog.Warn("Decision turn: provider rejects thinking disable; retrying without the parameter",
				"session", call.SessionID, "model", modelID, "attempt", attempt, "error", streamErr)
			req.ReasoningEffort = ""
			streamErr = client.Stream(genCtx, req, handlers)
		}
		if streamErr != nil {
			// Transport/provider failure: close the assistant message so it never
			// looks half-streamed, then log it — the caller's error path only
			// publishes a generic reason on run_complete, which is far too coarse
			// to diagnose why a decision turn died.
			a.finishDecisionAttempt(genCtx, currentAssistant)
			if genCtx.Err() != nil {
				return nil, false, genCtx.Err()
			}
			slog.Error("Decision turn: provider request failed",
				"session", call.SessionID, "model", modelID, "mode", spec.Mode,
				"attempt", attempt, "structured_output", structuredOutput, "error", streamErr)
			// Self-heal once: drop response_format and retry the same prompt. A
			// provider that rejected it without naming it would otherwise end the
			// turn with a provider error (the caller's retry budget is untouched).
			if structuredOutput && attempt < decisionMaxAttempts && llm.StructuredOutputRejection(streamErr) {
				slog.Warn("Decision turn: provider rejected the request; retrying without response_format",
					"session", call.SessionID, "model", modelID, "attempt", attempt, "error", streamErr)
				structuredOutput = false
				// The rejected attempt produced nothing usable: drop the
				// placeholder message so the session does not keep a blank
				// bubble (mirrors the main loop's empty-message cleanup).
				if (*currentAssistant).Content().Text == "" {
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Decision turn: failed to delete rejected assistant message", "error", delErr)
					}
				}
				continue
			}
			return nil, false, streamErr
		}

		parsed, parseErr := decision.Parse(attemptText.String())
		if parseErr == nil {
			// P2: the result travels as a dedicated part; the assistant text
			// keeps only what the model wrote outside the result block (usually
			// nothing), so no client has to look at a raw JSON blob.
			raw, _ := decision.Payload(attemptText.String())
			remainder := decision.StripResult(attemptText.String())
			(*currentAssistant).SetDecisionResult(decisionPart(parsed, spec, raw), remainder)
			if updateErr := a.messages.Update(genCtx, **currentAssistant); updateErr != nil {
				return nil, false, updateErr
			}
			slog.Info("Decision turn complete",
				"session", call.SessionID, "model", modelID, "mode", spec.Mode,
				"attempt", attempt, "kind", parsed.Kind)
			return decisionResult(steps, remainder), false, nil
		}
		lastParseEr = parseErr
		slog.Warn("Decision turn: output rejected by the contract, retrying",
			"session", call.SessionID, "model", modelID, "mode", spec.Mode,
			"attempt", attempt, "reason", parseErr.Error())

		// Wire-only corrective turn: the model sees what it produced plus the
		// concrete violation. Neither message is persisted.
		stepMessages = append(stepMessages,
			llm.Message{Role: llm.RoleAssistant, RawText: attemptText.String()},
			llm.Message{Role: llm.RoleUser, RawText: decision.RetryPrompt(parseErr)},
		)
		submitted += approxTokenCount(attemptText.String()) + approxTokenCount(decision.RetryPrompt(parseErr))
	}

	return nil, false, fmt.Errorf("invalid decision output after %d attempts: %w", decisionMaxAttempts, lastParseEr)
}

// decisionPart maps a validated result onto the persisted content part.
func decisionPart(res decision.Result, spec decision.Spec, raw string) message.DecisionContent {
	part := message.DecisionContent{
		Kind:   res.Kind,
		Mode:   spec.Mode,
		Reason: res.Reason,
		Raw:    raw,
	}
	switch res.Kind {
	case decision.KindChoice:
		part.Selected = res.Selected
		for _, c := range res.Candidates {
			part.Candidates = append(part.Candidates, message.DecisionCandidate{
				Value:     c.Value,
				Label:     c.Label,
				Rationale: c.Rationale,
			})
		}
	case decision.KindBool:
		value := res.Value
		part.Value = &value
	case decision.KindScore:
		score, min, max := res.Score, res.Min, res.Max
		part.Score = &score
		part.Min = &min
		part.Max = &max
		part.Level = res.Level
	}
	return part
}

// finishDecisionAttempt closes an assistant message whose stream failed, so the
// persisted record is not left unfinished.
func (a *sessionAgent) finishDecisionAttempt(genCtx context.Context, currentAssistant **message.Message) {
	if currentAssistant == nil || *currentAssistant == nil {
		return
	}
	msg := **currentAssistant
	if msg.IsFinished() {
		return
	}
	msg.AddFinish(message.FinishReasonUnknown, "", "")
	if err := a.messages.Update(genCtx, msg); err != nil {
		slog.Warn("Decision turn: failed to close assistant message", "error", err)
	}
}

// decisionResult assembles the fantasy.AgentResult shape the caller expects
// (same fields the main loop fills in).
func decisionResult(steps []fantasy.StepResult, text string) *fantasy.AgentResult {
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
		fantasy.TextContent{Text: text},
	}
	return &fantasy.AgentResult{
		Steps:      steps,
		Response:   lastResponse,
		TotalUsage: totalUsage,
	}
}

func decisionFinishReason(reason llm.FinishReason) message.FinishReason {
	switch reason {
	case llm.FinishReasonLength:
		return message.FinishReasonMaxTokens
	case llm.FinishReasonStop:
		return message.FinishReasonEndTurn
	case llm.FinishReasonToolCalls:
		return message.FinishReasonToolUse
	default:
		return message.FinishReasonUnknown
	}
}

func decisionFantasyFinishReason(reason llm.FinishReason) fantasy.FinishReason {
	switch reason {
	case llm.FinishReasonLength:
		return fantasy.FinishReasonLength
	case llm.FinishReasonStop:
		return fantasy.FinishReasonStop
	case llm.FinishReasonToolCalls:
		return fantasy.FinishReasonToolCalls
	default:
		return fantasy.FinishReasonUnknown
	}
}
