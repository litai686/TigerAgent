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

const decisionMaxAttempts = 2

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
	turnUsage *turnUsageDelta,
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

	contractPrompt := systemPrompt + "\n\n" + decision.SystemPrompt(spec)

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
	defer func() {
		if result == nil {
			return
		}
		addTurnLoopStats(call.Trace, len(result.Steps), totalText.Len(), 0)
	}()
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
				a.applyTurnStepUsage(call.SessionID, largeModel, &updatedSession, usage, a.openrouterCost(stepResult.ProviderMetadata), estimated, turnUsage)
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
			slog.Warn("Decision turn: provider rejects thinking disable; retrying without the parameter",
				"session", call.SessionID, "model", modelID, "attempt", attempt, "error", streamErr)
			req.ReasoningEffort = ""
			streamErr = client.Stream(genCtx, req, handlers)
		}
		if streamErr != nil {
			a.finishDecisionAttempt(genCtx, currentAssistant)
			if genCtx.Err() != nil {
				return nil, false, genCtx.Err()
			}
			slog.Error("Decision turn: provider request failed",
				"session", call.SessionID, "model", modelID, "mode", spec.Mode,
				"attempt", attempt, "structured_output", structuredOutput, "error", streamErr)
			if structuredOutput && attempt < decisionMaxAttempts && llm.StructuredOutputRejection(streamErr) {
				slog.Warn("Decision turn: provider rejected the request; retrying without response_format",
					"session", call.SessionID, "model", modelID, "attempt", attempt, "error", streamErr)
				structuredOutput = false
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

		stepMessages = append(stepMessages,
			llm.Message{Role: llm.RoleAssistant, RawText: attemptText.String()},
			llm.Message{Role: llm.RoleUser, RawText: decision.RetryPrompt(parseErr)},
		)
		submitted += approxTokenCount(attemptText.String()) + approxTokenCount(decision.RetryPrompt(parseErr))
	}

	return nil, false, fmt.Errorf("invalid decision output after %d attempts: %w", decisionMaxAttempts, lastParseEr)
}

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
