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
	"unicode/utf8"

	"github.com/tigerAgent/tigerAgent/internal/agent/notify"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	railctx "github.com/tigerAgent/tigerAgent/internal/context"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	admlog "github.com/tigerAgent/tigerAgent/internal/log"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
	"github.com/tigerAgent/tigerAgent/internal/session"
)

// maxAgentSteps bounds the agentic loop so a stuck model (e.g. one that keeps
// emitting tool calls) cannot loop forever. fantasy previously relied on
// StopWhen conditions; this is a hard safety cap.
const maxAgentSteps = 1000

// maxEmptyStopRetries bounds how many times we re-prompt a model that returns
// a degenerate empty "stop" response (no text AND no tool calls) before
// giving up. Small local models (e.g. qwen9B) occasionally emit an empty
// completion mid-task instead of a real final answer; a nudge usually coaxes
// the actual result out, so we retry rather than silently ending the turn
// with no output.
const maxEmptyStopRetries = 3

// maxToolCallsPerStepDefault bounds how many tool calls a single model
// response may produce when SessionAgentOptions.MaxToolCallsPerStep is 0.
// Local / small models that emit a huge batch in one turn easily blow their
// output token budget and get truncated mid-call; capping the batch spreads
// the work across more (bounded) steps so generation stays under its limit.
const maxToolCallsPerStepDefault = 8

// toolExecutionTimeout is the maximum time a single tool call may run
// before it is cancelled. This is a safety net to prevent a single
// misbehaving tool (e.g. job_kill blocking on an unkillable process)
// from hanging the entire agent loop. Tools that legitimately need more
// time (e.g. the bash tool) manage their own timeouts internally via
// auto-backgrounding.
const toolExecutionTimeout = 10 * time.Minute

// capToolCallOrder truncates an ordered list of tool-call IDs to at most
// maxToolCalls, returning the kept prefix and the dropped overflow. A
// non-positive max (or an already-small list) is returned unchanged.
func capToolCallOrder(order []string, maxToolCalls int) (kept, dropped []string) {
	if maxToolCalls <= 0 || len(order) <= maxToolCalls {
		return order, nil
	}
	return order[:maxToolCalls], order[maxToolCalls:]
}

// derefMaxTokens safely renders the *int64 max-token cap for debug logging.
func derefMaxTokens(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// errOutputDegraded is a sentinel returned by the streaming handlers when the
// model's generation is detected as degraded: it keeps emitting output
// (typically reasoning) without ever yielding a usable result such as text or a
// tool call. Returning it interrupts the SSE stream immediately; the loop
// discards the step and retries once with a wire-only nudge (see
// reasoningOverrunNudge) before giving up, so a stuck model cannot burn its
// entire output budget (e.g. 65k tokens) for zero useful work.
// It is a plain error (not *llm.Error), so client.Stream will not retry it.
var errOutputDegraded = errors.New("agent loop: output degradation detected")

// errStepCap is surfaced on the RunComplete event when the step loop exhausts
// its entire maxAgentSteps budget while the model was still actively working
// (emitting tool calls). Previously this path ended the turn with no error, so
// the desktop UI showed an unexplained silent stop. Returning it here makes the
// interruption visible so clients can ask the user whether to continue. The
// "max_steps_reached" token is a stable classifier key the frontends match on;
// keep it verbatim when rewording the message.
var errStepCap = fmt.Errorf(
	"max_steps_reached: the agent used its entire %d-step budget for this turn "+
		"while still working; the task is likely incomplete; send \"继续\" to resume", maxAgentSteps)

// stepCapError reports errStepCap when the step loop exhausted its budget while
// no more specific terminal condition already applies. It is a pure function so
// the exhaustion decision can be unit-tested without driving a real model turn.
//
// Exhaustion is signalled by stepIdx reaching maxAgentSteps: every explicit
// exit (normal end-of-turn, stopTurn, hard tool failure, repeat-loop, the 70%
// summarize hand-off) breaks the loop with stepIdx below that bound, so they
// never trip this check. A pre-existing loopErr, an active summarize request, or
// a cancelled context also suppress it, since those already carry their own
// client-visible terminal signal.
func stepCapError(stepIdx int, loopErr error, summarize bool, ctxErr error) error {
	if stepIdx < maxAgentSteps {
		return nil
	}
	if loopErr != nil || summarize || ctxErr != nil {
		return nil
	}
	return errStepCap
}

// outputDegradationWindowBytes is the size of the trailing window the
// degradation detector compares against earlier output to spot a verbatim
// repeat (the model echoing itself). A 2048-byte exact repeat is almost always
// a genuine loop.
const outputDegradationWindowBytes = 2048

// Normalized-repeat detection constants. Verbatim repeats (the window above)
// are the easy case; degraded models often loop with small mutations instead
// ("Emit." / "(Emit.)", "Okay." / "(Okay.)", reordered enumerations), which
// never repeats a 2048-byte window verbatim. The detector therefore also
// normalizes the stream (lowercase letters/digits only, whitespace and
// punctuation dropped) and flags a loop when the same short normalized window
// has already occurred enough times nearby. Thresholds were calibrated against
// a 12-01 loop that the verbatim gate caught at ~5k estimated tokens and the
// 12-05 variant loop (~2.9k estimated tokens of reasoning, longest exact repeat
// only 214 bytes): 6 occurrences of an 80-rune window within the last 2048
// normalized runes trips the 12-05 text in ~2.2k normalized runes, while 293
// long real reasoning transcripts (~2k-70k chars) contain no such repeat.
const (
	// outputDegradationNormWindowRunes is the normalized window length.
	outputDegradationNormWindowRunes = 80
	// outputDegradationNormRecentRunes bounds how far back occurrences are
	// counted, so a phrase quoted once in a long analysis cannot accumulate
	// across the whole step.
	outputDegradationNormRecentRunes = 2048
	// outputDegradationNormRepeatMinCount includes the trailing window.
	outputDegradationNormRepeatMinCount = 6
	// outputDegradationNormMinBufferRunes avoids judging tiny preambles.
	outputDegradationNormMinBufferRunes = 2048
	// outputDegradationNormCheckEveryRunes / outputDegradationExactCheckEveryBytes
	// throttle the repeat scans. The normalized scan is bounded to the recent
	// window (2k runes), so a fine cadence is cheap; 64 runes catches the real
	// 12-05 loop at ~2.2k normalized runes instead of ~5.4k at a 256-rune
	// cadence (which sampled unlucky window offsets).
	outputDegradationNormCheckEveryRunes  = 64
	outputDegradationExactCheckEveryBytes = 512
)

// maxReasoningOverrunRetries is how many times a single turn may recover from
// a reasoning overrun (soft-cap trip or a max_tokens truncation with zero
// output) via a nudge retry before the turn is ended.
const maxReasoningOverrunRetries = 2

// maxStreamInterruptRetries is how many times a turn may re-queue a step whose
// SSE stream was cut short (connection reset, idle timeout, proxy drop) before
// giving up and surfacing the error. Retrying a fresh request is the only safe
// recovery: the interrupted attempt's partial content is discarded along with
// its dangling assistant message, so nothing is replayed or duplicated.
const maxStreamInterruptRetries = 2

// thinkingNotifyInterval is how often the agent may publish a TypeAgentThinking
// event while a step streams reasoning without yet producing any visible
// output (text or tool call). Interactive clients use it to show "still
// thinking…" instead of looking frozen on multi-minute silent generations.
const thinkingNotifyInterval = 60 * time.Second

// Discard-notice tokens published on the TypeAgentThinking channel whenever the
// loop drops a step's partial output and retries that step. They are stable
// classifier keys: interactive clients map them to localized copy so the user
// learns why the in-progress bubble vanished and a new one started (the desktop
// otherwise showed an unexplained "the screen just cleared, then it kept
// thinking"). Keep the values verbatim when rewording the surrounding logs, and
// publish them only when the step is really retried — on the final attempt the
// turn ends with an error instead of regenerating. Clients must not assume they
// arrive before the message-deleted event: the two are published through
// different brokers, so the order is not guaranteed.
const (
	// discardReasoningOverrun: the step exceeded its reasoning/verbatim-loop
	// budget (reasoningOverrunMaxTokens), or burned its whole output budget
	// (max_tokens) on reasoning — no text and no tool call either way.
	discardReasoningOverrun = "discard_reasoning_overrun"
	// discardStreamInterrupted: the provider's SSE stream was cut
	// mid-generation and the partial step was discarded.
	discardStreamInterrupted = "discard_stream_interrupted"
	// discardRepetition: the step's assistant output repeated the step
	// before it verbatim; the duplicate was discarded and its tool batch was
	// not executed.
	discardRepetition = "discard_repetition"
)

// reasoningOverrunMaxTokens is the maximum output (reasoning + text) a single
// step may stream without a usable result, in ESTIMATED tokens — see
// outputDegradationDetector.tokens, which bills ~4 ASCII bytes or one non-ASCII
// rune as one token. This is a SOFT limit: tripping it aborts the step and
// retries with a wire-only nudge instead of killing the turn (the former hard
// 32768-char cap mis-killed legitimate CJK long reasoning, ≈1 token per char).
// It exists as the local backstop for providers that ignore the
// reasoning_effort request parameter: without it such a model would burn its
// whole output budget on reasoning before the provider truncates.
const reasoningOverrunMaxTokens = 120000

// crossTurnAnchorCompensation estimates the tokens the persisted context
// anchor cannot have seen when a new turn seeds from it: the previous turn's
// final assistant reply (produced AFTER that turn's last request was sized)
// and the current turn's user prompt (appended just before seeding). If the
// previous turn left no trailing assistant message (e.g. it was deleted as
// degraded), the compensation picks an older assistant message and merely
// overestimates — which only makes the pre-send guard fire earlier, the safe
// direction.
func crossTurnAnchorCompensation(messages []llm.Message) int64 {
	var comp int64
	n := len(messages)
	if n == 0 {
		return 0
	}
	// Current turn's user prompt.
	comp += approxTokenCount(messages[n-1].RawText) + approxTokenCount(contentText(messages[n-1].Content))
	// Previous turn's final assistant reply (last assistant in history).
	for i := n - 2; i >= 0; i-- {
		if messages[i].Role == llm.RoleAssistant {
			comp += approxTokenCount(messages[i].RawText) + approxTokenCount(contentText(messages[i].Content))
			break
		}
	}
	return comp
}

// isMutatingToolName reports whether a successful call of this tool is
// unambiguous evidence of real forward progress on the task (state-changing
// side effects), as opposed to read-only exploration (grep/view/ls/...)
// that a stuck model can spin on forever without advancing anything.
func isMutatingToolName(name string) bool {
	switch name {
	case tools.EditToolName, tools.MultiEditToolName, tools.WriteToolName,
		tools.BashToolName, tools.DownloadToolName:
		return true
	}
	return false
}

// outputDegradationDetector watches a single step's streamed output and reports
// when it has become degenerate: the model keeps emitting output yet never
// reaches a usable result (past the soft token budget), or its recent output is
// a verbatim repeat of what it already produced. usableResult should be true the
// moment the step yields text or starts a tool call, which suppresses detection
// so legitimate long answers are never aborted.
type outputDegradationDetector struct {
	buf strings.Builder
	// asciiBytes/wideRunes accumulate the step's output for the token estimate
	// (see tokens). The buffer stays byte-oriented because the verbatim-repeat
	// window below slices it by byte offset.
	asciiBytes int
	wideRunes  int
	// norm accumulates the lowercased letters/digits of the same stream, for
	// the variant-repeat check (see feed); punctuation and whitespace are
	// dropped so cosmetic mutations between loop iterations do not hide it.
	// It is a rune slice (not a byte buffer) so windows never split a CJK rune.
	norm []rune
	// lastExactCheck/lastNormCheck hold the buffer sizes at the previous scan,
	// so repeat detection runs at a bounded cadence rather than per chunk.
	lastExactCheck int
	lastNormCheck  int
	// reason records which check tripped (for the loop's diagnostic log/event).
	reason string
	// maxTokens is the soft reasoning budget for this step (0 = unbounded);
	// see reasoningOverrunMaxTokens.
	maxTokens int
}

// tokens estimates how many tokens the step has streamed so far, using the same
// cheap heuristic as approxTokenCount (~4 ASCII bytes per token) extended to
// non-ASCII text: a CJK rune is 3 bytes but ≈1 token, so a plain bytes/4 count
// would undercount a Chinese reasoning stream roughly 3x. The counters are
// accumulated per chunk and divided only here, so a stream of tiny deltas does
// not round itself away.
func (d *outputDegradationDetector) tokens() int {
	return d.asciiBytes/4 + d.wideRunes
}

// feed appends a chunk of newly streamed output (reasoning or text). usable
// reports whether the step has already produced a usable result (text or a tool
// call). It returns true when the generation should be considered degraded.
func (d *outputDegradationDetector) feed(chunk string, usable bool) bool {
	if usable {
		// A real result appeared: never abort a step that is actually
		// producing output. Stop tracking so a long preamble of reasoning
		// cannot carry over and trip the checks later.
		d.buf.Reset()
		d.norm = d.norm[:0]
		d.asciiBytes, d.wideRunes = 0, 0
		d.lastExactCheck, d.lastNormCheck = 0, 0
		d.reason = ""
		return false
	}
	d.buf.WriteString(chunk)
	for _, r := range chunk {
		if r < utf8.RuneSelf {
			d.asciiBytes++
		} else {
			d.wideRunes++
		}
		// Keep only the semantic characters (CJK is a letter, so it stays).
		// Degenerate loops mutate case and punctuation between iterations;
		// dropping those makes the repeated span recognizable.
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			d.norm = append(d.norm, unicode.ToLower(r))
		}
	}
	if d.maxTokens > 0 && d.tokens() >= d.maxTokens {
		d.reason = "token_budget"
		return true
	}
	// Verbatim repeat: the trailing 2048-byte window already occurred earlier.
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
	// Variant repeat: the trailing normalized window already occurred enough
	// times in the recent past. A real loop restates the same short span
	// densely (about once per line); legitimate long reasoning does not.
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

// emitOutputDegraded records a degradation trip in the JSONL log. The
// slog.Warn calls at the call sites stay for console output; this event is the
// machine-readable record documented as llm.output.degraded, which the loop
// previously never emitted (post-mortems had to infer reasoning volume from
// llm.step.response's output_tokens).
func emitOutputDegraded(trace admlog.Trace, det *outputDegradationDetector, attempt, step, budgetTokens int, modelID, reason, outcome string, textBytes, toolCalls int) {
	admlog.Emit(slog.LevelWarn, "llm.output", "llm.output.degraded", "Output degradation detected", map[string]any{
		"attempt": attempt, "step": step, "model": modelID, "reason": reason, "outcome": outcome,
		"budget_tokens": budgetTokens, "est_output_tokens": det.tokens(),
		"output_bytes": det.buf.Len(), "text_bytes": textBytes, "tool_calls": toolCalls,
	}, trace.With("step", step).With("model", modelID))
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

// applyOpenCodeSessionHeader attaches the per-conversation x-opencode-session
// header to req when the underlying llm client targets opencode Console Go.
// sessionID should be the agent session/conversation ID; it stays stable
// across turns and retries so the gateway can route every request in the
// same conversation to the same backend (prompt-cache + sticky affinity).
// A no-op for clients that do not advertise a session header (the
// opencode-go endpoint is the only one today).
func applyOpenCodeSessionHeader(req *llm.Request, client llm.ModelRunner, sessionID string) {
	if client == nil || sessionID == "" {
		return
	}
	// The interface has no SessionHeaderName method; tests use fakes that
	// don't need the header. A type assertion keeps the contract narrow
	// without leaking provider-specific concepts into the llm.ModelRunner
	// interface (which would force every fake to implement it).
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
) (result *fantasy.AgentResult, shouldSummarize bool, retErr error) {
	client := largeModel.Client
	if client == nil {
		return nil, false, fmt.Errorf("llm: model client is nil; cannot run agentic loop")
	}
	modelID := largeModel.ModelCfg.Model

	// Seed the running conversation with the prior history and the current
	// user prompt. The loop appends assistant + tool messages as it iterates.
	messages := fantasyMessagesToLLM(history, largeModel.ModelInfo.SupportsImages)
	messages = append(messages, a.buildCurrentUserMessage(call, files))

	// Build the tool catalogue once. (MCP tool changes mid-run are rare; the
	// previous fantasy path re-snapshotted per step, which we approximate with
	// a single copy for Phase 1.)
	llmTools := buildLLMTools(agentTools)
	// Fingerprint the catalogue once: provider prompt caches match on the
	// longest common token prefix, so this half of the prefix must never
	// change between steps of a turn.
	toolsDigest := toolCatalogueDigest(llmTools)

	// Session-level guard: a fresh turn clears the run-scoped write flag but
	// keeps the repetition windows; a compaction resume keeps both, because
	// the loop that caused the compaction is usually still in progress.
	if call.summarizeResumes == 0 {
		a.resetRunLoopGuard(call.SessionID)
	}
	// noWriteSteps counts consecutive tool steps without a successful file
	// write. It is run-scoped (reset on resume) while mutatedRun lives on the
	// session guard so a post-compaction segment still knows the run already
	// edited files.
	noWriteSteps := 0
	noWriteNudged := false
	noWriteNudge2Sent := false
	noWriteFinalNudged := false
	noWriteGraceSteps := 0
	// lastWriteAt is when the run last changed the workspace (write tool, or a
	// bash/download step whose git fingerprint changed). The wall-clock budget
	// is measured from here but only counts idle gaps (neither model generation
	// nor tool execution), so a slow reasoning model is never stopped for
	// thinking; a genuinely stuck run is bounded by the step limits instead.
	var lastWriteAt time.Time
	// toolBusySinceWrite accumulates time spent inside tools after the last
	// workspace change. The wall-clock no-write budget must exclude it: a
	// legitimate long build/test run is not idle spin and must not trigger the
	// final-summary nudge as soon as it finishes.
	var toolBusySinceWrite time.Duration
	// llmBusySinceWrite accumulates model generation time after the last
	// workspace change. A slow reasoning model can spend minutes per step;
	// that is not idle spin either, and counting it made the 5-minute budget
	// stop legitimate verification after a handful of steps (field 2026-12-11:
	// turn stopped at 3 steps with ~383 s of excluded tool time but ~2 min of
	// thinking per step).
	var llmBusySinceWrite time.Duration
	// wsFingerprint is the git dirty-state hash captured after the last write;
	// wsFingerprintValid is false outside git repositories, where bash changes
	// cannot be observed and only the step/time budgets apply.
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
		// workspace_changed is a progress reset (a bash/download step changed
		// the workspace after a write), not a guard trip: logging it at WARN
		// with the same "no-write guard" message made healthy runs look stuck.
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
	// Stop with incomplete todos is terminal: the todo list is a model-
	// maintained aid, so a prose final answer is never turned into an in-turn
	// retry. Field run 2026-12-16: a 35-minute turn ended 11 times in prose and
	// each stop was answered with another "Reminder #N" nudge (10 total), so
	// users saw a complete final answer followed by more reasoning and tool
	// calls over and over. Clients surface run_complete.incomplete_todos and
	// let the user decide whether to send "继续" (a fresh turn). The mid-run
	// reminders below keep the list fresh while the model is actually working.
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
	actedThisRun := false
	narrativeMax := a.maxNarrativeStopRetries
	if narrativeMax <= 0 {
		narrativeMax = 2
	}
	// A resumed turn usually still owes work on a list the previous turn left
	// half-done; state it up front instead of waiting for the first mid-run
	// reminder — by the time the model stops, the work is over and the only
	// write-back is a batch "all completed", while a stop must stay terminal.
	// The list may also belong to a task this prompt has nothing to do with,
	// so the turn-start wording stays conditional and lets the model judge
	// relevance (a prompt-keyword gate cannot: "继续" vs an unrelated Chinese
	// question are indistinguishable to any word list we would keep here).
	if toolInCatalogue(agentTools, tools.TodosToolName) {
		nudges = todoStateReminder(currentSession.Todos)
	}
	// A fresh turn resumed after a repetition stop starts with the persisted
	// signature window, so its first identical call would end the turn
	// immediately. Explain the stop once, on the wire only, before the model
	// picks its first action.
	if call.summarizeResumes == 0 && a.takeToolInputRepetitionStop(call.SessionID) {
		nudges = append(nudges, toolInputRepetitionResumeNudge()...)
	}

	// Context-estimate anchoring state (see the committedTokens block below).
	// anchoredInput is the REAL input-token count the provider reported for the
	// last request we successfully sent; 0 means "no anchor yet, do a full
	// recompute". sentMsgLen is the length of messages at that send, so the
	// next step can measure only what was appended since. This removes the
	// lossy char/4 heuristic's systematic undercount of CJK / JSON / code for
	// the bulk of the context.
	//
	// Seed the anchor from the session's last persisted REAL context size
	// (recorded by a prior successful turn, possibly in an earlier process).
	// On a resumed, already-large session this lets step 1's pre-send guard
	// fire off ground-truth instead of the lossy heuristic — which otherwise
	// under-counts, sails past the 70% guard, and only discovers the overflow
	// via a wasted provider round-trip (the exceed_context_size_error path).
	// The estimate below takes max(fresh recompute, anchor), so a stale-low or
	// zero seed can never LOWER the estimate; it only ever adds a real-data
	// floor.
	//
	// Cross-turn compensation: the persisted anchor is the input of the
	// previous turn's LAST request — recorded before that turn's final
	// assistant reply and this turn's user prompt existed. Both sit inside
	// the baseline (sentMsgLen) at seed time, so the delta mechanism counts
	// them as zero; without compensation the cross-turn estimate
	// systematically undercounts by those messages and the guard fires one
	// request too late — the oversized request that slips through is the one
	// that degrades quality.
	anchoredInput := currentSession.ContextTokens
	if anchoredInput > 0 {
		anchoredInput += crossTurnAnchorCompensation(messages)
	}
	sentMsgLen := len(messages)
	var prevRecall int64

	// Rail 3 passive-recall memoization state. The recall block is expensive
	// to recompute (retrieval + possible LLM query expansion) and every byte
	// of change invalidates provider prompt cache from its position onward,
	// so it is recomputed only at turn start, when a new user prompt is
	// folded in, or when the query focus drifted after
	// recallRecomputeInterval steps. Between recomputes the cached block is
	// reused byte-for-byte.
	var recallBlock string
	recallComputedStep := -1
	recallSig := ""

	// Project memory (cross-session tier): durable constraints/decisions
	// accumulated across this project's earlier sessions. Read ONCE per turn
	// and folded into the leading system message so the block stays
	// byte-stable across steps (prompt-cache friendly); it only changes when
	// a compaction synced new durable anchors.
	projectBlock := ""
	if a.ctxMgr != nil {
		projectBlock = a.ctxMgr.ProjectRender()
	}

	// Reasoning-effort plumbing: resolved once per turn and sent with every
	// request. reasoningOverrunRetries counts nudge recoveries from a reasoning
	// overrun (soft-cap trip or max_tokens truncation with zero output).
	reasoningEffort := effectiveReasoningEffort(largeModel)
	reasoningOverrunRetries := 0
	// streamInterruptRetries counts recoveries from a provider SSE stream that
	// was cut mid-generation (see maxStreamInterruptRetries).
	streamInterruptRetries := 0
	// loopErr carries a terminal error for a turn that exhausted its nudge
	// retries while the model produced no usable output (output degradation
	// or max_tokens truncation with zero text/tool calls). Surfacing it on
	// the RunComplete event turns the previous silent stop into a clear
	// client-visible message instead of an unexplained interruption.
	var loopErr error

	// stepIdx is declared outside the loop so that, after it finishes, we can
	// tell a natural budget exhaustion (stepIdx reaches maxAgentSteps) apart
	// from an explicit `break` (the model ended its turn, a tool failed hard,
	// a repeat loop was caught, or the 70% guard handed off to summarize).
	// Only exhaustion is surfaced as errStepCap.
	stepIdx := 0
stepLoop:
	for ; stepIdx < maxAgentSteps; stepIdx++ {
		// Check for cancellation before starting a new step. Cancel()
		// cancels genCtx; without this check the loop continues to the
		// next step even after the user cancelled (the previous step's
		// LLM stream or tool may have completed before the cancel took
		// effect, so the error-based exit paths don't fire).
		if err := genCtx.Err(); err != nil {
			return nil, shouldSummarize, err
		}
		// ---- PrepareStep equivalent ----
		// Fold any queued follow-up prompts into this turn.
		fold, canceledRunIDs := a.drainQueueForStep(call.SessionID)
		a.publishCanceledQueueDrops(canceledRunIDs)
		for _, queued := range fold {
			emitFold(queued, call.Trace)
			if _, createErr := a.createUserMessage(genCtx, queued); createErr != nil {
				return nil, shouldSummarize, createErr
			}
			messages = append(messages, a.wireMessageForFolded(queued))
		}

		// Compose the request: a SINGLE leading system message (optional
		// prompt prefix + system prompt folded together), then the running
		// conversation. Provider options / cache control are ignored for the
		// OpenAI-compatible transport.
		//
		// Some providers' chat templates (notably llama.cpp-served models such
		// as CoPaw-Flash) accept ONLY ONE system message and reject any request
		// whose messages array contains a second system block with the error
		// "System message must be at the beginning." Folding every
		// system-prefix block into one message keeps the request valid for
		// those strict templates while staying compatible with providers that
		// accept multiple system messages (they merge them anyway).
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

		// ---- Rail 3 auto-recall (strict, memoized) ----
		// Re-surface compressed-away history relevant to the CURRENT subtask
		// (composite query: user request + assistant focus + recent tool
		// calls). The strict path may legitimately return nothing. The block
		// is injected as an EPHEMERAL user message near the END of the wire
		// request (never persisted) instead of being folded into the leading
		// system message: a changing system prefix invalidates the provider's
		// prompt cache for the whole request, while a tail message only
		// invalidates the tail — and sits closer to the generation point.
		// Recall tokens count toward the 70% context limit.
		var committedTokens int64
		// Split the fixed prefix into its two halves so a step log answers
		// "the prefix grew" with whether it was the tool catalogue or the
		// system prompt (see prefixBudgetTokens / TestPrefixBudget).
		sysTokens := approxTokenCount(promptPrefix) + approxTokenCount(systemPrompt) + approxTokenCount(projectBlock)
		toolTokens := toolSchemaTokens(llmTools)
		committedTokens += sysTokens
		for _, m := range messages {
			committedTokens += approxTokenCount(m.RawText) + approxTokenCount(contentText(m.Content))
		}
		for _, n := range nudges {
			committedTokens += approxTokenCount(n.RawText) + approxTokenCount(contentText(n.Content))
		}
		// Every wire request also carries the tool catalogue's JSON schemas,
		// but the per-message estimate above never counted them. For a typical
		// 21-tool catalogue that is tens of thousands of tokens of fixed
		// overhead the overflow guard must see. Added BEFORE recall so the
		// recall budget is computed against the true remaining gap. (The
		// anchored estimate below uses the REAL input the provider reported,
		// which already embeds the tool schemas, so this addition applies to
		// the fresh recompute only.)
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
		// freshTokens is the heuristic sum before anchoring. Comparing it with
		// the provider's real count is the only way to learn how far the
		// estimator is off, which a post-compaction counter (no real usage to
		// anchor to) then applies through estimatePostSummarizePromptTokens.
		freshTokens := committedTokens
		// Anchor the estimate to a ground-truth input token count (the previous
		// step's real usage, or — at step 1 — the session's last persisted real
		// context size) plus only the tokens appended since. The lossy char/4
		// heuristic systematically undercounts CJK, JSON and code by ~2x;
		// anchoring removes that error for the bulk of the context. We take the
		// MAX of the fresh recompute and the anchored value so the anchor can
		// only ever RAISE the estimate toward reality, never lower it below the
		// conservative per-message sum. That keeps the 70% overflow guard from
		// being fooled into thinking there is headroom.
		if anchoredInput > 0 {
			anchoredEstimate := anchoredInput +
				messagesDeltaTokens(messages, sentMsgLen) +
				nudgesTokens(nudges) +
				(recalledTokens - prevRecall)
			if anchoredEstimate > committedTokens {
				committedTokens = anchoredEstimate
			}
		}
		// submittedTokens is the TRUE size of this wire request (committed
		// conversation + the ephemeral Rail-3 recall folded into the system
		// message). It is what ctx_tokens logs — the real "本次提交上下文总量".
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

		// ---- Pre-send context guard (70% rule) ----
		// Trigger summarization BEFORE sending a request that would exceed
		// 70% of the context window. The remaining 30% is reserved for model
		// output. committedTokens includes recall, so the total input is
		// accurately measured.
		if cw := int64(largeModel.ModelInfo.ContextWindow); cw != 0 {
			limit := a.summarizeLimit(cw)
			if committedTokens > limit {
				slog.Debug("Loop guard summarize trigger",
					"step", stepIdx+1, "committed", committedTokens,
					"limit", limit, "cw", cw)
				admlog.Emit(slog.LevelWarn, "context.guard", "context.guard.trip", "Context guard tripped", map[string]any{"committed": committedTokens, "limit": limit, "step": stepIdx + 1}, admlog.TraceFromContext(genCtx).With("step", stepIdx+1))
				shouldSummarize = true
				// Record how far this run got: Run's re-queue step uses it to
				// tell a compaction that bought a usable work window from one
				// that immediately refilled (see compactionProgressSteps).
				a.noteGuardTrip(call.SessionID, stepIdx+1)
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
		*currentAssistant = &assistantMsg

		// ---- Stream one generation step ----
		req := &llm.Request{
			Model:            modelID,
			Messages:         stepMessages,
			Tools:            llmTools,
			Temperature:      call.Temperature,
			TopP:             call.TopP,
			TopK:             call.TopK,
			FrequencyPenalty: call.FrequencyPenalty,
			PresencePenalty:  call.PresencePenalty,
			// Reasoning volume is governed by the user-selected effort
			// (low/medium/high, resolved with model defaults) instead of a
			// local output-length cap; empty means the parameter is omitted.
			ReasoningEffort: reasoningEffort,
			Thinking:        effectiveThinking(largeModel),
		}
		// opencode Console Go (https://opencode.ai/zen/go/...) requires a
		// stable x-opencode-session header per conversation for routing.
		// Without it the gateway rejects every request with
		// MissingSessionID and the run aborts before any output.
		applyOpenCodeSessionHeader(req, largeModel.Client, call.SessionID)

		pendingToolCalls := map[string]llm.ToolCall{}
		stepToolCallOrder := []string{}
		var stepText strings.Builder
		// totalTextStart lets a discarded duplicate step rewind the turn's
		// accumulated text so it never reaches the final AgentResult.
		totalTextStart := totalText.Len()
		// Per-step output-degradation watchdog. It accumulates the step's
		// streamed output (reasoning + text) and trips when the model exceeds
		// its soft reasoning budget or verbatim-repeats itself without
		// producing anything usable. The handlers below feed it and abort the
		// stream with errOutputDegraded when it fires (see the client.Stream
		// handling further down), which triggers a nudge retry.
		det := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}

		// No-visible-output bookkeeping for this step: stepStart anchors the
		// elapsed-time note and thinkingNotifyAt throttles the TypeAgentThinking
		// publishes. The step is never aborted on a timer — a model may think
		// for as long as it needs; only the char budget above bounds it.
		stepStart := time.Now()
		thinkingNotifyAt := stepStart
		// notifyThinking publishes a "still thinking" event for interactive
		// clients when a step has been reasoning without visible output for
		// at least thinkingNotifyInterval. Non-blocking and lossy by design.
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
				// The model is emitting reasoning but no text or tool call
				// yet. Periodically reassure the UI; a step is never aborted on
				// elapsed time, so the model may keep thinking until it either
				// produces something usable or trips the token budget above.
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
					// Some OpenAI-compatible servers (notably local llama.cpp
					// style backends) ignore stream_options and report no usage.
					// Estimate locally so ContextTokens is never overwritten with
					// zero and the 70% guard keeps a usable anchor: the request
					// size was already computed before sending (committedTokens)
					// and the output size from the streamed step text.
					usage = fantasy.Usage{
						InputTokens:  submittedTokens,
						OutputTokens: approxTokenCount(stepText.String()),
					}
					usage.TotalTokens = usage.InputTokens + usage.OutputTokens
					estimated = true
				}
				// Record the current request's context size. Each main-loop
				// step resends the full conversation, so this input token count
				// is the live context window usage the TUI should display
				// (distinct from the cumulative PromptTokens running total).
				updatedSession.ContextTokens = usage.InputTokens + usage.CacheReadTokens
				a.updateSessionUsage(largeModel, &updatedSession, usage, a.openrouterCost(stepResult.ProviderMetadata), estimated)
				sessionLock.Unlock()

				*currentSession = updatedSession
				if !estimated {
					a.recordEstimateScale(call.SessionID, freshTokens, updatedSession.ContextTokens)
				}
				a.sessions.UpdateRuntimeUsage(genCtx, call.SessionID, updatedSession.ContextTokens, updatedSession.Cost, updatedSession.EstimatedUsage)
				// Anchor the next step's context-size estimate to this step's REAL
				// input token count so the 70% overflow guard is not fooled by the
				// lossy char/4 heuristic (see the committedTokens anchor block).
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

		// Per-step request trace. est_input_tokens is the locally-estimated
		// submitted-context total (system prompt + prompt prefix + Rail-3
		// recall + full running conversation incl. prior tool results), i.e.
		// how full the window is for this request — the primary signal for
		// context-overflow triage. max_output_tokens is the model's output
		// token ceiling for this request.
		// Record the request size we are about to send so the next step can
		// measure only what is appended afterwards (see the committedTokens
		// anchor above). Captured here, after the pre-send guard has passed.
		sentMsgLen = len(messages)

		// prefix_sha identifies the byte-stable part of the request (tool
		// catalogue + leading system message). It is constant across the steps
		// of a turn by design: a changing value means the provider's prompt
		// cache is invalidated and every earlier token is billed again, so it
		// is the fastest way to spot the regression.
		prefixSHA := shortDigest(toolsDigest, sysBuilder.String())

		stepStart = time.Now()
		admlog.Emit(slog.LevelInfo, "llm.step", "llm.step.request", "Loop step request", map[string]any{
			"step": stepIdx + 1, "model": modelID, "est_input_tokens": submittedTokens,
			"message_count": len(stepMessages), "tool_count": len(llmTools), "prefix_sha": prefixSHA,
			"max_output_tokens": derefMaxTokens(maxOutputTokens), "tool_tokens": toolTokens, "sys_tokens": sysTokens,
		}, admlog.TraceFromContext(stepCtx).With("step", stepIdx+1).With("model", modelID))

		// Remember how many step results existed before this stream so we can
		// detect a stream that completes without emitting a StepFinish (an empty
		// response): in that case no new entry is appended and indexing steps
		// below would panic on the first step (or read a stale prior step).
		stepsBefore := len(steps)
		// Generation time is not idle spin: exclude it from the no-write time
		// budget alongside tool execution (a slow reasoning model can spend
		// minutes per step without that meaning it is stuck).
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
				// The model produced a large volume of output (typically
				// reasoning) without ever yielding text or a tool call — it
				// blew its soft reasoning budget or is verbatim-looping. Drop
				// the dangling assistant message (it carries only reasoning)
				// so the session doesn't keep a confusing "thinking…" bubble
				// with no conclusion, then nudge the model once to stop
				// reasoning and produce output instead of killing the turn.
				if *currentAssistant != nil {
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Agent loop: failed to delete degraded assistant message", "error", delErr)
					}
					*currentAssistant = nil
				}
				if reasoningOverrunRetries < maxReasoningOverrunRetries {
					reasoningOverrunRetries++
					// Tell interactive clients why the bubble vanished. Only on a
					// real retry: the exhausted branch below ends the turn with an
					// error instead of regenerating.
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
				// The provider's SSE stream was cut mid-generation (idle timeout,
				// connection reset, proxy drop) — not a model output problem. The
				// dangling assistant message carries half-streamed content that
				// would corrupt the next request's history, so discard it, then
				// re-queue the step with a fresh request and a short backoff.
				// Exhausting the budget surfaces the real error (clear diagnosis,
				// e.g. "stream interrupted: stream idle timeout ...") instead of
				// silently ending the turn.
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
					// Notify only when the step is actually re-queued: the exhausted
					// branch below ends the turn with the real error instead.
					a.notifyDiscard(call, discardStreamInterrupted)
					slog.Warn("Agent loop: stream interrupted, retrying step",
						"attempt", streamInterruptRetries,
						"step", stepIdx+1, "model", modelID, "error", err.Error())
					// Backoff between attempts, but stay cancellation-aware: a
					// user cancel during the wait must abort promptly, not block
					// for the full delay.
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
				// Mirror the pre-send guard: drop the empty assistant message
				// we just created for this (never-sent) step and let the caller
				// compact the context and re-queue the turn. Retrying the same
				// oversized request cannot succeed, so summarization is the fix.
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

		// Gate ①: cap tool calls per step. Local / small models that emit a
		// huge batch of tool calls in one response blow their output token
		// budget and get truncated mid-call (finish_reason="length"), which
		// cascades into malformed JSON, orphaned tool calls, and summarize
		// thrash. Capping the batch forces the work to spread across more
		// steps, each bounded, so the generator stays under its limit and
		// every call is actually executed. Calls beyond the cap are dropped
		// cleanly: they never enter the conversation, so they cannot become
		// orphaned tool_call_ids needing synthetic results.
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
			// Keep the persisted assistant message consistent with what we
			// keep: drop the overflow calls so the stored message and the wire
			// message agree and no orphaned tool_call_id is left dangling.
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
				tr := admlog.TraceFromContext(genCtx).With("step", stepIdx+1).With("tool_call", id)
				finishRejectedTool(tr, tc.Name, "dropped_cap", len(tc.Input))
				delete(pendingToolCalls, id)
				delete(sanitizedToolCalls, id)
			}
		}

		if len(steps) == stepsBefore && len(stepToolCallOrder) > 0 && *currentAssistant != nil {
			// Some providers finish the HTTP/SSE stream after delivering complete
			// tool calls but omit the terminal finish_reason chunk. Preserve and
			// execute calls that reached ToolCall (Finished=true); discard only
			// partial ToolInputStart fragments, which are not safe to run. This
			// repair runs BEFORE the assistant turn is appended to the running
			// conversation so the wire message and the persisted message carry
			// the same (filtered) tool-call set.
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

		// Append the assistant turn to the running conversation for the next step.
		assistantLLM := llm.Message{Role: llm.RoleAssistant}
		if stepText.Len() > 0 {
			assistantLLM.RawText = stepText.String()
		}
		if *currentAssistant != nil {
			// Thinking-mode chain-of-thought must ride along with the wire
			// assistant message: providers (e.g. DeepSeek-style gateways)
			// require reasoning_content to be passed back verbatim whenever a
			// tool call is involved, or they reject the request with a 400.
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
			// The provider's stream completed without emitting a StepFinish and
			// without any complete tool call we can safely execute. End the turn
			// instead of indexing a stale step or leaving partial tool calls.
			slog.Warn("Agent loop: stream produced no step result, ending turn",
				"step", stepIdx+1, "model", modelID,
				"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
			if *currentAssistant != nil {
				if stepText.Len() == 0 && len(stepToolCallOrder) == 0 {
					// Nothing usable was produced: drop the empty assistant message
					// so the session doesn't keep a blank bubble.
					if delErr := a.messages.Delete(genCtx, (*currentAssistant).ID); delErr != nil {
						slog.Warn("Agent loop: failed to delete empty assistant message", "error", delErr)
					}
					*currentAssistant = nil
				} else {
					// Narrative text without a finish marker is still useful. Keep it
					// and stamp a terminal reason after partial calls were removed.
					(*currentAssistant).AddFinish(message.FinishReasonUnknown, "", "")
					if updErr := a.messages.Update(genCtx, **currentAssistant); updErr != nil {
						slog.Warn("Agent loop: failed to finalize assistant message", "error", updErr)
					}
				}
			}
			break stepLoop
		}

		lastStep := steps[len(steps)-1]
		// Names of the tools this step requested, so the flow reads as a
		// sequence of "model asked for X, Y" without piecing it together from
		// scattered lines.
		stepToolNames := make([]string, 0, len(stepToolCallOrder))
		for _, id := range stepToolCallOrder {
			stepToolNames = append(stepToolNames, pendingToolCalls[id].Name)
		}
		// reasoning_bytes used to be hardcoded to 0, which made post-mortems of
		// reasoning-only overruns blind (only output_tokens hinted at the
		// volume). The reasoning part accumulates every streamed delta, so its
		// byte length is the exact figure for this step.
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

		// ---- Immediate degradation correction ----
		// A model that has started repeating itself keeps producing the same
		// reasoning text and often the same tool batch. Detect the first repeat
		// here, BEFORE the tools run: the duplicate step is discarded so it
		// cannot poison the history, then the turn gets one corrective retry,
		// one forced compaction, and finally ends.
		stepCalls := make([]llm.ToolCall, 0, len(stepToolCallOrder))
		for _, id := range stepToolCallOrder {
			stepCalls = append(stepCalls, pendingToolCalls[id])
		}
		// job_output-only steps are waiting, not degenerating: a repeated
		// "still running" reply is expected. Completed polls are still counted
		// by the post-tool tool-input guard below.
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
				slog.Warn("Agent loop: model hit max_tokens mid tool call, executing tool calls before resuming",
					"step", stepIdx+1, "model", modelID,
					"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
				// Fall through to tool execution; the loop continues.
			} else if stepText.Len() > 0 {
				slog.Warn("Agent loop: model hit max_tokens, resuming generation",
					"step", stepIdx+1, "model", modelID,
					"text_bytes", stepText.Len(), "tool_calls", len(stepToolCallOrder))
				continue
			} else if reasoningOverrunRetries < maxReasoningOverrunRetries {
				// The model burned its entire output budget (typically on
				// reasoning a provider refused to bound via reasoning_effort)
				// without producing any text or tool call. Drop this step —
				// pop the empty assistant turn appended above and delete the
				// reasoning-only persisted message — and nudge once before
				// giving up.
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
			// Local / small models occasionally emit a fully empty "stop"
			// response (no text AND no tool calls) mid-task instead of a real
			// final answer. Treat it as a transient failure and retry with a
			// nudge rather than silently ending the turn with no output.
			if stepText.Len() == 0 && len(stepToolCallOrder) == 0 &&
				emptyStopRetries < maxEmptyStopRetries {
				emptyStopRetries++
				slog.Debug("Loop empty stop retry", "attempt", emptyStopRetries, "step", stepIdx+1)
				slog.Warn("Agent loop: model returned empty stop, retrying with nudge",
					"attempt", emptyStopRetries, "model", modelID, "step", stepIdx+1)
				nudges = emptyStopNudge()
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
				// Non-coding prompts (e.g. "what's the weather?", "explain this
				// concept") are expected to be answered in prose. Don't force a
				// tool call; weak models otherwise invent irrelevant calls like
				// bash curl that just get rejected. Leftover todos never turn a
				// narrative stop into a retry here either.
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
			// Incomplete todos are reported to clients (run_complete.incomplete_todos)
			// and do NOT trigger another in-turn nudge. Forcing continuation on a
			// stop reinterpreted every final answer as premature and produced
			// repeated answer -> reasoning loops (2026-12-16 field log: 11 prose
			// stops and 10 nudges in one 35-minute turn; the lifetime cap was the
			// only thing that ended it). The user can send "继续" for a fresh turn.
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

		// A productive step clears any pending nudges so they don't accumulate
		// in the (wire-only) request history on subsequent steps.
		nudges = nil

		// Time spent inside this step's tools. The no-write time budget must
		// exclude it: a legitimate long build/test is not idle spin.
		toolExecStart := time.Now()
		// ---- Execute tool calls ----
		stopTurn := false
		var stepToolOutTokens int64
		// stepRC accumulates this step's tool calls paired with their results
		// so the loop detector / failure breaker (below) can inspect them.
		stepRC := fantasy.ResponseContent{}
		// unavailableThisStep counts, per requested name, the calls in this step
		// that matched nothing in the catalogue (a hallucinated name, or a tool
		// a restricted mode removed). stepMadeProgress records that a real tool
		// ran successfully, which clears the missing-tool counters below.
		unavailableThisStep := make(map[string]int)
		stepMadeProgress := false
		stepWrote := false
		stepMutatedNonWrite := false
		// Resolve every call against the catalogue first (pure lookup, no
		// side effects), then execute in order-preserving segments: a maximal
		// run of read-only calls (parallelSafeTools) runs concurrently with a
		// bound, while mutating calls run alone so the serial path's ordering
		// guarantees hold — a view emitted after an edit in the same step
		// still sees post-edit content. The post-processing loop below walks
		// the model's original call order, so the transcript, wire messages
		// and failure counters behave exactly as before.
		resolvedCalls := make([]resolvedToolCall, 0, len(stepToolCallOrder))
		for _, id := range stepToolCallOrder {
			tc := pendingToolCalls[id]
			tool := findToolByName(agentTools, tc.Name)
			toolName := tc.Name
			aliased := false
			if tool == nil {
				// The model asked for a name this session does not have, but it
				// may have meant a real tool (read_file → view, shell → bash).
				// Resolving the alias keeps a one-word naming difference from
				// costing a whole self-correction step.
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
				// A tool the model asked for is not in this session's
				// catalogue. This is deterministic — retrying can never
				// succeed (e.g. the catalogue dropped edit/write, or
				// the model hallucinated a tool name), so the result is
				// phrased to make the model self-correct on the first hit
				// instead of spinning until the circuit breaker trips. The
				// "Tool not found:" prefix is load-bearing: GUI clients key
				// off it to hide these non-actionable failures.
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
				// Deliberately not counted as a consecutive tool failure: an
				// absent name never starts working, so it must not look like a
				// flaky tool the model should retry later.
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
				// If the tool failed because the run context was cancelled
				// (user cancel), exit the loop immediately instead of
				// treating the cancellation as a recoverable tool error
				// and continuing to the next step.
				if errors.Is(res.runErr, context.Canceled) || errors.Is(res.runErr, context.DeadlineExceeded) {
					if cerr := genCtx.Err(); cerr != nil {
						return nil, shouldSummarize, cerr
					}
				}
				res.resp = fantasy.NewTextErrorResponse(fmt.Sprintf("tool execution error: %v", res.runErr))
			}
			resp := res.resp
			toolName := rc.toolName
			if sanitizedToolCalls[tc.ID] {
				resp.Content = "Tool call failed: arguments were not valid JSON. Please check your tool call format and try again."
				resp.IsError = true
			}
			if resp.StopTurn {
				stopTurn = true
			}
			// Per-tool result trace: what ran, how much context it produced
			// (tool_result_tokens = what actually enters the next request), whether
			// it was compressed, whether it errored, and how long it took. This
			// is the "调用了什么工具 / 工具输出了多少上下文" signal.
			outTokens := approxTokenCount(resp.Content)
			stepToolOutTokens += outTokens
			// Feed the loop detector + failure breaker: record this
			// call/result and track per-tool consecutive failures. Keyed by the
			// tool that actually ran rather than the name the model asked for:
			// an aliased call (read_file → view) must bump, and a success must
			// clear, the canonical entry — otherwise a stale count keeps the
			// breaker warning about a tool that just worked, under a name the
			// model never sees in its catalogue.
			if resp.IsError {
				if countsAsToolFailure(toolName, resp.Content) {
					consecutiveToolFailures[toolName]++
				} else {
					// A coordination rejection (stale read, or write on a file
					// created outside the edit tools) resolves with one retry,
					// and writers outside the edit tools (gofmt through bash,
					// an IDE save, a sibling session) can trigger it with no
					// model error at all. Counting it would let a formatter or
					// a scaffold push a healthy edit tool into the
					// nudge-then-hard-stop breaker below. See
					// countsAsToolFailure.
					consecutiveToolFailures[toolName] = 0
				}
			} else {
				consecutiveToolFailures[toolName] = 0
				stepMadeProgress = true
				if isWriteToolName(toolName) {
					stepWrote = true
				}
				// bash/download are state-mutating tools that can change the
				// workspace without being file-write tools. Only these steps are
				// worth a git fingerprint probe in the guard below.
				if isMutatingToolName(toolName) && !isWriteToolName(toolName) {
					stepMutatedNonWrite = true
				}
				// Mid-run reminder pacing: a `todos` write-back resets the
				// window (the model just reported progress itself), otherwise
				// every successful mutation brings the next reminder closer.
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
			// Validation failures reject the call before it runs (dur_ms=0) and
			// their text names the offending parameter. Only errored results are
			// classified: instant in-memory tools (todos, view) also finish with
			// dur_ms=0, and tagging them as validation made the log read like a
			// wall of failures. Execution errors keep their raw text out of the
			// log (fetch URLs or command output can carry credentials), but still
			// carry a stable classification and content hash so timeouts, proxy
			// failures, HTTP statuses and connection errors are distinguishable:
			// an unclassified "error=true" was impossible to diagnose.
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
			// Tool results become the NEXT request's input; the pre-send guard
			// accounts for them via messagesDeltaTokens over the appended
			// messages, so no session counter needs adjusting here.
		}

		// Step-level tool summary: total context all tools in this step added
		// to the next request. Lets you spot a step that ballooned the window
		// at a glance without summing per-tool lines by hand.
		if len(stepToolCallOrder) > 0 {
			slog.Info("Loop step tools done",
				"step", stepIdx+1,
				"tools_run", len(stepToolCallOrder),
				"tool_result_tokens_total", stepToolOutTokens)
		}

		if stopTurn {
			break
		}
		toolExecDuration := time.Since(toolExecStart)
		// Tool time counts toward the no-write budget's exclusion set even for
		// steps exempted as background-job waits: the wall clock still runs
		// during the wait, so skipping it would charge the whole wait as idle
		// on the next non-exempt step and trip the time budget right after a
		// legitimate build/test. A write step resets the counter below.
		if len(stepToolCallOrder) > 0 {
			toolBusySinceWrite += toolExecDuration
		}

		// ---- Session-level repetition / no-progress guard ----
		// These signals are persisted on the session agent (see
		// loop_detection.go), so a loop that survives a turn boundary or a
		// compaction is still recognised.
		// A pending job poll is waiting, not spinning; it is exempt from all
		// three signals while it keeps the same companion command. Blocking
		// waits are bounded by the wall-clock budget; non-blocking polls are
		// nudged to wait=true and capped by jobPollQuickMaxSteps.
		pendingPoll := false
		pollCompanion := ""
		if len(stepToolCallOrder) > 0 {
			pendingPoll, pollCompanion = isPendingJobPoll(stepRC)
		}
		// A changed companion command still counts toward the wait cap but is
		// not exempt from the repeat/no-write guards: only the same status
		// check is "waiting", a different command is real work.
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
			// A bash/download step can be the actual code change. Only probe the
			// git fingerprint for those steps, and only once the run has already
			// changed something: read-only steps cannot mutate the workspace.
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
					// Baseline after the write so the next bash/download step
					// that changes files is detected as progress instead of
					// being absorbed into the first observation.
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
					// Resumed mid-run (compaction) without a local write step:
					// start the time budget now rather than treating it as
					// infinitely old. The busy counters start with this
					// invocation, so any time they already accumulated belongs
					// before the anchor and must not be subtracted from the new
					// window (it would under-count idle for the whole segment).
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
				// A negative time budget disables the wall-clock limit (same
				// convention as job_wait_time_budget_ms); the nudges and the step
				// cap above still apply.
				timeBudgetHit := noWriteLimits.timeBudget > 0 && idleElapsed >= noWriteLimits.timeBudget
				if noWriteSteps >= noWriteLimits.hardStopAfter || timeBudgetHit {
					if !noWriteFinalNudged {
						// P2: give the model exactly one step to summarize or
						// write. Ending immediately throws away everything it
						// learned during the verification phase.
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

			// Identical *failing* calls are the consecutive-failure breaker's
			// job (nudge at 3, hard stop at 5). Counting them here would
			// pre-empt that more specific mechanism, so only tool-input
			// repeats of a step that actually did something are a loop signal.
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
						// A different signature broke the streak; a later one
						// deserves its own warning.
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

		// Missing-tool tracking, folded step by step so the nudge below only
		// fires while the model is genuinely stuck on a name that cannot exist
		// (i.e. it asks again in a later step). A one-off hallucination is
		// already answered by the "Tool not found" result, and letting the
		// counter live on would re-inject the same instruction long after the
		// model switched to a tool that works.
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

		// Circuit breaker: a single tool failing repeatedly is almost
		// always a hard error (e.g. web_search timing out), not something
		// the model can fix by retrying. Nudge it to switch tools / answer
		// with what it has; if it still won't stop, end the turn.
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

		// Mid-run todo progress reminder: the model has done real work without
		// writing the list back. Injected at the TAIL of the next request
		// (never persisted, never touching the system prefix), so it costs a
		// few dozen tokens and no prompt-cache invalidation of the prefix.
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

		// StopWhen: context-window auto-summarize takes effect after the
		// tools for this step have executed, matching fantasy's ordering.
		if shouldSummarize {
			break
		}
	}

	// A turn that ran the step loop to exhaustion while the model was still
	// working is a silent interruption in disguise: surface it as errStepCap so
	// clients can prompt the user to continue. All other exits break out of the
	// loop with stepIdx < maxAgentSteps, so they are never mislabelled here.
	// Cancellation and summarize hand-off already have their own terminal
	// signals and must not be reported as a step cap.
	if capErr := stepCapError(stepIdx, loopErr, shouldSummarize, genCtx.Err()); capErr != nil {
		slog.Warn("Agent loop: reached max step cap while the model was still working",
			"steps", stepIdx, "max_steps", maxAgentSteps, "model", modelID)
		loopErr = capErr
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
	return result, shouldSummarize, loopErr
}

// resolvedToolCall pairs one step tool call with its resolved catalogue
// entry (after alias mapping), ready for execution.
type resolvedToolCall struct {
	id       string
	tc       llm.ToolCall
	tool     fantasy.AgentTool
	toolName string
	aliased  bool
}

// toolExecResult carries one executed tool call's outcome back to the
// ordered post-processing loop. Each entry is written only by the goroutine
// (or serial caller) that ran the call and read only after the segment
// joins, so it needs no locking.
type toolExecResult struct {
	resp       fantasy.ToolResponse
	runErr     error
	durMs      int64
	compressed bool
	rawTokens  int64
}

// parallelSafeTools lists tools whose concurrent execution is safe: none of
// them mutates working-tree or session state, so overlapping a run of them
// preserves every ordering guarantee the serial path had. Anything absent
// from this set — mutating tools (edit/write/bash/download/agent), stateful
// tools (todos/job_kill) and every MCP tool, whose names are dynamic —
// executes serially.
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
}

// maxParallelToolCalls bounds how many read-only calls from one step run
// at the same time.
const maxParallelToolCalls = 4

// executeToolCall runs one resolved tool call to completion — including
// oversized-result compression, so that LLM round trip overlaps too — and
// returns the outcome for ordered post-processing. It never touches shared
// loop state.
func (a *sessionAgent) executeToolCall(genCtx, stepCtx context.Context, stepIdx int, largeModel Model, rc resolvedToolCall) (res *toolExecResult) {
	res = &toolExecResult{}
	toolStart := time.Now()
	toolCtx, toolCancel := context.WithTimeout(stepCtx, toolExecutionTimeout)
	toolInput := string(rc.tc.Input)
	if rc.aliased {
		// Aliased calls come from models that spell numbers as strings
		// ("limit": "80"); the canonical tool decodes strict ints.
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
	// Compress oversized tool results at ingress so a single huge result
	// (e.g. a large grep/view) can never enter history raw and blow the
	// context window. The compressed text replaces the raw content; the
	// original can be re-fetched by re-running the tool if exact data is
	// needed later.
	if !resp.IsError {
		thr := deriveToolResultCompressThreshold(largeModel.ModelInfo.ContextWindow)
		if est := approxTokenCount(resp.Content); est > int64(thr) {
			// The gain check belongs here, not only inside
			// compressToolResult: a single-line dump has no "bulk
			// middle" to abstract, so that function returns the content
			// unchanged — and tagging it "compressed" then claimed a
			// saving that never happened (~3012→3012 tokens in the
			// field). No reduction → deterministic truncation below.
			if comp, cErr := a.compressToolResult(genCtx, resp.Content); cErr == nil && compressionReduces(resp.Content, comp) {
				resp.Content = fmt.Sprintf("[compressed tool output, ~%d→%d tokens]\n%s",
					est, approxTokenCount(comp), comp)
				res.rawTokens = est
				res.compressed = true
			} else {
				// The abstraction pass failed (provider error, cancel).
				// Never let the raw dump enter history: cut it
				// deterministically instead. This is what let 10k+ token
				// tool results through per step in the local-model runs,
				// forcing a compaction every ~4 steps.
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

// wireMessageForFolded builds the wire user message for a queued prompt folded
// into the active turn. It must carry the call's InlineFiles: for a
// vision-capable main model ingestAttachments already moved the image base64
// out of the attachment content (and injects no vision guidance), so dropping
// it here would make a folded-in image completely invisible to the model.
func (a *sessionAgent) wireMessageForFolded(queued SessionAgentCall) llm.Message {
	return a.buildCurrentUserMessage(queued, queued.InlineFiles)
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

// isLikelyCodingTask reports whether a user prompt is asking for a code or
// file-system action that should be performed with tools. It is intentionally
// conservative: general questions ("what's the weather?", "explain this
// concept") return false, while requests to edit/fix/create project files
// return true.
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
	// File paths or backslash-separated Windows paths strongly imply a
	// coding/file task.
	if strings.Contains(p, "/") || strings.Contains(p, "\\") {
		return true
	}
	return false
}

// emptyStopNudge builds the nudge sent when the model returns a fully empty
// "stop" response (no text and no tool calls) and we want it to try again.
// resumeContinuationNudge pushes a run that was interrupted by a compaction to
// keep working. The summary lists the unfinished steps, so a bare
// acknowledgement is a status line about the interruption, not an answer.
func resumeContinuationNudge() []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: "Your previous turn was interrupted by context compaction and resumed from the summary. The task is NOT finished." +
			" Continue with the next unfinished step now by calling the tool it needs; do not reply with a bare acknowledgement or status line.",
	}}
}

// isBareAcknowledgement reports whether text is too short and unstructured to
// be a real final answer ("OK", "Done", "已完成"). Used to catch a resumed run
// that stops at an acknowledgement instead of continuing the task.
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

// notifyDiscard publishes a discard notice for interactive clients when the loop
// throws away the current step's partial output and retries it, so they can label
// the vanishing bubble (and drop their own content-based fallback). Called on the
// retry path only. token is one of the discardReasoningOverrun /
// discardStreamInterrupted constants declared next to the discard-notice
// block above.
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

// reasoningOverrunNudge builds the wire-only nudge sent when the model consumed
// a large reasoning budget (soft-cap trip) or its entire output budget
// (max_tokens truncation) without producing any text or tool call. It pushes
// the model to stop deliberating and act.
func reasoningOverrunNudge() []llm.Message {
	return []llm.Message{{
		Role:    llm.RoleUser,
		RawText: "You have produced a very large amount of internal reasoning without any answer or tool call. Stop reasoning now. Immediately either call the single most appropriate tool, or write your conclusion/plan as plain text based on what you already know. Keep further reasoning to a few sentences at most.",
	}}
}

// narrativeStopNudge builds the nudge sent when the model replied with prose
// but called no tools on a coding task, pushing it to actually act via tools.
func narrativeStopNudge() []llm.Message {
	return []llm.Message{{
		Role:    llm.RoleUser,
		RawText: "You stopped and replied with text but called no tools. As a coding agent you must actually execute tools (read files, search, run shell, edit code) to complete the task — do not just describe what to do. To fetch a URL or web content, use the fetch tool; never run curl via bash. Continue now by calling the appropriate tool.",
	}}
}

// todoStateReminder renders the up-front (turn start) status line. Unlike
// todoProgressReminder it is worded conditionally: the list may belong to a task
// this prompt has nothing to do with (a turn interrupted mid-list, then the user
// changed topic), and only the model can tell whether the current request
// continues it. Gating on prompt keywords instead is not viable here — the
// server-side heuristic (isLikelyCodingTask) knows only English action words, so
// a Chinese "继续" and an unrelated Chinese question look identical to it.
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

// todoProgressReminder builds the wire-only reminder that re-surfaces the live
// todo list mid-run. Field logs show why it exists: the model's only in-context
// trace of the list is its own earlier `todos` call, so long turns drift into a
// single batch write-back at the very end and the UI sits at 0/N throughout
// (2026-11-09 19:40: one call at step 18, then 83 steps with none). The text
// therefore has to (a) state the current counts so the model can see it is
// behind, (b) name the `todos` tool explicitly — a generic "keep working" line
// gets read as "re-verify with bash" (2026-10-28 field log) — and (c)
// forbid batching, which is the actual failure mode.
//
// Returns nil when there is nothing to report (empty list or everything done):
// an all-completed list needs no reminder, and nudging an empty one would
// contradict the "create a list if useful" guidance.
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

// todoStatusLine renders "N/M completed (i in progress, p pending)" plus the
// item to act on next, so the model never has to recall the list itself.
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

// recallContextForStep returns a formatted recall block containing the most
// relevant archived history for the CURRENT subtask, or "" when recall is
// disabled, no manager is wired, nothing has been archived, or — the common
// strict-path outcome — nothing archived is relevant enough.
//
// It implements the strict passive-injection track:
//
//   - Composite query: latest user request (primary, double weight) plus the
//     model's current focus (last assistant text tail, recent tool calls), so
//     recall follows the subtask instead of staying anchored to the opening
//     prompt for the whole run.
//   - Relevance floor + relative threshold (see railctx.RecallStrict): an
//     empty result is preferred over injecting the least-irrelevant entry.
//   - Hard quota: min(gap to the 70%% limit, recallBudgetRatio of the context
//     window), at most strict-path max entries, each entry truncated and
//     stamped with its archive turn/date so the model treats it as a
//     possibly-stale snapshot.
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

	// Quota: recall may fill the gap to the 70%% input limit, but never more
	// than recallBudgetRatio of the window — recall is a supporting signal,
	// not the payload.
	cw := int64(largeModel.ModelInfo.ContextWindow)
	limit := a.summarizeLimit(cw)
	budget := limit - committedTokens
	if cap := int64(float64(cw) * recallBudgetRatio); cw > 0 && budget > cap {
		budget = cap
	}
	if budget <= 0 {
		return ""
	}

	// Exclusion: the first user-role message carries the summary (with any
	// carried-forward prior summaries) after compression; entries whose text
	// already lives there verbatim must not be injected twice.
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

// Passive-recall tuning constants.
const (
	// recallBudgetRatio caps auto-injected recall at this share of the
	// context window regardless of how much gap remains under the 70%% input
	// limit. The old behaviour (fill the whole gap) flooded early-session
	// requests with weakly-related history.
	recallBudgetRatio = 0.08
	// recallMaxEntryRatio truncates a single recalled entry so one giant
	// archived dump cannot consume the whole recall quota.
	recallMaxEntryRatio = 0.015
	// recallRecomputeInterval is the minimum number of steps between recall
	// recomputes triggered by query-focus drift (turn start and new folded
	// user prompts always recompute). Keeping the block byte-stable between
	// recomputes preserves the provider prompt cache.
	recallRecomputeInterval = 4
	// recallAssistantTailChars bounds how much of the last assistant text is
	// used as a query source.
	recallAssistantTailChars = 800
	// recallToolCallArgChars bounds how much of a tool call's raw input is
	// used as a query source.
	recallToolCallArgChars = 300
)

// formatRecallHeader renders the freshness stamp of a recalled entry. A
// negative turn marks an anchor evicted from Rail 0 (no message turn).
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

// recallQuerySources assembles the composite recall query for the current
// step: the latest user request first (primary), then the model's current
// focus — the tail of the last assistant text and the most recent tool calls
// (name + truncated arguments). Empty sources are dropped.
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

// lastAssistantTail returns the trailing portion of the most recent assistant
// text — the best cheap proxy for what the model is working on right now.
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

// recentToolCallsQuery joins the most recent (up to two) tool calls into one
// query source: the tool names plus truncated raw arguments carry the exact
// entities (paths, symbols, patterns) the model is operating on.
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
//
// Reasoning-only assistant turns are dropped (see dropReasoningOnlyAssistant):
// they carry neither content nor tool calls, which strict OpenAI-compatible
// upstreams reject outright. Every caller of this function builds a request
// body, so filtering here keeps both the agentic loop and the summarizer from
// ever sending that shape.
func fantasyMessagesToLLM(msgs []fantasy.Message, supportsImages bool) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	// pendingMedia collects tool-result images seen so far; they are flushed as
	// one synthetic user message once the run of tool messages ends, so the
	// tool messages stay adjacent to their assistant tool calls.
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
				// Thinking-mode chain-of-thought. Kept in the dedicated
				// reasoning_content field (not as plain content text) so it
				// can be passed back to the provider on later requests.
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
	flushMedia()
	return dropReasoningOnlyAssistant(out)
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
//   - Assistant turns whose only payload is reasoning are dropped. A turn
//     canceled while the model was still thinking is persisted with reasoning
//     and nothing else; on the wire it would carry neither content nor tool
//     calls, which strict OpenAI-compatible upstreams reject.
//
// The repair runs on a copy of the running conversation; the canonical
// session history is untouched.
func normalizeMessagesForWire(msgs []llm.Message) []llm.Message {
	if len(msgs) == 0 {
		return msgs
	}

	// 0. Drop reasoning-only assistant turns before anything else. A turn
	//    canceled mid-thinking stays in the persisted history with reasoning as
	//    its only part, and a step that streamed reasoning but produced no text
	//    or tool call can leave one in the running conversation too. Both would
	//    serialize with neither content nor tool_calls — a shape strict
	//    OpenAI-compatible upstreams reject with "Invalid assistant message:
	//    content or tool_calls must be set", failing every later request once
	//    one lands in history and locking the session.
	msgs = dropReasoningOnlyAssistant(msgs)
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
	if m.Reasoning != "" {
		if prev.Reasoning != "" {
			prev.Reasoning += "\n" + m.Reasoning
		} else {
			prev.Reasoning = m.Reasoning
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

// toolSchemaTokens estimates the token cost of the tool catalogue sent with
// every request. The pre-send overflow guard historically ignored this
// entirely, which is a major source of under-estimation: a 21-tool catalogue's
// JSON schemas can be tens of thousands of tokens. We approximate by
// token-counting each tool's name + description + input schema.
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

// shortDigest fingerprints the given parts as a short hex string. It is used
// only for logging, never for correctness decisions.
func shortDigest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// toolCatalogueDigest fingerprints the exact catalogue bytes sent on the wire.
// Provider prompt caches match on the longest common token prefix, so this must
// stay identical between the steps of a turn; logging it next to the system
// digest (see "Loop step request") makes an accidental cache break visible.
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

// cacheHitPercent reports how much of this step's prompt was served from the
// provider's prompt cache. Providers that do not report caching, and the first
// request of a session, legitimately report 0.
func cacheHitPercent(u fantasy.Usage) int64 {
	prompt := u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens
	if prompt <= 0 {
		return 0
	}
	return u.CacheReadTokens * 100 / prompt
}

// messagesDeltaTokens estimates the extra input-token cost introduced by the
// messages appended since the last request (assistant turns, tool results,
// queued follow-ups). It mirrors the per-message counting used elsewhere and
// also accounts for tool-call arguments, which live outside RawText.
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

// nudgesTokens estimates the token cost of the wire-only synthetic user
// messages used to recover from empty/narrative stop failures. They are never
// persisted, so they are not part of the anchored previous-step count.
func nudgesTokens(nudges []llm.Message) int64 {
	var total int64
	for _, n := range nudges {
		total += approxTokenCount(n.RawText) + approxTokenCount(contentText(n.Content)) + approxTokenCount(n.Reasoning)
	}
	return total
}

// isContextOverflowError reports whether the provider rejected the request
// because the prompt exceeded the model's context window (e.g. llama.cpp's
// "exceed_context_size_error"). This is a hard 400 that no amount of retrying
// the same request will fix, so the caller should compact the context (via the
// pre-send-guard path) and re-queue instead.
func isContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "exceed_context_size") ||
		strings.Contains(msg, "exceeds the available context size") ||
		strings.Contains(msg, "maximum context length")
}

// messageHasContent reports whether an assistant message carries any real
// payload (text, multimodal content, reasoning, or tool calls). Empty
// assistant turns produced by degenerate empty-stop responses return false.
func messageHasContent(m llm.Message) bool {
	return m.RawText != "" || len(m.ToolCalls) > 0 || len(m.Content) > 0 || m.Reasoning != ""
}

// isReasoningOnlyAssistant reports whether an assistant turn carries reasoning
// and nothing else — a generation that was truncated or canceled before it
// produced visible text or a tool call.
func isReasoningOnlyAssistant(m llm.Message) bool {
	return m.Role == llm.RoleAssistant &&
		len(m.ToolCalls) == 0 &&
		m.RawText == "" &&
		len(m.Content) == 0 &&
		m.Reasoning != ""
}

// dropReasoningOnlyAssistant removes assistant turns whose only payload is
// reasoning_content.
//
// Such a turn serializes with neither content nor tool_calls, and strict
// OpenAI-compatible upstreams reject that shape outright ("Invalid assistant
// message: content or tool_calls must be set"), so every subsequent request
// fails once one lands in history — the session is locked until the message is
// removed. The DeepSeek/Kimi replay contract only requires reasoning_content
// on turns that ALSO carry content or tool calls, and those are untouched; a
// bare reasoning turn is a truncated or canceled generation with no completion
// to resume from, so dropping it loses nothing the model can act on.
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

// filePartsToLLMContent converts image attachments into llm image content parts.
// Entries with empty Data are skipped: a path-mode attachment carries no inline
// bytes (recognition is handled server-side at ingest time), and sending an
// empty data:image part would corrupt the request.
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

// toolMediaPlaceholderText introduces the synthetic user message that carries
// images a tool returned, since the OpenAI-compatible protocol has no place
// for media inside a tool-role message.
const toolMediaPlaceholderText = "The image returned by the tool call above is attached here:"

// toolResultWireMessages converts an executed tool response into the wire
// messages that follow the assistant tool call: the tool-role message itself,
// plus — for vision-capable models — a synthetic user message carrying the
// image. Without that second message the image would silently disappear: the
// tool result only travels as text on the wire.
func toolResultWireMessages(resp fantasy.ToolResponse, toolCallID string, supportsImages bool) []llm.Message {
	text := resp.Content
	if text == "" && len(resp.Data) > 0 {
		// Empty tool content is rejected by strict OpenAI-compatible upstreams.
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

// toolResultMediaParts extracts the images embedded in a tool-role fantasy
// message as llm image content parts. Media payloads are stored base64-encoded
// (see message.ToolResult.Data), so they decode back to raw bytes here.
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

// httpStatusErrorRE matches status codes in fetch-style error messages such as
// "Request failed with status code: 404" or "HTTP 429".
var httpStatusErrorRE = regexp.MustCompile(`(?i)(?:status(?:\s+code)?|http)\s*[:=]?\s*(\d{3})\b`)

// toolResultErrorKind classifies an errored tool result for log analytics.
// Successful results return "": instant in-memory tools (todos, view) also
// finish with durMs == 0, so duration alone must not imply a rejected call.
// The returned tokens are a fixed vocabulary; the error text itself is never
// logged (it may embed URLs, command output or credentials).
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
		// Tools that bring their own complete schema (MCP servers) send it
		// as-is: rebuilding from Parameters drops every sibling keyword their
		// parameters depend on. See toolSchema in tools/mcp-tools.go.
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
