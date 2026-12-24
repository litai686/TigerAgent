package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tigerAgent/tigerAgent/internal/agent/notify"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	railctx "github.com/tigerAgent/tigerAgent/internal/context"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	admlog "github.com/tigerAgent/tigerAgent/internal/log"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
	"github.com/tigerAgent/tigerAgent/internal/session"
	"github.com/tigerAgent/tigerAgent/internal/tokencount"
)

const maxAgentSteps = 1000

const maxEmptyStopRetries = 3

const maxToolCallsPerStepDefault = 8

const toolExecutionTimeout = 10 * time.Minute

func capToolCallOrder(order []string, maxToolCalls int) (kept, dropped []string) {
	if maxToolCalls <= 0 || len(order) <= maxToolCalls {
		return order, nil
	}
	return order[:maxToolCalls], order[maxToolCalls:]
}

func derefMaxTokens(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

var errOutputDegraded = errors.New("agent loop: output degradation detected")

var errStepCap = fmt.Errorf(
	"max_steps_reached: the agent used its entire %d-step budget for this turn "+
		"while still working; the task is likely incomplete; send \"继续\" to resume", maxAgentSteps)

func stepCapError(stepIdx int, loopErr error, summarize bool, ctxErr error) error {
	if stepIdx < maxAgentSteps {
		return nil
	}
	if loopErr != nil || summarize || ctxErr != nil {
		return nil
	}
	return errStepCap
}

const outputDegradationWindowBytes = 2048

const (
	outputDegradationNormWindowRunes      = 80
	outputDegradationNormRecentRunes      = 2048
	outputDegradationNormRepeatMinCount   = 6
	outputDegradationNormMinBufferRunes   = 2048
	outputDegradationNormCheckEveryRunes  = 64
	outputDegradationExactCheckEveryBytes = 512
)

const maxReasoningOverrunRetries = 2

const maxStreamInterruptRetries = 2

const thinkingNotifyInterval = 60 * time.Second

const (
	discardReasoningOverrun  = "discard_reasoning_overrun"
	discardStreamInterrupted = "discard_stream_interrupted"
	discardRepetition        = "discard_repetition"
)

const reasoningOverrunMaxTokens = 120000

func crossTurnAnchorCompensation(messages []llm.Message) int64 {
	var comp int64
	n := len(messages)
	if n == 0 {
		return 0
	}
	comp += approxTokenCount(messages[n-1].RawText) + approxTokenCount(contentText(messages[n-1].Content))
	for i := n - 2; i >= 0; i-- {
		if messages[i].Role == llm.RoleAssistant {
			comp += approxTokenCount(messages[i].RawText) + approxTokenCount(contentText(messages[i].Content))
			break
		}
	}
	return comp
}

func isMutatingToolName(name string) bool {
	switch name {
	case tools.EditToolName, tools.MultiEditToolName, tools.WriteToolName,
		tools.BashToolName, tools.DownloadToolName:
		return true
	}
	return false
}

type outputDegradationDetector struct {
	buf            strings.Builder
	counter        tokencount.Counter
	norm           []rune
	lastExactCheck int
	lastNormCheck  int
	reason         string
	maxTokens      int
}

func (d *outputDegradationDetector) tokens() int {
	return int(d.counter.Tokens())
}

func (d *outputDegradationDetector) feed(chunk string, usable bool) bool {
	if usable {
		d.buf.Reset()
		d.norm = d.norm[:0]
		d.counter.Reset()
		d.lastExactCheck, d.lastNormCheck = 0, 0
		d.reason = ""
		return false
	}
	d.buf.WriteString(chunk)
	for _, r := range chunk {
		d.counter.AddRune(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			d.norm = append(d.norm, unicode.ToLower(r))
		}
	}
	if d.maxTokens > 0 && d.tokens() >= d.maxTokens {
		d.reason = "token_budget"
		return true
	}
	n := d.buf.Len()
	if n >= 2*outputDegradationWindowBytes && n-d.lastExactCheck >= outputDegradationExactCheckEveryBytes {
		d.lastExactCheck = n
		s := d.buf.String()
		win := s[n-outputDegradationWindowBytes:]
		if strings.Contains(s[:n-outputDegradationWindowBytes], win) {
			d.reason = "verbatim_repeat"
			return true
		}
	}
	m := len(d.norm)
	if m >= outputDegradationNormMinBufferRunes && m-d.lastNormCheck >= outputDegradationNormCheckEveryRunes {
		d.lastNormCheck = m
		win := string(d.norm[m-outputDegradationNormWindowRunes:])
		from := m - outputDegradationNormWindowRunes - outputDegradationNormRecentRunes
		if from < 0 {
			from = 0
		}
		if strings.Count(string(d.norm[from:m-outputDegradationNormWindowRunes]), win) >= outputDegradationNormRepeatMinCount-1 {
			d.reason = "normalized_repeat"
			return true
		}
	}
	return false
}

func emitOutputDegraded(trace admlog.Trace, det *outputDegradationDetector, attempt, step, budgetTokens int, modelID, reason, outcome string, textBytes, toolCalls int) {
	admlog.Emit(slog.LevelWarn, "llm.output", "llm.output.degraded", "Output degradation detected", map[string]any{
		"attempt": attempt, "step": step, "model": modelID, "reason": reason, "outcome": outcome,
		"budget_tokens": budgetTokens, "est_output_tokens": det.tokens(),
		"output_bytes": det.buf.Len(), "text_bytes": textBytes, "tool_calls": toolCalls,
	}, trace.With("step", step).With("model", modelID))
}

func applyOpenCodeSessionHeader(req *llm.Request, client llm.ModelRunner, sessionID string) {
	if client == nil || sessionID == "" {
		return
	}
	oc, ok := client.(*llm.Client)
	if !ok {
		return
	}
	name := oc.SessionHeaderName()
	if name == "" {
		return
	}
	if req.Headers == nil {
		req.Headers = map[string]string{}
	}
	req.Headers[name] = sessionID
}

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
	turnUsage *turnUsageDelta,
) (result *fantasy.AgentResult, shouldSummarize bool, retErr error) {
	client := largeModel.Client
	if client == nil {
		return nil, false, fmt.Errorf("llm: model client is nil; cannot run agentic loop")
	}
	modelID := largeModel.ModelCfg.Model

	messages := fantasyMessagesToLLM(history, largeModel.ModelInfo.SupportsImages)
	messages = append(messages, a.buildCurrentUserMessage(call, files))

	llmTools := buildLLMTools(agentTools)
	toolsDigest := toolCatalogueDigest(llmTools)

	if call.summarizeResumes == 0 {
		a.resetRunLoopGuard(call.SessionID)
	}
	noWriteSteps := 0
	noWriteNudged := false
	noWriteNudge2Sent := false
	noWriteFinalNudged := false
	noWriteGraceSteps := 0
	var lastWriteAt time.Time
	var toolBusySinceWrite time.Duration
	var llmBusySinceWrite time.Duration
	wsFingerprint := ""
	wsFingerprintValid := false
	noWriteLimits := resolveNoWriteGuardLimits(a.noWriteNudgeAfter, a.noWriteNudge2After, a.noWriteHardStopAfter, a.noWriteTimeBudget)
	emitNoWriteGuard := func(reason string, step int, workspaceChanged bool) {
		elapsed := time.Duration(0)
		if !lastWriteAt.IsZero() {
			elapsed = time.Since(lastWriteAt)
		}
		idle := elapsed - toolBusySinceWrite - llmBusySinceWrite
		if idle < 0 {
			idle = 0
		}
		level, msg := slog.LevelWarn, "Agent loop no-write guard"
		if reason == "workspace_changed" {
			level, msg = slog.LevelInfo, "Agent loop no-write guard reset after workspace change"
		}
		admlog.Emit(level, "agent.loop", "agent.loop.guard", msg, map[string]any{
			"reason": reason, "no_write_steps": noWriteSteps,
			"nudge_after": noWriteLimits.nudgeAfter, "nudge2_after": noWriteLimits.nudge2After,
			"hard_stop_after":        noWriteLimits.hardStopAfter,
			"time_budget_ms":         noWriteLimits.timeBudget.Milliseconds(),
			"elapsed_since_write_ms": elapsed.Milliseconds(),
			"tool_busy_ms":           toolBusySinceWrite.Milliseconds(),
			"llm_busy_ms":            llmBusySinceWrite.Milliseconds(),
			"idle_since_write_ms":    idle.Milliseconds(),
			"workspace_changed":      workspaceChanged,
			"fingerprint_available":  wsFingerprintValid,
		}, admlog.TraceFromContext(genCtx).With("step", step))
	}
	// pendingJobPolls counts consecutive polls for logs; jobWaitStartedAt
	// bounds blocking waits by wall-clock time; quickJobPolls bounds
	// non-blocking wait=false spins; lastPollCompanion keeps the bash status
	// command of the previous pending poll so a changed command is not
	// exempted as the same wait.
	pendingJobPolls := 0
	quickJobPolls := 0
	jobWaitStartedAt := time.Time{}
	jobPollNudged := false
	lastPollCompanion := ""
	// toolRepeatNudged bounds the warning injected when the same tool input
	// shows up in consecutive steps. It resets when the streak breaks so a
	// later streak gets its own warning.
	toolRepeatNudged := false

	var steps []fantasy.StepResult
	var totalText strings.Builder
	// turnToolCalls counts the tool calls the model emitted in this loop
	// segment (one per distinct call id), reported with the step count and
	// text size on agent.turn.end via the turn-level stats store.
	turnToolCalls := 0
	defer func() {
		addTurnLoopStats(call.Trace, len(steps), totalText.Len(), turnToolCalls)
	}()
	sessionLock := sync.Mutex{}
	sanitizedToolCalls := make(map[string]bool)
	// consecutiveToolFailures tracks, per tool name, how many times it has
	// errored in a row. A single tool failing repeatedly (e.g. web_search
	// timing out) is almost never fixable by retrying, so this drives a
	// nudge-then-hard-stop circuit breaker below.
	consecutiveToolFailures := make(map[string]int)
	// unavailableToolSteps tracks, per non-catalogue tool name, how many
	// consecutive steps the model has asked for it. Kept strictly apart from
	// consecutiveToolFailures: a name that is not in the catalogue fails
	// deterministically, so it must never push a working tool toward the
	// "stop retrying" breaker — and because it is folded step by step
	// (updateUnavailableToolSteps), the nudge it drives stops as soon as the
	// model moves on instead of firing for the rest of the turn.
	unavailableToolSteps := make(map[string]int)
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
	// resumeNudges bounds the "resumed after a compaction, answered with a bare
	// acknowledgement" recovery. A resume is mid-task by construction (the run
	// was interrupted with tool calls pending), so a one-line "OK" is a false
	// finish, not the final answer (field run: a 6-round request did one round,
	// got compacted, then replied "OK" and ended the turn).
	resumeNudges := 0
	const maxResumeNudges = 1
	// Stop with incomplete todos is terminal for WORK: a prose final answer is
	// never turned into another "continue working" retry. Field run 2026-12-16:
	// a 35-minute turn ended 11 times in prose and each stop was answered with
	// another "Reminder #N" nudge (10 total), so users saw a complete final
	// answer followed by more reasoning and tool calls over and over. What a
	// stop may still earn is ONE write-back-only supplement (todoWritebackNudge,
	// below): the model often finishes the last item inside its verification
	// step and then writes the answer without a closing `todos` write-back — the
	// mid-run reminder only fires every todoProgressReminderEvery mutating
	// calls, so a 1-2 call verification never re-triggers it and the panel stays
	// one item short (2026-12-20 session 7726c4db: 4/5 done, "Sync README/docs…"
	// left in_progress; 2026-12-17 adm-business session 673ca1a2: same shape).
	// The supplement may only call `todos` (any other tool call is dropped),
	// runs at most once per turn, and the turn ends right after it — it never
	// asks the model to keep working or to answer again. If the list is still
	// unfinished afterwards, clients surface run_complete.incomplete_todos and
	// the user decides whether to send "继续" (a fresh turn).
	//
	// Mid-run todo progress reminder: the model's only signal about the list is
	// its own earlier `todos` call, so on long turns it silently drops the
	// per-item write-backs and dumps the whole list once at the very end — the
	// panel then shows 0/N for the entire run (tigerAgent.log 2026-11-09 19:40:
	// one `todos` call at step 18, none in the following 83 steps; across the
	// 40 runs of >=20 steps only 12 called `todos` exactly twice, first in the
	// opening steps and last within the final three). Re-surface the live list
	// as a tail-injected wire-only reminder: once at turn start (incomplete
	// items only) and again every todoProgressReminderEvery successful
	// state-mutating calls that did not include a `todos` write-back.
	mutatingSinceTodoUpdate := 0
	const todoProgressReminderEvery = 3
	todoProgressReminders := 0
	const maxTodoProgressReminders = 8
	// Stop-time write-back supplement state (see the comment above).
	// todoWritebackRetried bounds the supplement to one attempt per turn;
	// todoWritebackPending marks the single follow-up step it added;
	// todoWritebackFinal keeps the assistant message that carried the real
	// final answer so RunComplete.MessageID/Text still point at it after the
	// supplement's own (tool-call-only) assistant message replaced
	// *currentAssistant.
	todoWritebackRetried := false
	todoWritebackPending := false
	var todoWritebackFinal *message.Message
	defer func() {
		// Only restore on a clean return: an error path must keep the failing
		// assistant message current so Run attaches the error state to it.
		if retErr == nil && todoWritebackFinal != nil {
			*currentAssistant = todoWritebackFinal
		}
	}()
	actedThisRun := false
	narrativeMax := a.maxNarrativeStopRetries
	if narrativeMax <= 0 {
		narrativeMax = 2
	}
	if toolInCatalogue(agentTools, tools.TodosToolName) {
		nudges = todoStateReminder(currentSession.Todos)
	}
	if call.summarizeResumes == 0 && a.takeToolInputRepetitionStop(call.SessionID) {
		nudges = append(nudges, toolInputRepetitionResumeNudge()...)
	}

	anchoredInput := currentSession.ContextTokens
	if anchoredInput > 0 {
		anchoredInput += crossTurnAnchorCompensation(messages)
	}
	sentMsgLen := len(messages)
	var prevRecall int64

	var recallBlock string
	recallComputedStep := -1
	recallSig := ""

	projectBlock := ""
	if a.ctxMgr != nil {
		projectBlock = a.ctxMgr.ProjectRender()
	}

	reasoningEffort := effectiveReasoningEffort(largeModel)
	reasoningOverrunRetries := 0
	streamInterruptRetries := 0
	var loopErr error

	stepIdx := 0
stepLoop:
	for ; stepIdx < maxAgentSteps; stepIdx++ {
		if err := genCtx.Err(); err != nil {
			return nil, shouldSummarize, err
		}
		var droppedCapNotices []string
		var fold, canceledRunIDs []SessionAgentCall
		if !todoWritebackPending {
			fold, canceledRunIDs = a.drainQueueForStep(call.SessionID)
			a.publishCanceledQueueDrops(canceledRunIDs)
		}
		for _, queued := range fold {
			emitFold(queued, call.Trace)
			if _, createErr := a.createUserMessage(genCtx, queued); createErr != nil {
				return nil, shouldSummarize, createErr
			}
			messages = append(messages, a.wireMessageForFolded(queued))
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
		appendSys(systemPrompt)
		appendSys(projectBlock)

		var committedTokens int64
		sysTokens := approxTokenCount(promptPrefix) + approxTokenCount(systemPrompt) + approxTokenCount(projectBlock)
		toolTokens := toolSchemaTokens(llmTools)
		committedTokens += sysTokens
		for _, m := range messages {
			committedTokens += approxTokenCount(m.RawText) + approxTokenCount(contentText(m.Content))
		}
		for _, n := range nudges {
			committedTokens += approxTokenCount(n.RawText) + approxTokenCount(contentText(n.Content))
		}
		committedTokens += toolTokens
		recallQueries := recallQuerySources(messages)
		sig := strings.Join(recallQueries, "\x00")
		if stepIdx == 0 || len(fold) > 0 ||
			(sig != recallSig && stepIdx-recallComputedStep >= recallRecomputeInterval) {
			recallBlock = a.recallContextForStep(genCtx, call.SessionID, messages, largeModel, committedTokens)
			recallComputedStep, recallSig = stepIdx, sig
		}
		var recalledTokens int64
		if recallBlock != "" {
			recalledTokens = approxTokenCount(recallBlock)
			committedTokens += recalledTokens
		}
		freshTokens := committedTokens
		if anchoredInput > 0 {
			anchoredEstimate := anchoredInput +
				messagesDeltaTokens(messages, sentMsgLen) +
				nudgesTokens(nudges) +
				(recalledTokens - prevRecall)
			if anchoredEstimate > committedTokens {
				committedTokens = anchoredEstimate
			}
		}
		submittedTokens := committedTokens

		stepMessages := make([]llm.Message, 0, len(messages)+2+len(nudges))
		if sysBuilder.Len() > 0 {
			stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: sysBuilder.String()})
		}
		stepMessages = append(stepMessages, normalizeMessagesForWire(messages)...)
		if recallBlock != "" {
			stepMessages = append(stepMessages, llm.Message{Role: llm.RoleUser, RawText: recallBlock})
		}
		stepMessages = append(stepMessages, nudges...)

		if cw := int64(largeModel.ModelInfo.ContextWindow); cw != 0 {
			limit := a.summarizeLimit(cw)
			if committedTokens > limit {
				slog.Debug("Loop guard summarize trigger",
					"step", stepIdx+1, "committed", committedTokens,
					"limit", limit, "cw", cw)
				admlog.Emit(slog.LevelWarn, "context.guard", "context.guard.trip", "Context guard tripped", map[string]any{"committed": committedTokens, "limit": limit, "step": stepIdx + 1}, admlog.TraceFromContext(genCtx).With("step", stepIdx+1))
				shouldSummarize = true
				a.noteGuardTrip(call.SessionID, stepIdx+1)
				break
			}
		}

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
		*currentAssistant = &assistantMsg

		req := &llm.Request{
			Model:            modelID,
			Messages:         stepMessages,
			Tools:            llmTools,
			Temperature:      call.Temperature,
			TopP:             call.TopP,
			TopK:             call.TopK,
			FrequencyPenalty: call.FrequencyPenalty,
			PresencePenalty:  call.PresencePenalty,
			ReasoningEffort:  reasoningEffort,
			Thinking:         effectiveThinking(largeModel),
		}
		applyOpenCodeSessionHeader(req, largeModel.Client, call.SessionID)

		pendingToolCalls := map[string]llm.ToolCall{}
		stepToolCallOrder := []string{}
		var stepText strings.Builder
		totalTextStart := totalText.Len()
		det := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}

		stepStart := time.Now()
		thinkingNotifyAt := stepStart
		notifyThinking := func() {
			if call.NonInteractive || a.notify == nil {
				return
			}
			elapsed := int(time.Since(stepStart).Seconds())
			a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
				SessionID: call.SessionID,
				Type:      notify.TypeAgentThinking,
				Message:   fmt.Sprintf("模型仍在思考… 已持续 %d 秒", elapsed),
			})
		}

		handlers := llm.Handlers{
			ReasoningDelta: func(_ string, text string) error {
				(*currentAssistant).AppendReasoningContent(text)
				if det.feed(text, stepText.Len() > 0 || len(stepToolCallOrder) > 0) {
					return errOutputDegraded
				}
				if stepText.Len() == 0 && len(stepToolCallOrder) == 0 {
					if elapsed := time.Since(stepStart); elapsed >= thinkingNotifyInterval &&
						time.Since(thinkingNotifyAt) >= thinkingNotifyInterval {
						thinkingNotifyAt = time.Now()
						notifyThinking()
					}
				}
				return a.messages.Update(genCtx, **currentAssistant)
			},
			TextDelta: func(_ string, text string) error {
				if len((*currentAssistant).Parts) == 0 {
					text = strings.TrimPrefix(text, "\n")
				}
				(*currentAssistant).AppendContent(text)
				stepText.WriteString(text)
				totalText.WriteString(text)
				if det.feed(text, stepText.Len() > 0 || len(stepToolCallOrder) > 0) {
					return errOutputDegraded
				}
				return a.messages.Update(genCtx, **currentAssistant)
			},
			ToolInputStart: func(id string, toolName string) error {
				tc := message.ToolCall{ID: id, Name: toolName, ProviderExecuted: false, Finished: false}
				(*currentAssistant).AddToolCall(tc)
				if _, ok := pendingToolCalls[id]; !ok {
					pendingToolCalls[id] = llm.ToolCall{ID: id, Name: toolName, Input: json.RawMessage("{}")}
					stepToolCallOrder = append(stepToolCallOrder, id)
					turnToolCalls++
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
					turnToolCalls++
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
							InputTokens:     int64(max(step.Usage.PromptTokens-step.Usage.CachedTokens, 0)),
							OutputTokens:    int64(step.Usage.CompletionTokens),
							CacheReadTokens: int64(step.Usage.CachedTokens),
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
				if usageIsZero(usage) {
					usage = fantasy.Usage{
						InputTokens:  submittedTokens,
						OutputTokens: approxTokenCount(stepText.String()),
					}
					usage.TotalTokens = usage.InputTokens + usage.OutputTokens
					estimated = true
				}
				updatedSession.ContextTokens = usage.InputTokens + usage.CacheReadTokens
				a.applyTurnStepUsage(call.SessionID, largeModel, &updatedSession, usage, a.openrouterCost(stepResult.ProviderMetadata), estimated, turnUsage)
				sessionLock.Unlock()

				*currentSession = updatedSession
				if !estimated {
					a.recordEstimateScale(call.SessionID, freshTokens, updatedSession.ContextTokens)
				}
				a.sessions.UpdateRuntimeUsage(genCtx, call.SessionID, updatedSession.ContextTokens, updatedSession.Cost, updatedSession.EstimatedUsage)
				anchoredInput = updatedSession.ContextTokens
				prevRecall = recalledTokens
				return a.messages.Update(genCtx, **currentAssistant)
			}, Retry: func(err *llm.Error, delaySeconds float64) {
				slog.Warn("Provider request failed, retrying", "error", err.Message, "delay", delaySeconds)
				admlog.Emit(slog.LevelWarn, "llm", "llm.retry", "Provider request retry", map[string]any{
					"attempt": call.Trace.Attempt + 1, "model": modelID, "provider": largeModel.ModelCfg.Provider,
					"status": err.StatusCode, "delay_ms": int64(delaySeconds * 1000),
					"err": admlog.E(classifyProviderCode(err.StatusCode), err.Message),
				}, admlog.TraceFromContext(stepCtx).With("step", stepIdx+1).With("model", modelID))
			},
		}

		sentMsgLen = len(messages)

		prefixSHA := shortDigest(toolsDigest, sysBuilder.String())

		stepStart = time.Now()
		admlog.Emit(slog.LevelInfo, "llm.step", "llm.step.request", "Loop step request", map[string]any{
			"step": stepIdx + 1, "model": modelID, "est_input_tokens": submittedTokens,
			"message_count": len(stepMessages), "tool_count": len(llmTools), "prefix_sha": prefixSHA,
			"max_output_tokens": derefMaxTokens(maxOutputTokens), "tool_tokens": toolTokens, "sys_tokens": sysTokens,
		}, admlog.TraceFromContext(stepCtx).With("step", stepIdx+1).With("model", modelID))

		stepsBefore := len(steps)
		streamStartedAt := time.Now()
		err = client.Stream(stepCtx, req, handlers)
		llmBusySinceWrite += time.Since(streamStartedAt)
		if err != nil {
			if ctxErr := genCtx.Err(); ctxErr != nil {
				return nil, shouldSummarize, ctxErr
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, shouldSummarize, err
			}
			if errors.Is(err, errOutputDegraded) {
				if *currentAssistant != nil {
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Agent loop: failed to delete degraded assistant message", "error", delErr)
					}
					*currentAssistant = nil
				}
				if reasoningOverrunRetries < maxReasoningOverrunRetries {
					reasoningOverrunRetries++
					a.notifyDiscard(call, discardReasoningOverrun)
					slog.Warn("Agent loop: detected output degradation, retrying with nudge",
						"attempt", reasoningOverrunRetries,
						"step", stepIdx+1, "model", modelID,
						"reason", det.reason,
						"reasoning_effort", reasoningEffort,
						"budget_tokens", det.maxTokens,
						"est_output_tokens", det.tokens(),
						"output_bytes", det.buf.Len(),
						"text_bytes", stepText.Len(),
						"tool_calls", len(stepToolCallOrder))
					emitOutputDegraded(admlog.TraceFromContext(stepCtx), det, reasoningOverrunRetries, stepIdx+1, det.maxTokens, modelID, det.reason, "retrying", stepText.Len(), len(stepToolCallOrder))
					nudges = reasoningOverrunNudge()
					continue
				}
				slog.Warn("Agent loop: detected output degradation, ending turn",
					"attempts", reasoningOverrunRetries,
					"step", stepIdx+1, "model", modelID,
					"reason", det.reason,
					"reasoning_effort", reasoningEffort,
					"budget_tokens", det.maxTokens,
					"est_output_tokens", det.tokens(),
					"output_bytes", det.buf.Len(),
					"text_bytes", stepText.Len(),
					"tool_calls", len(stepToolCallOrder))
				emitOutputDegraded(admlog.TraceFromContext(stepCtx), det, reasoningOverrunRetries, stepIdx+1, det.maxTokens, modelID, det.reason, "ending_turn", stepText.Len(), len(stepToolCallOrder))
				loopErr = fmt.Errorf("model output degradation: the model kept streaming reasoning without producing any text or tool call after %d attempt(s); the task is left incomplete", reasoningOverrunRetries+1)
				break stepLoop
			}
			if errors.Is(err, llm.ErrStreamInterrupted) {
				admlog.Emit(slog.LevelWarn, "llm.stream", "llm.stream.interrupted", "LLM stream interrupted", map[string]any{"attempt": call.Trace.Attempt + 1, "step": stepIdx + 1, "model": modelID, "err": admlog.E("provider_stream_interrupted", err.Error())}, admlog.TraceFromContext(stepCtx).With("step", stepIdx+1).With("model", modelID))
				if *currentAssistant != nil {
					cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(genCtx), 5*time.Second)
					delErr := a.messages.Delete(cleanupCtx, (*currentAssistant).ID)
					cleanupCancel()
					if delErr != nil {
						slog.Warn("Agent loop: failed to delete interrupted assistant message", "error", delErr)
					}
					*currentAssistant = nil
				}
				if streamInterruptRetries < maxStreamInterruptRetries {
					streamInterruptRetries++
					a.notifyDiscard(call, discardStreamInterrupted)
					slog.Warn("Agent loop: stream interrupted, retrying step",
						"attempt", streamInterruptRetries,
						"step", stepIdx+1, "model", modelID, "error", err.Error())
					select {
					case <-genCtx.Done():
						return nil, shouldSummarize, genCtx.Err()
					case <-time.After(time.Duration(streamInterruptRetries) * time.Second):
					}
					continue
				}
				slog.Warn("Agent loop: stream interrupted, ending turn",
					"attempts", streamInterruptRetries,
					"step", stepIdx+1, "model", modelID, "error", err.Error())
				return nil, shouldSummarize, err
			}
			if isContextOverflowError(err) {
				slog.Warn("Agent loop: provider rejected request as context overflow; forcing summarization and retry",
					"step", stepIdx+1, "model", modelID, "error", err.Error())
				if *currentAssistant != nil {
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Agent loop: failed to delete overflow assistant message", "error", delErr)
					}
					*currentAssistant = nil
				}
				shouldSummarize = true
				return nil, shouldSummarize, nil
			}
			return nil, shouldSummarize, err
		}

		maxToolCalls := a.maxToolCallsPerStep
		if maxToolCalls <= 0 {
			maxToolCalls = maxToolCallsPerStepDefault
		}
		if len(stepToolCallOrder) > maxToolCalls {
			kept, dropped := capToolCallOrder(stepToolCallOrder, maxToolCalls)
			stepToolCallOrder = kept
			slog.Warn("Agent loop: capping tool calls per step to avoid output truncation",
				"step", stepIdx+1, "model", modelID,
				"had", len(kept)+len(dropped), "capped_to", maxToolCalls)
			if *currentAssistant != nil {
				keep := make(map[string]struct{}, len(stepToolCallOrder))
				for _, id := range stepToolCallOrder {
					keep[id] = struct{}{}
				}
				all := (*currentAssistant).ToolCalls()
				filtered := make([]message.ToolCall, 0, len(stepToolCallOrder))
				for _, tc := range all {
					if _, ok := keep[tc.ID]; ok {
						filtered = append(filtered, tc)
					}
				}
				(*currentAssistant).SetToolCalls(filtered)
				if updateErr := a.messages.Update(genCtx, **currentAssistant); updateErr != nil {
					slog.Warn("Agent loop: failed to persist capped assistant message", "error", updateErr)
				}
			}
			for _, id := range dropped {
				tc := pendingToolCalls[id]
				droppedCapNotices = append(droppedCapNotices, describeDroppedToolCall(tc.Name, tc.Input))
				tr := admlog.TraceFromContext(genCtx).With("step", stepIdx+1).With("tool_call", id)
				finishRejectedTool(tr, tc.Name, "dropped_cap", len(tc.Input))
				delete(pendingToolCalls, id)
				delete(sanitizedToolCalls, id)
			}
		}

		if todoWritebackPending && len(stepToolCallOrder) > 0 {
			kept := make([]string, 0, len(stepToolCallOrder))
			var dropped []string
			for _, id := range stepToolCallOrder {
				if pendingToolCalls[id].Name == tools.TodosToolName {
					kept = append(kept, id)
				} else {
					dropped = append(dropped, id)
				}
			}
			if len(dropped) > 0 {
				stepToolCallOrder = kept
				if *currentAssistant != nil {
					keep := make(map[string]struct{}, len(kept))
					for _, id := range kept {
						keep[id] = struct{}{}
					}
					filtered := make([]message.ToolCall, 0, len(kept))
					for _, tc := range (*currentAssistant).ToolCalls() {
						if _, ok := keep[tc.ID]; ok {
							filtered = append(filtered, tc)
						}
					}
					(*currentAssistant).SetToolCalls(filtered)
					if updateErr := a.messages.Update(genCtx, **currentAssistant); updateErr != nil {
						slog.Warn("Agent loop: failed to persist todo write-back assistant message", "error", updateErr)
					}
				}
				for _, id := range dropped {
					tc := pendingToolCalls[id]
					tr := admlog.TraceFromContext(genCtx).With("step", stepIdx+1).With("tool_call", id)
					finishRejectedTool(tr, tc.Name, "dropped_todo_writeback", len(tc.Input))
					delete(pendingToolCalls, id)
					delete(sanitizedToolCalls, id)
				}
				if len(kept) == 0 && stepText.Len() == 0 && *currentAssistant != nil {
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Agent loop: failed to delete empty todo write-back assistant message", "error", delErr)
					} else {
						*currentAssistant = nil
					}
				}
				slog.Info("Agent loop: dropped non-todos tool calls from the todo write-back supplement",
					"step", stepIdx+1, "kept", len(kept), "dropped", len(dropped))
			}
		}

		if len(steps) == stepsBefore && len(stepToolCallOrder) > 0 && *currentAssistant != nil {
			finished := make(map[string]struct{}, len(stepToolCallOrder))
			for _, tc := range (*currentAssistant).ToolCalls() {
				if tc.Finished {
					finished[tc.ID] = struct{}{}
				}
			}
			kept := stepToolCallOrder[:0]
			keptCalls := make([]message.ToolCall, 0, len(finished))
			for _, id := range stepToolCallOrder {
				if _, ok := finished[id]; ok {
					kept = append(kept, id)
					for _, tc := range (*currentAssistant).ToolCalls() {
						if tc.ID == id {
							keptCalls = append(keptCalls, tc)
							break
						}
					}
					continue
				}
				delete(pendingToolCalls, id)
				delete(sanitizedToolCalls, id)
			}
			stepToolCallOrder = kept
			(*currentAssistant).SetToolCalls(keptCalls)
			if len(stepToolCallOrder) > 0 {
				(*currentAssistant).AddFinish(message.FinishReasonToolUse, "", "")
				steps = append(steps, fantasy.StepResult{Response: fantasy.Response{FinishReason: fantasy.FinishReasonToolCalls}})
				slog.Warn("Agent loop: stream omitted StepFinish; executing complete tool calls",
					"step", stepIdx+1, "model", modelID, "tool_calls", len(stepToolCallOrder))
			}
			if updErr := a.messages.Update(genCtx, **currentAssistant); updErr != nil {
				return nil, shouldSummarize, updErr
			}
		}

		assistantLLM := llm.Message{Role: llm.RoleAssistant}
		if stepText.Len() > 0 {
			assistantLLM.RawText = stepText.String()
		}
		if *currentAssistant != nil {
			assistantLLM.Reasoning = (*currentAssistant).ReasoningContent().Thinking
		}
		for _, id := range stepToolCallOrder {
			assistantLLM.ToolCalls = append(assistantLLM.ToolCalls, pendingToolCalls[id])
		}
		messages = append(messages, assistantLLM)
		if len(stepToolCallOrder) > 0 {
			actedThisRun = true
		}

		if len(steps) == stepsBefore {
			slog.Warn("Agent loop: stream produced no step result, ending turn",
				"step", stepIdx+1, "model", modelID,
				"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
			if *currentAssistant != nil {
				if stepText.Len() == 0 && len(stepToolCallOrder) == 0 {
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Agent loop: failed to delete empty assistant message", "error", delErr)
					}
					*currentAssistant = nil
				} else {
					(*currentAssistant).AddFinish(message.FinishReasonUnknown, "", "")
					if updErr := a.messages.Update(genCtx, **currentAssistant); updErr != nil {
						slog.Warn("Agent loop: failed to finalize assistant message", "error", updErr)
					}
				}
			}
			break stepLoop
		}

		lastStep := steps[len(steps)-1]
		stepToolNames := make([]string, 0, len(stepToolCallOrder))
		for _, id := range stepToolCallOrder {
			stepToolNames = append(stepToolNames, pendingToolCalls[id].Name)
		}
		reasoningBytes := 0
		if *currentAssistant != nil {
			reasoningBytes = len((*currentAssistant).ReasoningContent().String())
		}
		admlog.Emit(slog.LevelInfo, "llm.step", "llm.step.response", "Loop step response", map[string]any{
			"step": stepIdx + 1, "model": modelID, "finish_reason": lastStep.Response.FinishReason,
			"prompt_tokens": lastStep.Response.Usage.InputTokens + lastStep.Response.Usage.CacheReadTokens,
			"input_tokens":  lastStep.Response.Usage.InputTokens, "cache_read_tokens": lastStep.Response.Usage.CacheReadTokens,
			"cache_write_tokens": lastStep.Response.Usage.CacheCreationTokens, "cache_hit_pct": cacheHitPercent(lastStep.Response.Usage),
			"output_tokens": lastStep.Response.Usage.OutputTokens, "reasoning_bytes": reasoningBytes,
			"text_bytes": stepText.Len(), "tool_calls": len(stepToolCallOrder), "tools_called": stepToolNames,
			"dur_ms": time.Since(stepStart).Milliseconds(),
		}, admlog.TraceFromContext(stepCtx).With("step", stepIdx+1).With("model", modelID))

		stepCalls := make([]llm.ToolCall, 0, len(stepToolCallOrder))
		for _, id := range stepToolCallOrder {
			stepCalls = append(stepCalls, pendingToolCalls[id])
		}
		if !allJobOutputCalls(stepCalls) {
			reasoningText := ""
			if *currentAssistant != nil {
				reasoningText = (*currentAssistant).ReasoningContent().String()
			}
			assistantSig := assistantOutputSignature(reasoningText, stepText.String())
			if n := a.recordAssistantSignature(call.SessionID, assistantSig); n >= 2 {
				if *currentAssistant != nil {
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Agent loop: failed to delete repeated assistant message", "error", delErr)
					}
				}
				*currentAssistant = nil
				if n := len(messages); n > 0 && messages[n-1].Role == llm.RoleAssistant {
					messages = messages[:n-1]
				}
				truncateTextBuilder(&totalText, totalTextStart)
				a.dropLastAssistantSignature(call.SessionID)
				a.notifyDiscard(call, discardRepetition)

				switch a.nextDegradationCorrection(call.SessionID) {
				case degradationCorrectionNudge:
					slog.Warn("Agent loop: repeated assistant output, discarding the step and retrying with a correction",
						"session", call.SessionID, "step", stepIdx+1, "sig", assistantSig[:12])
					nudges = repetitionCorrectionNudge()
					continue
				case degradationCorrectionCompact:
					slog.Warn("Agent loop: repeated assistant output after the correction, forcing a compaction",
						"session", call.SessionID, "step", stepIdx+1, "sig", assistantSig[:12])
					shouldSummarize = true
					break stepLoop
				default:
					slog.Warn("Agent loop: repeated assistant output after correction and compaction, ending turn",
						"session", call.SessionID, "step", stepIdx+1, "sig", assistantSig[:12])
					loopErr = fmt.Errorf("model output degradation: the model repeated the same output after a correction retry and a context compaction; ending the turn to stop the loop")
					break stepLoop
				}
			}
		}

		endTurn := false
		switch lastStep.Response.FinishReason {
		case fantasy.FinishReasonToolCalls:
		case fantasy.FinishReasonLength:
			if len(stepToolCallOrder) > 0 {
				slog.Warn("Agent loop: model hit max_tokens mid tool call, executing tool calls before resuming",
					"step", stepIdx+1, "model", modelID,
					"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
			} else if stepText.Len() > 0 {
				slog.Warn("Agent loop: model hit max_tokens, resuming generation",
					"step", stepIdx+1, "model", modelID,
					"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
				continue
			} else if reasoningOverrunRetries < maxReasoningOverrunRetries {
				reasoningOverrunRetries++
				messages = messages[:len(messages)-1]
				a.notifyDiscard(call, discardReasoningOverrun)
				if *currentAssistant != nil {
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Agent loop: failed to delete reasoning-only assistant message", "error", delErr)
					}
					*currentAssistant = nil
				}
				slog.Warn("Agent loop: model hit max_tokens with no output, retrying with nudge",
					"attempt", reasoningOverrunRetries, "model", modelID,
					"step", stepIdx+1, "reason", "max_tokens_reasoning", "reasoning_effort", reasoningEffort)
				emitOutputDegraded(admlog.TraceFromContext(stepCtx), det, reasoningOverrunRetries, stepIdx+1, int(derefMaxTokens(maxOutputTokens)), modelID, "max_tokens_reasoning", "retrying", stepText.Len(), len(stepToolCallOrder))
				nudges = reasoningOverrunNudge()
				continue
			} else {
				slog.Warn("Agent loop: model hit max_tokens with no output, ending turn",
					"attempts", reasoningOverrunRetries,
					"step", stepIdx+1, "model", modelID,
					"reason", "max_tokens_reasoning", "reasoning_effort", reasoningEffort)
				emitOutputDegraded(admlog.TraceFromContext(stepCtx), det, reasoningOverrunRetries, stepIdx+1, int(derefMaxTokens(maxOutputTokens)), modelID, "max_tokens_reasoning", "ending_turn", stepText.Len(), len(stepToolCallOrder))
				loopErr = fmt.Errorf("model consumed its entire output budget without producing any text or tool call after %d attempt(s); the task is left incomplete", reasoningOverrunRetries+1)
				endTurn = true
			}
		case fantasy.FinishReasonStop:
			if todoWritebackPending {
				todoWritebackPending = false
				slog.Info("Agent loop: todo write-back supplement answered without todos, ending turn",
					"step", stepIdx+1, "text_bytes", stepText.Len())
				endTurn = true
				break
			}
			if stepText.Len() == 0 && len(stepToolCallOrder) == 0 &&
				emptyStopRetries < maxEmptyStopRetries {
				emptyStopRetries++
				slog.Debug("Loop empty stop retry", "attempt", emptyStopRetries, "step", stepIdx+1)
				slog.Warn("Agent loop: model returned empty stop, retrying with nudge",
					"attempt", emptyStopRetries, "model", modelID, "step", stepIdx+1)
				nudges = emptyStopNudge()
				continue
			}
			if !todoWritebackRetried && actedThisRun &&
				stepText.Len() > 0 && len(stepToolCallOrder) == 0 &&
				session.HasIncompleteTodos(currentSession.Todos) &&
				toolInCatalogue(agentTools, tools.TodosToolName) &&
				stepIdx+1 < maxAgentSteps {
				todoWritebackRetried = true
				todoWritebackPending = true
				todoWritebackFinal = *currentAssistant
				nudges = todoWritebackNudge(currentSession.Todos)
				slog.Info("Agent loop: stop with incomplete todos, requesting one-time todo write-back",
					"model", modelID, "step", stepIdx+1,
					"total_todos", len(currentSession.Todos),
					"incomplete_count", session.CountIncompleteTodos(currentSession.Todos))
				continue
			}
			if stepText.Len() == 0 && len(stepToolCallOrder) == 0 {
				slog.Warn("Agent loop: model repeatedly returned empty stop, ending turn with no output",
					"attempts", emptyStopRetries, "model", modelID, "step", stepIdx+1)
				endTurn = true
			} else if call.summarizeResumes > 0 && !actedThisRun && resumeNudges < maxResumeNudges &&
				isBareAcknowledgement(stepText.String()) {
				resumeNudges++
				slog.Warn("Agent loop: resumed after compaction stopped at an acknowledgement, nudging to continue",
					"attempt", resumeNudges, "model", modelID, "step", stepIdx+1)
				nudges = resumeContinuationNudge()
				continue
			} else if !isLikelyCodingTask(call.Prompt) {
				slog.Info("Agent loop: ending turn with narrative answer for non-coding prompt",
					"model", modelID, "step", stepIdx+1)
				endTurn = true
			} else if !a.disableNarrativeStopRetry &&
				stepText.Len() > 0 && len(stepToolCallOrder) == 0 &&
				!actedThisRun && narrativeStopRetries < narrativeMax {
				narrativeStopRetries++
				slog.Debug("Loop narrative stop retry", "attempt", narrativeStopRetries, "step", stepIdx+1)
				slog.Warn("Agent loop: model returned narrative stop without tools, retrying with nudge",
					"attempt", narrativeStopRetries, "model", modelID, "step", stepIdx+1)
				nudges = narrativeStopNudge()
				continue
			} else if !a.disableNarrativeStopRetry &&
				stepText.Len() > 0 && len(stepToolCallOrder) == 0 && !actedThisRun {
				slog.Warn("Agent loop: model repeatedly returned narrative stop without tools, ending turn",
					"attempts", narrativeStopRetries, "model", modelID, "step", stepIdx+1)
			}
			if session.HasIncompleteTodos(currentSession.Todos) {
				slog.Warn("Agent loop: ending turn with incomplete todos",
					"model", modelID, "step", stepIdx+1,
					"total_todos", len(currentSession.Todos),
					"incomplete_count", session.CountIncompleteTodos(currentSession.Todos))
			}
			slog.Info("Agent loop: ending turn",
				"finish_reason", lastStep.Response.FinishReason,
				"steps", stepIdx+1, "model", modelID)
			endTurn = true
		default:
			slog.Info("Agent loop: ending turn",
				"finish_reason", lastStep.Response.FinishReason,
				"steps", stepIdx+1, "model", modelID)
			endTurn = true
		}
		if endTurn {
			break
		}

		nudges = nil
		if len(droppedCapNotices) > 0 {
			nudges = append(nudges, droppedToolCallsNudge(len(stepToolCallOrder), droppedCapNotices)...)
			droppedCapNotices = nil
		}

		toolExecStart := time.Now()
		stopTurn := false
		var stepToolOutTokens int64
		stepRC := fantasy.ResponseContent{}
		unavailableThisStep := make(map[string]int)
		stepUsedTools := make(map[string]struct{})
		stepMadeProgress := false
		stepWrote := false
		stepMutatedNonWrite := false
		resolvedCalls := make([]resolvedToolCall, 0, len(stepToolCallOrder))
		for _, id := range stepToolCallOrder {
			tc := pendingToolCalls[id]
			tool := findToolByName(agentTools, tc.Name)
			toolName := tc.Name
			aliased := false
			if tool == nil {
				if aliasTool, canonical := resolveToolAlias(agentTools, tc.Name); aliasTool != nil {
					tool, toolName, aliased = aliasTool, canonical, true
					slog.Info("Loop tool alias applied",
						"step", stepIdx+1, "called", tc.Name, "mapped_to", canonical)
				}
			}
			resolvedCalls = append(resolvedCalls, resolvedToolCall{
				id: id, tc: tc, tool: tool, toolName: toolName, aliased: aliased,
			})
		}
		execResults := make([]*toolExecResult, len(resolvedCalls))
		for i := 0; i < len(resolvedCalls); {
			if resolvedCalls[i].tool == nil || !parallelSafeTools[resolvedCalls[i].toolName] {
				if resolvedCalls[i].tool != nil {
					execResults[i] = a.executeToolCall(genCtx, stepCtx, stepIdx, largeModel, resolvedCalls[i])
				}
				i++
				continue
			}
			j := i
			for j < len(resolvedCalls) && resolvedCalls[j].tool != nil && parallelSafeTools[resolvedCalls[j].toolName] {
				j++
			}
			if j-i == 1 {
				execResults[i] = a.executeToolCall(genCtx, stepCtx, stepIdx, largeModel, resolvedCalls[i])
			} else {
				sem := make(chan struct{}, maxParallelToolCalls)
				var wg sync.WaitGroup
				for k := i; k < j; k++ {
					wg.Add(1)
					go func(pos int, rc resolvedToolCall) {
						defer wg.Done()
						sem <- struct{}{}
						defer func() { <-sem }()
						execResults[pos] = a.executeToolCall(genCtx, stepCtx, stepIdx, largeModel, rc)
					}(k, resolvedCalls[k])
				}
				wg.Wait()
			}
			i = j
		}
		for pos, rc := range resolvedCalls {
			tc := rc.tc
			if rc.tool == nil {
				logTr := admlog.TraceFromContext(genCtx).With("step", stepIdx+1).With("tool_call", tc.ID)
				reason := "not_found"
				if sanitizedToolCalls[tc.ID] {
					reason = "invalid_input"
				}
				finishRejectedTool(logTr, tc.Name, reason, len(tc.Input))
				content := "Tool not found: " + tc.Name + ". This tool is not available in this session, and retrying will not make it appear. Do not call it again — use only the tools currently provided to you, or reply in plain text with your findings/plan based on what you already have."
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
				outTokens := approxTokenCount(content)
				stepToolOutTokens += outTokens
				slog.Info("Loop tool result",
					"step", stepIdx+1, "tool", tc.Name,
					"input_bytes", len(tc.Input),
					"tool_result_tokens", outTokens,
					"error", true, "note", "tool not found")
				unavailableThisStep[tc.Name]++
				stepRC = append(
					stepRC,
					fantasy.ToolCallContent{ToolCallID: tc.ID, ToolName: tc.Name, Input: string(tc.Input)},
					fantasy.ToolResultContent{
						ToolCallID: tc.ID, ToolName: tc.Name,
						Result: fantasy.ToolResultOutputContentError{Error: errors.New(content)},
					},
				)
				continue
			}

			res := execResults[pos]
			if res.runErr != nil {
				if errors.Is(res.runErr, context.Canceled) || errors.Is(res.runErr, context.DeadlineExceeded) {
					if cerr := genCtx.Err(); cerr != nil {
						return nil, shouldSummarize, cerr
					}
				}
				res.resp = fantasy.NewTextErrorResponse(fmt.Sprintf("tool execution error: %v", res.runErr))
			}
			resp := res.resp
			toolName := rc.toolName
			stepUsedTools[toolName] = struct{}{}
			if sanitizedToolCalls[tc.ID] {
				resp.Content = "Tool call failed: arguments were not valid JSON. Please check your tool call format and try again."
				resp.IsError = true
			}
			if resp.StopTurn {
				stopTurn = true
			}
			outTokens := approxTokenCount(resp.Content)
			stepToolOutTokens += outTokens
			if resp.IsError {
				if countsAsToolFailure(toolName, resp.Content) {
					consecutiveToolFailures[toolName]++
				} else {
					consecutiveToolFailures[toolName] = 0
				}
			} else {
				consecutiveToolFailures[toolName] = 0
				stepMadeProgress = true
				if isWriteToolName(toolName) {
					stepWrote = true
				}
				if isMutatingToolName(toolName) && !isWriteToolName(toolName) {
					stepMutatedNonWrite = true
				}
				if toolName == tools.TodosToolName {
					mutatingSinceTodoUpdate = 0
				} else if isMutatingToolName(toolName) {
					mutatingSinceTodoUpdate++
				}
			}
			var out fantasy.ToolResultOutputContent
			if resp.IsError {
				out = fantasy.ToolResultOutputContentError{Error: errors.New(resp.Content)}
			} else {
				out = fantasy.ToolResultOutputContentText{Text: resp.Content}
			}
			stepRC = append(
				stepRC,
				fantasy.ToolCallContent{ToolCallID: tc.ID, ToolName: tc.Name, Input: string(tc.Input)},
				fantasy.ToolResultContent{ToolCallID: tc.ID, ToolName: tc.Name, Result: out},
			)
			durMs := res.durMs
			logArgs := []any{
				"step", stepIdx + 1, "tool", tc.Name,
				"input_bytes", len(tc.Input),
				"tool_result_tokens", outTokens,
				"error", resp.IsError,
				"dur_ms", durMs,
			}
			if kind := toolResultErrorKind(resp, durMs); kind != "" {
				logArgs = append(logArgs, "error_kind", kind, "error_hash", admlog.Hash(resp.Content))
			}
			if res.compressed {
				logArgs = append(logArgs, "compressed", true, "raw_tokens", res.rawTokens)
			}
			slog.Info("Loop tool result", logArgs...)
			tr := toolResponseToToolResult(resp, tc.ID, tc.Name)
			if _, createErr := a.messages.Create(genCtx, call.SessionID, message.CreateMessageParams{
				Role:  message.Tool,
				Parts: []message.ContentPart{tr},
			}); createErr != nil {
				return nil, shouldSummarize, createErr
			}
			messages = append(messages, toolResultWireMessages(resp, tc.ID, largeModel.ModelInfo.SupportsImages)...)
		}

		if len(stepToolCallOrder) > 0 {
			slog.Info("Loop step tools done",
				"step", stepIdx+1,
				"tools_run", len(stepToolCallOrder),
				"tool_result_tokens_total", stepToolOutTokens)
		}

		if todoWritebackPending {
			todoWritebackPending = false
			if refreshed, getErr := a.sessions.Get(genCtx, call.SessionID); getErr == nil {
				currentSession.Todos = refreshed.Todos
			}
			slog.Info("Agent loop: todo write-back supplement finished, ending turn",
				"step", stepIdx+1,
				"total_todos", len(currentSession.Todos),
				"incomplete_count", session.CountIncompleteTodos(currentSession.Todos))
			break
		}

		if stopTurn {
			break
		}
		toolExecDuration := time.Since(toolExecStart)
		if len(stepToolCallOrder) > 0 {
			toolBusySinceWrite += toolExecDuration
		}

		pendingPoll := false
		pollCompanion := ""
		if len(stepToolCallOrder) > 0 {
			pendingPoll, pollCompanion = isPendingJobPoll(stepRC)
		}
		pendingPollExempt := pendingPoll && (pendingJobPolls == 0 || pollCompanion == lastPollCompanion)
		if pendingPoll {
			if jobWaitStartedAt.IsZero() {
				jobWaitStartedAt = time.Now()
			}
			pendingJobPolls++
			lastPollCompanion = pollCompanion
			if jobPollUsesWait(stepRC) {
				quickJobPolls = 0
			} else {
				quickJobPolls++
				if quickJobPolls >= jobPollQuickMaxSteps {
					slog.Warn("Agent loop: model quick-polled a background job too many times, ending turn",
						"session", call.SessionID, "step", stepIdx+1, "polls", quickJobPolls)
					loopErr = fmt.Errorf("job_wait_guard: the model polled a still-running background job %d consecutive times without wait=true; ending the turn so it cannot spin", quickJobPolls)
					break
				}
				if quickJobPolls >= jobPollQuickNudgeAfter && !jobPollNudged {
					jobPollNudged = true
					nudges = append(nudges, jobPollWaitNudge()...)
					slog.Warn("Agent loop: model is quick-polling a background job, nudging it to wait",
						"session", call.SessionID, "step", stepIdx+1, "polls", quickJobPolls)
				}
			}
			if a.jobWaitTimeBudget > 0 {
				waited := time.Since(jobWaitStartedAt)
				if waited > a.jobWaitTimeBudget {
					slog.Warn("Agent loop: background job still running past the wait budget, ending turn",
						"session", call.SessionID, "step", stepIdx+1, "polls", pendingJobPolls,
						"waited", waited.Round(time.Second).String(), "budget", a.jobWaitTimeBudget.String())
					loopErr = fmt.Errorf("job_wait_guard: the model has waited on a still-running background job for %s (budget %s); ending the turn so it cannot wait forever", waited.Round(time.Second), a.jobWaitTimeBudget)
					break
				}
			}
		} else {
			pendingJobPolls = 0
			quickJobPolls = 0
			jobWaitStartedAt = time.Time{}
			jobPollNudged = false
			lastPollCompanion = ""
		}
		if len(stepToolCallOrder) > 0 && !pendingPollExempt {
			mutatedRun := a.recordGuardWrite(call.SessionID, stepWrote)
			workspaceChanged := false
			if mutatedRun && !stepWrote && stepMutatedNonWrite && a.fingerprintWorkspace != nil {
				if current, ok := a.fingerprintWorkspace(genCtx, a.workingDir); ok {
					if wsFingerprintValid && current != wsFingerprint {
						workspaceChanged = true
					}
					wsFingerprint, wsFingerprintValid = current, true
				}
			}
			if stepWrote || workspaceChanged {
				noWriteSteps = 0
				noWriteNudged = false
				noWriteNudge2Sent = false
				noWriteFinalNudged = false
				noWriteGraceSteps = 0
				lastWriteAt = time.Now()
				toolBusySinceWrite = 0
				llmBusySinceWrite = 0
				if stepWrote && a.fingerprintWorkspace != nil {
					if current, ok := a.fingerprintWorkspace(genCtx, a.workingDir); ok {
						wsFingerprint, wsFingerprintValid = current, true
					} else {
						wsFingerprintValid = false
					}
				}
				if workspaceChanged {
					slog.Info("Agent loop: non-write tool changed the workspace; resetting the no-write streak",
						"session", call.SessionID, "step", stepIdx+1)
					emitNoWriteGuard("workspace_changed", stepIdx+1, true)
				}
			} else if mutatedRun {
				if lastWriteAt.IsZero() {
					lastWriteAt = time.Now()
					toolBusySinceWrite = 0
					llmBusySinceWrite = 0
				}
				noWriteSteps++
				elapsed := time.Since(lastWriteAt)
				idleElapsed := elapsed - toolBusySinceWrite - llmBusySinceWrite
				if idleElapsed < 0 {
					idleElapsed = 0
				}
				if noWriteSteps >= noWriteLimits.nudgeAfter && !noWriteNudged {
					noWriteNudged = true
					nudges = append(nudges, noWriteProgressNudge(noWriteSteps)...)
					slog.Warn("Agent loop: no write progress, nudging model to act or summarize",
						"session", call.SessionID, "step", stepIdx+1, "no_write_steps", noWriteSteps)
					emitNoWriteGuard("nudge", stepIdx+1, false)
				}
				if noWriteSteps >= noWriteLimits.nudge2After && !noWriteNudge2Sent {
					noWriteNudge2Sent = true
					nudges = append(nudges, noWriteProgressEscalationNudge(noWriteSteps)...)
					slog.Warn("Agent loop: no write progress, escalating before the hard stop",
						"session", call.SessionID, "step", stepIdx+1, "no_write_steps", noWriteSteps)
					emitNoWriteGuard("nudge_escalation", stepIdx+1, false)
				}
				timeBudgetHit := noWriteLimits.timeBudget > 0 && idleElapsed >= noWriteLimits.timeBudget
				if noWriteSteps >= noWriteLimits.hardStopAfter || timeBudgetHit {
					if !noWriteFinalNudged {
						noWriteFinalNudged = true
						noWriteGraceSteps = 1
						nudges = append(nudges, noWriteFinalNudge(noWriteSteps)...)
						slog.Warn("Agent loop: no write progress budget exhausted, asking for a final summary",
							"session", call.SessionID, "step", stepIdx+1,
							"no_write_steps", noWriteSteps, "idle", idleElapsed.String(),
							"tool_busy", toolBusySinceWrite.String())
						emitNoWriteGuard("final_nudge", stepIdx+1, false)
					} else if noWriteGraceSteps > 0 {
						noWriteGraceSteps = 0
						slog.Warn("Agent loop: no write progress after a run that already modified files, ending turn",
							"session", call.SessionID, "step", stepIdx+1,
							"no_write_steps", noWriteSteps, "idle", idleElapsed.String(),
							"tool_busy", toolBusySinceWrite.String())
						emitNoWriteGuard("stop", stepIdx+1, false)
						loopErr = fmt.Errorf("no_progress_guard: %d consecutive steps ran without changing any file after this run had already edited files; ending the turn to stop the read-only spin", noWriteSteps)
						break
					}
				}
			}

			if stepMadeProgress {
				if sig := toolInputSignature(stepRC); sig != "" {
					n := a.recordToolInputSignature(call.SessionID, sig)
					if n >= loopGuardRepeatLimit {
						a.markToolInputRepetitionStop(call.SessionID)
						slog.Warn("Agent loop: model repeated the same tool call(s), ending turn",
							"session", call.SessionID, "step", stepIdx+1, "repeats", n,
							"window", loopGuardWindowSize, "sig", sig[:12])
						loopErr = fmt.Errorf("repetition_guard: the model repeated the same tool call(s) %d consecutive steps; ending the turn to stop the loop", n)
						break
					}
					if n == 1 {
						toolRepeatNudged = false
					}
					if n == loopGuardRepeatNudgeAt && !toolRepeatNudged {
						toolRepeatNudged = true
						nudges = append(nudges, toolInputRepetitionNudge(n)...)
						slog.Warn("Agent loop: model repeated the same tool call(s), nudging it to change approach",
							"session", call.SessionID, "step", stepIdx+1, "repeats", n,
							"window", loopGuardWindowSize, "sig", sig[:12])
					}
				}
			}
		}

		if missingTool, stepsStuck, ok := updateUnavailableToolSteps(unavailableToolSteps, unavailableThisStep, stepMadeProgress); ok && stepsStuck >= maxUnavailableToolSteps {
			if stepsStuck >= maxUnavailableToolStepsHard {
				slog.Warn("Agent loop: model keeps calling a tool that is not in the catalogue, ending turn",
					"tool", missingTool, "steps", stepsStuck,
					"step", stepIdx+1, "model", modelID)
				break
			}
			nudges = []llm.Message{{
				Role:    llm.RoleUser,
				RawText: unavailableToolNudge(missingTool),
			}}
			slog.Warn("Agent loop: model kept calling an unavailable tool, nudging it to stop",
				"tool", missingTool, "steps", stepsStuck,
				"step", stepIdx+1, "model", modelID)
		}

		if stepMadeProgress {
			resetInactiveToolFailures(consecutiveToolFailures, stepUsedTools)
		}
		if maxFailing, failingTool, ok := maxFailure(consecutiveToolFailures); ok && maxFailing >= maxConsecutiveToolFailures {
			if maxFailing >= maxConsecutiveToolFailuresHard {
				slog.Warn("Agent loop: tool failed too many times in a row, ending turn",
					"tool", failingTool, "max_failures", maxFailing,
					"step", stepIdx+1, "model", modelID)
				break
			}
			nudges = []llm.Message{{
				Role:    llm.RoleUser,
				RawText: flakyToolNudge(failingTool, consecutiveToolFailures[failingTool]),
			}}
			slog.Warn("Agent loop: tool failing repeatedly, nudging model to switch",
				"tool", failingTool, "failures", consecutiveToolFailures[failingTool],
				"step", stepIdx+1, "model", modelID)
		}

		if mutatingSinceTodoUpdate >= todoProgressReminderEvery &&
			todoProgressReminders < maxTodoProgressReminders &&
			toolInCatalogue(agentTools, tools.TodosToolName) {
			if reminder := todoProgressReminder(currentSession.Todos); len(reminder) > 0 {
				mutatingSinceTodoUpdate = 0
				todoProgressReminders++
				nudges = append(nudges, reminder...)
				slog.Info("Agent loop: mid-run todo progress reminder",
					"step", stepIdx+1, "reminders", todoProgressReminders,
					"incomplete", session.CountIncompleteTodos(currentSession.Todos),
					"total", len(currentSession.Todos))
			}
		}

		if shouldSummarize {
			break
		}
	}

	if capErr := stepCapError(stepIdx, loopErr, shouldSummarize, genCtx.Err()); capErr != nil {
		slog.Warn("Agent loop: reached max step cap while the model was still working",
			"steps", stepIdx, "max_steps", maxAgentSteps, "model", modelID)
		loopErr = capErr
	}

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
	return result, shouldSummarize, loopErr
}

type resolvedToolCall struct {
	id       string
	tc       llm.ToolCall
	tool     fantasy.AgentTool
	toolName string
	aliased  bool
}

type toolExecResult struct {
	resp       fantasy.ToolResponse
	runErr     error
	durMs      int64
	compressed bool
	rawTokens  int64
}

// parallelSafeTools lists tools whose concurrent execution is safe: none of
// them mutates the working tree, so overlapping a run of them preserves every
// ordering guarantee the serial path had. The agent tool is included because
// task sub-agents only carry read-only tools and each invocation runs on its
// own child session and turn. Anything absent from this set — mutating tools
// (edit/write/bash/download), stateful tools (todos/job_kill) and every MCP
// tool, whose names are dynamic — executes serially.
var parallelSafeTools = map[string]bool{
	tools.ViewToolName:             true,
	tools.GrepToolName:             true,
	tools.GlobToolName:             true,
	tools.LSToolName:               true,
	tools.FetchToolName:            true,
	tools.WebFetchToolName:         true,
	tools.WebSearchToolName:        true,
	tools.SourcegraphToolName:      true,
	tools.TigerAgentInfoToolName:   true,
	tools.TigerAgentLogsToolName:   true,
	tools.JobOutputToolName:        true,
	tools.ReadMCPResourceToolName:  true,
	tools.ListMCPResourcesToolName: true,
	RecallToolName:                 true,
	tools.AgenticFetchToolName:     true,
	AgentToolName:                  true,
}

const maxParallelToolCalls = 4

func (a *sessionAgent) executeToolCall(genCtx, stepCtx context.Context, stepIdx int, largeModel Model, rc resolvedToolCall) (res *toolExecResult) {
	res = &toolExecResult{}
	toolStart := time.Now()
	toolCtx, toolCancel := context.WithTimeout(stepCtx, toolExecutionTimeout)
	toolInput := string(rc.tc.Input)
	if rc.aliased {
		toolInput = normalizeAliasedInput(toolInput)
	}
	tr := admlog.TraceFromContext(stepCtx).With("step", stepIdx+1).With("tool_call", rc.tc.ID)
	emitToolStart(tr, rc.toolName, len(toolInput))
	finalizer := admlog.NewToolCallFinalizer(tr, rc.toolName)
	slow := time.AfterFunc(30*time.Second, func() {
		admlog.Emit(slog.LevelWarn, "tool.call", "tool.call.slow", "Tool call is slow", map[string]any{"tool": rc.toolName, "elapsed_ms": finalizer.Elapsed().Milliseconds(), "threshold_ms": 30000}, tr)
	})
	defer func() {
		slow.Stop()
		if rec := recover(); rec != nil {
			res.runErr = fmt.Errorf("tool panic: %v", rec)
			finalizer.EndTool("panic", map[string]any{"err": admlog.E("panic", "tool panicked")})
			return
		}
		reason := "ok"
		attrs := map[string]any{"result_tokens": approxTokenCount(res.resp.Content), "compressed": res.compressed}
		if res.runErr != nil {
			reason = toolFailureReason(res.runErr, stepCtx)
			attrs["err"] = toolErrorCode(res.runErr)
		} else if res.resp.IsError {
			reason = "error"
			attrs["err"] = admlog.E("tool_execution", "tool returned an error")
		}
		finalizer.EndTool(reason, attrs)
	}()
	resp, runErr := rc.tool.Run(toolCtx, fantasy.ToolCall{ID: rc.tc.ID, Name: rc.toolName, Input: toolInput})
	toolCancel()
	if runErr != nil {
		res.runErr = runErr
		res.durMs = time.Since(toolStart).Milliseconds()
		return res
	}
	if !resp.IsError {
		thr := deriveToolResultCompressThreshold(largeModel.ModelInfo.ContextWindow)
		if est := approxTokenCount(resp.Content); est > int64(thr) {
			if comp, cErr := a.compressToolResult(genCtx, resp.Content); cErr == nil && compressionReduces(resp.Content, comp) {
				resp.Content = fmt.Sprintf("[compressed tool output, ~%d→%d tokens]\n%s",
					est, approxTokenCount(comp), comp)
				res.rawTokens = est
				res.compressed = true
			} else {
				trunc := truncateToolOutputDeterministically(resp.Content, largeModel.ModelInfo.ContextWindow)
				resp.Content = fmt.Sprintf("[tool output truncated deterministically, ~%d→%d tokens]\n%s",
					est, approxTokenCount(trunc), trunc)
				res.rawTokens = est
				res.compressed = true
				slog.Warn("Loop tool result compression failed; truncated deterministically",
					"step", stepIdx+1, "tool", rc.tc.Name, "raw_tokens", est,
					"truncated_tokens", approxTokenCount(trunc), "error", cErr)
			}
		}
	}
	res.resp = resp
	res.durMs = time.Since(toolStart).Milliseconds()
	return res
}

func (a *sessionAgent) wireMessageForFolded(queued SessionAgentCall) llm.Message {
	return a.buildCurrentUserMessage(queued, queued.InlineFiles)
}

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

func isLikelyCodingTask(prompt string) bool {
	p := strings.ToLower(prompt)
	actionWords := []string{
		"edit", "fix", "update", "modify", "change", "refactor",
		"implement", "add", "remove", "delete", "migrate", "deploy",
		"configure", "install", "setup", "build", "test", "debug",
		"create", "write", "run", "continue", "finish", "complete",
		"analyze", "check", "verify", "ensure", "resolve",
	}
	for _, w := range actionWords {
		if strings.Contains(p, w) {
			return true
		}
	}
	if strings.Contains(p, "/") || strings.Contains(p, "\\") {
		return true
	}
	return false
}

func resumeContinuationNudge() []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: "Your previous turn was interrupted by context compaction and resumed from the summary. The task is NOT finished." +
			" Continue with the next unfinished step now by calling the tool it needs; do not reply with a bare acknowledgement or status line.",
	}}
}

func isBareAcknowledgement(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	return len([]rune(t)) <= 60 && !strings.Contains(t, "\n")
}

func emptyStopNudge() []llm.Message {
	return []llm.Message{{
		Role:    llm.RoleUser,
		RawText: "You returned an empty response. Continue the task: either call a tool to gather more information, or write your final answer now.",
	}}
}

func (a *sessionAgent) notifyDiscard(call SessionAgentCall, token string) {
	if call.NonInteractive || a.notify == nil {
		return
	}
	a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
		SessionID: call.SessionID,
		Type:      notify.TypeAgentThinking,
		Message:   token,
	})
}

func reasoningOverrunNudge() []llm.Message {
	return []llm.Message{{
		Role:    llm.RoleUser,
		RawText: "You have produced a very large amount of internal reasoning without any answer or tool call. Stop reasoning now. Immediately either call the single most appropriate tool, or write your conclusion/plan as plain text based on what you already know. Keep further reasoning to a few sentences at most.",
	}}
}

func describeDroppedToolCall(name string, input json.RawMessage) string {
	text := strings.TrimSpace(string(input))
	if runes := []rune(text); len(runes) > 240 {
		text = string(runes[:240]) + "..."
	}
	if text == "" {
		return name + "()"
	}
	return name + "(" + text + ")"
}

func droppedToolCallsNudge(kept int, dropped []string) []llm.Message {
	const maxListed = 8
	var b strings.Builder
	fmt.Fprintf(&b, "<system_reminder>The previous response contained more tool calls than the per-step cap allows; only %d were executed. "+
		"%d call(s) were NOT executed and are NOT in the conversation: ", kept, len(dropped))
	for i, d := range dropped {
		if i >= maxListed {
			fmt.Fprintf(&b, "; ... and %d more", len(dropped)-maxListed)
			break
		}
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(d)
	}
	b.WriteString(". Re-issue the unexecuted calls now, in smaller batches, before continuing. Do not mention this reminder to the user.</system_reminder>")
	return []llm.Message{{Role: llm.RoleUser, RawText: b.String()}}
}

func narrativeStopNudge() []llm.Message {
	return []llm.Message{{
		Role:    llm.RoleUser,
		RawText: "You stopped and replied with text but called no tools. As a coding agent you must actually execute tools (read files, search, run shell, edit code) to complete the task — do not just describe what to do. To fetch a URL or web content, use the fetch tool; never run curl via bash. Continue now by calling the appropriate tool.",
	}}
}

func todoStateReminder(todos []session.Todo) []llm.Message {
	line, ok := todoStatusLine(todos)
	if !ok {
		return nil
	}
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>%s An earlier turn left this list unfinished: if the current request continues that task, "+
			"write the FULL list back with the `todos` tool the moment an item's work is done (set it to 'completed' in the same step) - do NOT batch the updates for the end of the turn; "+
			"otherwise ignore this reminder. Do not mention it to the user.</system_reminder>", line),
	}}
}

func todoProgressReminder(todos []session.Todo) []llm.Message {
	line, ok := todoStatusLine(todos)
	if !ok {
		return nil
	}
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>%s %s</system_reminder>",
			line,
			"Write the FULL list back with the `todos` tool the moment an item's work is done (set it to 'completed' in the same step) - do NOT batch the updates for the end of the turn. "+
				"Do not mention this reminder to the user."),
	}}
}

func todoWritebackNudge(todos []session.Todo) []llm.Message {
	line, ok := todoStatusLine(todos)
	if !ok {
		return nil
	}
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>%s Your last message was the final answer, but the todo list is still unfinished. "+
			"Do NOT continue the work, do NOT call any tool other than `todos`, and do NOT repeat or extend your final answer. "+
			"If the list belongs to the task you just finished, call the `todos` tool once with the FULL list using the true statuses (items whose work is done must be 'completed'); "+
			"if it is already accurate or unrelated, reply with DONE only. Do not mention this reminder to the user.</system_reminder>", line),
	}}
}

func todoStatusLine(todos []session.Todo) (string, bool) {
	if len(todos) == 0 {
		return "", false
	}
	var completed, inProgress, pending int
	var inProgressName, nextPending string
	for _, td := range todos {
		switch td.Status {
		case session.TodoStatusCompleted:
			completed++
		case session.TodoStatusInProgress:
			inProgress++
			if inProgressName == "" {
				inProgressName = td.Content
			}
		default:
			pending++
			if nextPending == "" {
				nextPending = td.Content
			}
		}
	}
	if completed == len(todos) {
		return "", false
	}
	line := fmt.Sprintf("Todo progress: %d/%d completed (%d in progress, %d pending).",
		completed, len(todos), inProgress, pending)
	switch {
	case inProgressName != "":
		line += fmt.Sprintf(" Current item: %s.", inProgressName)
	case nextPending != "":
		line += fmt.Sprintf(" No item is in_progress yet: mark %s as in_progress before working on it.", nextPending)
	}
	return line, true
}

func (a *sessionAgent) recallContextForStep(
	ctx context.Context,
	sessionID string,
	messages []llm.Message,
	largeModel Model,
	committedTokens int64,
) string {
	if a.ctxMgr == nil {
		return ""
	}
	queries := recallQuerySources(messages)
	if len(queries) == 0 {
		return ""
	}

	cw := int64(largeModel.ModelInfo.ContextWindow)
	limit := a.summarizeLimit(cw)
	budget := limit - committedTokens
	if cap := int64(float64(cw) * recallBudgetRatio); cw > 0 && budget > cap {
		budget = cap
	}
	if budget <= 0 {
		return ""
	}

	firstUserText := ""
	for _, m := range messages {
		if m.Role == llm.RoleUser {
			firstUserText = m.RawText
			if firstUserText == "" {
				firstUserText = contentText(m.Content)
			}
			break
		}
	}

	entries := a.ctxMgr.RecallStrict(ctx, railctx.StrictRecallParams{
		SessionID:      sessionID,
		Queries:        queries,
		TokenBudget:    budget,
		MaxEntryTokens: int64(float64(cw) * recallMaxEntryRatio),
		Exclude: func(e railctx.Entry) bool {
			return len(e.Text) >= 40 && strings.Contains(firstUserText, e.Text)
		},
	})
	if len(entries) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## Recalled archived history (Rail 3)\n")
	sb.WriteString("The following snippets were compressed out of this session earlier and are ARCHIVED SNAPSHOTS. " +
		"They may be outdated: if they conflict with the current conversation, code state, or newer decisions, trust the current context.\n\n")
	for _, e := range entries {
		sb.WriteString(formatRecallHeader(e.Turn, e.CreatedAt))
		sb.WriteString("\n")
		sb.WriteString(e.Text)
		sb.WriteString("\n\n")
	}
	return sb.String()
}

const (
	recallBudgetRatio        = 0.08
	recallMaxEntryRatio      = 0.015
	recallRecomputeInterval  = 4
	recallAssistantTailChars = 800
	recallToolCallArgChars   = 300
)

func formatRecallHeader(turn int, createdAt int64) string {
	if turn < 0 {
		if createdAt > 0 {
			return fmt.Sprintf("[archived · evicted anchor · %s]", time.Unix(createdAt, 0).Format("2006-01-02"))
		}
		return "[archived · evicted anchor]"
	}
	if createdAt > 0 {
		return fmt.Sprintf("[archived · turn %d · %s]", turn, time.Unix(createdAt, 0).Format("2006-01-02"))
	}
	return fmt.Sprintf("[archived · turn %d]", turn)
}

func recallQuerySources(messages []llm.Message) []string {
	var queries []string
	if q := latestUserQuery(messages); q != "" {
		queries = append(queries, q)
	}
	if tail := lastAssistantTail(messages); tail != "" {
		queries = append(queries, tail)
	}
	if tc := recentToolCallsQuery(messages); tc != "" {
		queries = append(queries, tc)
	}
	return queries
}

func lastAssistantTail(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != llm.RoleAssistant {
			continue
		}
		text := m.RawText
		if text == "" {
			text = contentText(m.Content)
		}
		if text == "" {
			continue
		}
		r := []rune(text)
		if len(r) > recallAssistantTailChars {
			r = r[len(r)-recallAssistantTailChars:]
		}
		return string(r)
	}
	return ""
}

func recentToolCallsQuery(messages []llm.Message) string {
	var parts []string
	for i := len(messages) - 1; i >= 0 && len(parts) < 2; i-- {
		m := messages[i]
		if m.Role != llm.RoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}
		for j := len(m.ToolCalls) - 1; j >= 0 && len(parts) < 2; j-- {
			tc := m.ToolCalls[j]
			arg := string(tc.Input)
			if r := []rune(arg); len(r) > recallToolCallArgChars {
				arg = string(r[:recallToolCallArgChars])
			}
			parts = append(parts, tc.Name+" "+arg)
		}
	}
	return strings.Join(parts, " ")
}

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

func fantasyMessagesToLLM(msgs []fantasy.Message, supportsImages bool) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	var pendingMedia []llm.ContentPart
	flushMedia := func() {
		if len(pendingMedia) == 0 {
			return
		}
		parts := make([]llm.ContentPart, 0, len(pendingMedia)+1)
		parts = append(parts, llm.ContentPart{Type: llm.PartText, Text: toolMediaPlaceholderText})
		parts = append(parts, pendingMedia...)
		out = append(out, llm.Message{Role: llm.RoleUser, Content: parts})
		pendingMedia = nil
	}

	for _, m := range msgs {
		if m.Role == fantasy.MessageRoleTool {
			lm := llm.Message{Role: llm.RoleTool, RawText: fantasyToolResultText(m)}
			for _, p := range m.Content {
				if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok && tr.ToolCallID != "" {
					lm.ToolCallID = tr.ToolCallID
					break
				}
			}
			if supportsImages {
				pendingMedia = append(pendingMedia, toolResultMediaParts(m)...)
			}
			out = append(out, lm)
			continue
		}

		flushMedia()

		lm := llm.Message{Role: llm.Role(m.Role)}
		var tcParts []llm.ToolCall
		var textParts []llm.ContentPart
		for _, p := range m.Content {
			switch part := p.(type) {
			case fantasy.TextPart:
				textParts = append(textParts, llm.ContentPart{Type: llm.PartText, Text: part.Text})
			case fantasy.ReasoningPart:
				lm.Reasoning = part.Text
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
	flushMedia()
	return dropReasoningOnlyAssistant(out)
}

func normalizeMessagesForWire(msgs []llm.Message) []llm.Message {
	if len(msgs) == 0 {
		return msgs
	}

	msgs = dropReasoningOnlyAssistant(msgs)
	if len(msgs) == 0 {
		return msgs
	}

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
	if m.Reasoning != "" {
		if prev.Reasoning != "" {
			prev.Reasoning += "\n" + m.Reasoning
		} else {
			prev.Reasoning = m.Reasoning
		}
	}
	prev.ToolCalls = append(prev.ToolCalls, m.ToolCalls...)
}

func contentText(parts []llm.ContentPart) string {
	var sb strings.Builder
	for _, p := range parts {
		if p.Type == llm.PartText {
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

func toolSchemaTokens(tools []llm.Tool) int64 {
	var total int64
	for _, t := range tools {
		var buf strings.Builder
		buf.WriteString(t.Name)
		buf.WriteByte(' ')
		buf.WriteString(t.Description)
		buf.WriteByte(' ')
		buf.Write(t.InputSchema)
		total += approxTokenCount(buf.String())
	}
	return total
}

func shortDigest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func toolCatalogueDigest(tools []llm.Tool) string {
	var buf strings.Builder
	for _, t := range tools {
		buf.WriteString(t.Name)
		buf.WriteByte(' ')
		buf.WriteString(t.Description)
		buf.WriteByte(' ')
		buf.Write(t.InputSchema)
		buf.WriteByte('\n')
	}
	return shortDigest(buf.String())
}

func cacheHitPercent(u fantasy.Usage) int64 {
	prompt := u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens
	if prompt <= 0 {
		return 0
	}
	return u.CacheReadTokens * 100 / prompt
}

func messagesDeltaTokens(msgs []llm.Message, from int) int64 {
	if from < 0 {
		from = 0
	}
	if from > len(msgs) {
		from = len(msgs)
	}
	var total int64
	for i := from; i < len(msgs); i++ {
		m := msgs[i]
		total += approxTokenCount(m.RawText) + approxTokenCount(contentText(m.Content)) + approxTokenCount(m.Reasoning)
		for _, tc := range m.ToolCalls {
			total += approxTokenCount(string(tc.Input))
		}
	}
	return total
}

func nudgesTokens(nudges []llm.Message) int64 {
	var total int64
	for _, n := range nudges {
		total += approxTokenCount(n.RawText) + approxTokenCount(contentText(n.Content)) + approxTokenCount(n.Reasoning)
	}
	return total
}

func isContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "exceed_context_size") ||
		strings.Contains(msg, "exceeds the available context size") ||
		strings.Contains(msg, "maximum context length")
}

func messageHasContent(m llm.Message) bool {
	return m.RawText != "" || len(m.ToolCalls) > 0 || len(m.Content) > 0 || m.Reasoning != ""
}

func isReasoningOnlyAssistant(m llm.Message) bool {
	return m.Role == llm.RoleAssistant &&
		len(m.ToolCalls) == 0 &&
		m.RawText == "" &&
		len(m.Content) == 0 &&
		m.Reasoning != ""
}

func dropReasoningOnlyAssistant(msgs []llm.Message) []llm.Message {
	dropped := false
	for _, m := range msgs {
		if isReasoningOnlyAssistant(m) {
			dropped = true
			break
		}
	}
	if !dropped {
		return msgs
	}
	kept := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		if isReasoningOnlyAssistant(m) {
			slog.Debug("Dropping reasoning-only assistant turn from the wire request",
				"reasoning_chars", len(m.Reasoning))
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

func filePartsToLLMContent(files []fantasy.FilePart) []llm.ContentPart {
	parts := make([]llm.ContentPart, 0, len(files))
	for _, f := range files {
		if isImageMedia(f.MediaType) && len(f.Data) > 0 {
			parts = append(parts, llm.ContentPart{
				Type:     llm.PartImage,
				ImageURL: dataURI(f.MediaType, f.Data),
			})
		}
	}
	return parts
}

const toolMediaPlaceholderText = "The image returned by the tool call above is attached here:"

func toolResultWireMessages(resp fantasy.ToolResponse, toolCallID string, supportsImages bool) []llm.Message {
	text := resp.Content
	if text == "" && len(resp.Data) > 0 {
		text = fmt.Sprintf("[%s content attached below]", resp.MediaType)
	}
	out := []llm.Message{{Role: llm.RoleTool, ToolCallID: toolCallID, RawText: text}}
	if !supportsImages || len(resp.Data) == 0 || !isImageMedia(resp.MediaType) {
		return out
	}
	return append(out, llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{
			{Type: llm.PartText, Text: toolMediaPlaceholderText},
			{Type: llm.PartImage, ImageURL: dataURI(resp.MediaType, resp.Data)},
		},
	})
}

func toolResultMediaParts(m fantasy.Message) []llm.ContentPart {
	var parts []llm.ContentPart
	for _, p := range m.Content {
		tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p)
		if !ok {
			continue
		}
		media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](tr.Output)
		if !ok || media.Data == "" || !isImageMedia(media.MediaType) {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(media.Data)
		if err != nil {
			slog.Warn("Dropping tool-result image with invalid base64 data",
				"tool_call_id", tr.ToolCallID, "media_type", media.MediaType)
			continue
		}
		parts = append(parts, llm.ContentPart{Type: llm.PartImage, ImageURL: dataURI(media.MediaType, raw)})
	}
	return parts
}

var httpStatusErrorRE = regexp.MustCompile(`(?i)(?:status(?:\s+code)?|http)\s*[:=]?\s*(\d{3})\b`)

func toolResultErrorKind(resp fantasy.ToolResponse, durMs int64) string {
	if !resp.IsError {
		return ""
	}
	content := resp.Content
	switch {
	case durMs == 0:
		return "validation"
	case tools.IsStaleReadError(content):
		return "stale_read"
	case tools.IsMustReadError(content):
		return "must_read"
	}
	lower := strings.ToLower(content)
	switch {
	case strings.Contains(lower, "deadline exceeded"), strings.Contains(lower, "timed out"), strings.Contains(lower, "timeout"):
		return "timeout"
	case strings.Contains(lower, "context canceled"):
		return "canceled"
	case strings.Contains(lower, "proxyconnect"):
		return "proxy"
	case strings.Contains(lower, "no such host"):
		return "dns"
	case strings.Contains(lower, "permission denied"), strings.Contains(lower, "access is denied"):
		return "permission"
	case strings.Contains(lower, "no such file or directory"), strings.Contains(lower, "does not exist"):
		return "not_found"
	case strings.Contains(lower, "too large"), strings.Contains(lower, "exceeds maximum"), strings.Contains(lower, "exceeds limit"):
		return "too_large"
	case strings.Contains(lower, "connection refused"), strings.Contains(lower, "actively refused"),
		strings.Contains(lower, "connection reset"), strings.Contains(lower, "broken pipe"),
		strings.Contains(lower, "unexpected eof"), strings.Contains(lower, "connection is closed"),
		strings.Contains(lower, "connectex"):
		return "connection"
	case strings.Contains(lower, "x509"), strings.Contains(lower, "tls:"), strings.Contains(lower, "tls handshake"), strings.Contains(lower, "certificate"):
		return "tls"
	}
	if m := httpStatusErrorRE.FindStringSubmatch(content); m != nil {
		return "http_" + m[1]
	}
	return "execution"
}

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

func buildLLMTools(agentTools []fantasy.AgentTool) []llm.Tool {
	llmTools := make([]llm.Tool, 0, len(agentTools))
	for _, t := range agentTools {
		info := t.Info()
		if len(info.Schema) > 0 {
			if schema, err := json.Marshal(info.Schema); err == nil {
				llmTools = append(llmTools, llm.Tool{
					Name:        info.Name,
					Description: info.Description,
					InputSchema: schema,
				})
				continue
			}
		}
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
