package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

const (
	// maxConsecutiveToolFailures: a single tool erroring this many times
	// in a row triggers a nudge telling the model to stop using it and
	// switch tools (e.g. web_search timing out forever while web_fetch
	// works).
	maxConsecutiveToolFailures = 3
	// maxConsecutiveToolFailuresHard: beyond this, the turn is ended to
	// avoid an endless retry spin — the model clearly cannot fix it.
	maxConsecutiveToolFailuresHard = 5
	// maxUnavailableToolSteps: how many consecutive steps the model may ask for
	// a tool that is not in this session's catalogue (a hallucinated name, or
	// one removed by a restricted mode) before it is nudged to stop. Such a call
	// can never succeed, but a single hallucinated name is usually corrected by
	// the "Tool not found" result itself — so the nudge only fires once the
	// model asks AGAIN in a later step, and the counter resets the moment it
	// moves on to a tool that exists.
	maxUnavailableToolSteps = 2
	// maxUnavailableToolStepsHard: beyond this the model is stuck on a name that
	// cannot exist, and the turn is ended instead of burning its remaining steps
	// on it.
	maxUnavailableToolStepsHard = 4
	// jobPollRunningPrefix is how job_output leads its result while the
	// background shell is still alive (see agent/tools/job_output.go).
	jobPollRunningPrefix = "Status: running"
	// jobPollQuickMaxSteps caps consecutive non-blocking (wait=false) polls.
	// Each one costs a full model turn, so a quick-poll spin is bounded even
	// though blocking waits get the wall-clock budget below.
	jobPollQuickMaxSteps = 8
	// jobPollQuickNudgeAfter is when the model is told to switch to wait=true.
	jobPollQuickNudgeAfter = 3
	// defaultJobWaitTimeBudget bounds one turn's consecutive wait on a
	// still-running background job. 60 minutes covers long builds (the
	// 2026-12-10 Buildroot log ran >40m); options.job_wait_time_budget_ms
	// overrides it, and a negative value disables the wall-clock limit.
	defaultJobWaitTimeBudget = 60 * time.Minute
)

// resolveJobWaitTimeBudget maps options.job_wait_time_budget_ms: 0 = default,
// negative = no wall-clock limit, positive = the configured duration.
func resolveJobWaitTimeBudget(d time.Duration) time.Duration {
	if d == 0 {
		return defaultJobWaitTimeBudget
	}
	if d < 0 {
		return 0
	}
	return d
}

// jobPollUsesWait reports whether any job_output call in the step blocks with
// wait=true. A non-blocking poll costs a full model turn, so the loop nudges
// and eventually caps those separately from the wall-clock wait budget.
func jobPollUsesWait(content fantasy.ResponseContent) bool {
	for _, tc := range content.ToolCalls() {
		if tc.ToolName != tools.JobOutputToolName {
			continue
		}
		var params struct {
			Wait bool `json:"wait"`
		}
		if err := json.Unmarshal([]byte(tc.Input), &params); err == nil && params.Wait {
			return true
		}
	}
	return false
}

// jobPollWaitNudge tells the model to block on the running job instead of
// spending one model turn per status check.
func jobPollWaitNudge() []llm.Message {
	return []llm.Message{{
		Role:    llm.RoleUser,
		RawText: "You are quick-polling a still-running background job. Call job_output with wait=true (timeout_seconds up to 300) so the server waits and returns when the job finishes or the timeout elapses. Do not spend a full model turn on each status check; use wait=false only when you need to do other work while the job runs.",
	}}
}

// pendingJobPollCompanion hashes the non-job_output calls of a pending poll.
// Bash inputs are reduced to their command field so a changing description
// ("check status" vs "check latest status") does not defeat the same-command
// check. An empty string means the step is a pure job_output poll.
func pendingJobPollCompanion(toolCalls []fantasy.ToolCallContent) string {
	var b strings.Builder
	for _, tc := range toolCalls {
		if tc.ToolName != tools.BashToolName {
			continue
		}
		b.WriteString(tc.ToolName)
		b.WriteByte(0)
		b.WriteString(bashPollSignatureInput(tc.Input))
		b.WriteByte(0)
	}
	if b.Len() == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// bashPollSignatureInput keeps only the command field of a bash call; a
// changing description must not make the same status check look like a new
// operation. Falls back to the raw input when it is not valid JSON.
func bashPollSignatureInput(input string) string {
	var params struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(input), &params); err == nil && params.Command != "" {
		return params.Command
	}
	return input
}

// isPendingJobPoll reports whether a step is merely waiting on a background
// shell that is still running: at least one job_output call reports
// "Status: running", and every other call is a bash status check (the common
// job_output + tail/ls pattern — 2026-12-10 field log had a Buildroot poll
// pair counted as a repetition loop). A step with any other tool (edit, view,
// MCP, ...) is NOT exempt: that call may be the stuck one.
// The second return value is the companion signature; the caller requires
// consecutive polls to keep the same bash command, so a repeated mutating bash
// is not exempted indefinitely. The caller bounds blocking waits by wall-clock
// time and non-blocking quick polls by jobPollQuickMaxSteps.
func isPendingJobPoll(content fantasy.ResponseContent) (bool, string) {
	toolCalls := content.ToolCalls()
	if len(toolCalls) == 0 {
		return false, ""
	}
	polled := false
	for _, tc := range toolCalls {
		switch tc.ToolName {
		case tools.JobOutputToolName:
			polled = true
		case tools.BashToolName:
			// Status check alongside the poll: still waiting, not progress.
		default:
			return false, ""
		}
	}
	if !polled {
		return false, ""
	}
	for _, tr := range content.ToolResults() {
		if tr.ToolName != tools.JobOutputToolName {
			continue
		}
		if strings.HasPrefix(toolResultOutputString(tr.Result), jobPollRunningPrefix) {
			return true, pendingJobPollCompanion(toolCalls)
		}
	}
	return false, ""
}

// updateUnavailableToolSteps folds one step's calls to missing tools into the
// per-name consecutive-step counters and returns the name with the highest
// count, that count, and whether any entry exists.
//
// calledThisStep only holds names the model asked for in the current step, so a
// counter survives while the model keeps asking for the same missing tool and
// disappears as soon as it moves on. That is what keeps the nudge from being
// re-injected on every remaining step of the turn (and from repeating the
// "stop calling it" instruction long after the model already did).
//
// madeProgress means at least one real tool ran successfully in this step. Such
// a step is progress whatever else it contained, so all counters are dropped: a
// model that keeps working and merely pads its steps with a bogus call must
// never be nudged into silence, let alone stopped.
func updateUnavailableToolSteps(counts map[string]int, calledThisStep map[string]int, madeProgress bool) (string, int, bool) {
	if madeProgress {
		for name := range counts {
			delete(counts, name)
		}
		return "", 0, false
	}
	for name := range counts {
		if calledThisStep[name] == 0 {
			delete(counts, name)
		}
	}
	for name, calls := range calledThisStep {
		if calls > 0 {
			counts[name]++
		}
	}
	steps, name, ok := maxFailure(counts)
	return name, steps, ok
}

// flakyToolNudge steers the model off a tool that keeps failing on its own
// (network / timeout class): the tool exists, but hammering it right now is
// futile, so it should switch tool or answer with what it has.
func flakyToolNudge(name string, failures int) string {
	return fmt.Sprintf("The tool '%s' has failed %d times in a row (likely a network or timeout error). Do not call it again. Use a different tool (e.g. fetch or web_fetch) or answer using the information you already have.", name, failures)
}

// unavailableToolNudge steers the model off a name that is not in this
// session's catalogue at all. No retry can ever make it work, so the model must
// stop asking for it and work with the tools it actually has.
func unavailableToolNudge(name string) string {
	return fmt.Sprintf("The tool '%s' is not available in this session and will never succeed. Stop calling it. Use only the tools provided to you, or reply in plain text with your findings/plan based on what you already have.", name)
}

// countsAsToolFailure reports whether an errored tool result should feed the
// consecutive-failure breaker. Coordination rejections do not: a stale read
// means a writer outside the edit tools moved the file, and write's must_read
// means the file was created by such a writer (bash redirection, download,
// another session) and never read here. Both rejections hand the current
// content back and record the read, so one retry lands; counting them would
// let a normal scaffold (go:embed placeholder files) trip the 3-failure nudge
// or the 5-failure hard stop. Edit/multiedit must_read still counts: there the
// anchor itself did not match, which is the model's own output error.
func countsAsToolFailure(toolName, content string) bool {
	if tools.IsStaleReadError(content) {
		return false
	}
	return !(toolName == tools.WriteToolName && tools.IsMustReadError(content))
}

// maxFailure returns the highest consecutive-failure count and the tool
// that produced it. ok is false when the map is empty.
func maxFailure(m map[string]int) (count int, tool string, ok bool) {
	for n, c := range m {
		if !ok || c > count {
			count = c
			tool = n
			ok = true
		}
	}
	return count, tool, ok
}

// toolInCatalogue reports whether a tool with the given name is present in
// the session's active tool set. Used to tell a genuinely-flaky tool (retry
// might help) apart from a removed/hallucinated one (retry is futile).
func toolInCatalogue(tools []fantasy.AgentTool, name string) bool {
	return findToolByName(tools, name) != nil
}

// ===== Session-level repetition / no-progress guard =====
//
// The previous detector hashed each step's tool+input+output and counted
// repeats within a single turn's 10-step window. Field log 2026-12-09 showed
// why that misses the real failure: the model repeated the same 6.4 KB
// reasoning and the same five tools for 16 steps across two turns (only view
// offsets changed, so every tool signature differed), kept going after a
// finished turn, and a recall-only loop needed 6 repeats before the window
// filled. The guard below uses three session-scoped signals that survive turn
// boundaries and compactions:
//
//   - assistant output (reasoning + text) repeated consecutively;
//   - tool name + input repeated consecutively (results ignored, so volatile
//     bash output cannot mask a stuck model);
//   - a no-write streak after the run has already modified files.

const (
	// loopGuardWindowSize is how many recent per-signal step signatures are
	// kept. It is persisted on the session agent, so a loop that re-enters on
	// the next user message starts with its history instead of a fresh budget.
	loopGuardWindowSize = 8
	// loopGuardRepeatLimit is how many consecutive identical signatures end
	// the turn. Three tolerates one accidental repeat while stopping the
	// 2026-12-09 pattern within a step or two.
	loopGuardRepeatLimit = 3
	// loopGuardRepeatNudgeAt is when the model is warned that identical tool
	// inputs keep accumulating. The hard stop stays at loopGuardRepeatLimit,
	// so the model gets one step to switch approach (a single blocking wait,
	// or a tracked background job + job_output(wait=true)) before the turn
	// ends. Without the warning a long build polled with the same status
	// command stops the turn with no chance to change tactics.
	loopGuardRepeatNudgeAt = loopGuardRepeatLimit - 1
	// minAssistantSignatureBytes filters trivial outputs ("OK", empty stops)
	// so a short acknowledgement is never counted as repetition. Terse
	// non-reasoning models stay covered by the tool-input signal instead.
	minAssistantSignatureBytes = 200
	// defaultNoWrite* bound a run that already changed files but then keeps
	// reading/verifying without changing anything else. A pure read-only task
	// never trips this: the streak only counts once the run has made at least
	// one successful workspace change. The limits are configurable through
	// options.no_write_*; zero keeps these defaults, and a negative time budget
	// disables the wall-clock limit (same convention as job_wait_time_budget_ms).
	// The hard stop is a pair of step/time limits so a slow verification phase
	// is not punished merely for taking many tool round trips. The time budget
	// excludes both tool execution (long builds/tests) and model generation (a
	// slow reasoning model can spend minutes per step), so it only bounds real
	// idle gaps; the step limit stays the primary spin bound.
	defaultNoWriteNudgeAfter    = 10
	defaultNoWriteNudge2After   = 15
	defaultNoWriteHardStopAfter = 30
	defaultNoWriteTimeBudget    = 5 * time.Minute
)

// noWriteGuardLimits is the resolved configuration for the no-write gate.
// nudgeAfter sends the soft reminder, nudge2After the last-call reminder, and
// hardStopAfter/timeBudget trigger the final-summary request followed by the
// turn ending.
type noWriteGuardLimits struct {
	nudgeAfter    int
	nudge2After   int
	hardStopAfter int
	timeBudget    time.Duration
}

func resolveNoWriteGuardLimits(nudgeAfter, nudge2After, hardStopAfter int, timeBudget time.Duration) noWriteGuardLimits {
	if nudgeAfter <= 0 {
		nudgeAfter = defaultNoWriteNudgeAfter
	}
	if nudge2After <= nudgeAfter {
		nudge2After = max(defaultNoWriteNudge2After, nudgeAfter+1)
	}
	if hardStopAfter <= nudge2After {
		hardStopAfter = max(defaultNoWriteHardStopAfter, nudge2After+1)
	}
	if timeBudget == 0 {
		timeBudget = defaultNoWriteTimeBudget
	}
	// A negative budget is the explicit "disabled" sentinel: preserve it here
	// (the loop only compares against a positive budget) instead of resetting
	// it to the default.
	return noWriteGuardLimits{
		nudgeAfter:    nudgeAfter,
		nudge2After:   nudge2After,
		hardStopAfter: hardStopAfter,
		timeBudget:    timeBudget,
	}
}

// loopGuardState is the per-session memory of the session-level guard. It is
// deliberately not tied to one runMainLoopWithLLM invocation: a compaction
// resumes the loop and a new user message starts a new turn, and both used to
// erase the evidence of the loop that was still in progress.
type loopGuardState struct {
	assistantSigs []string
	toolInputSigs []string
	// repeatStopPending records that the previous turn ended on the tool-input
	// repetition guard. The next fresh run injects a wire-only correction:
	// the signature window is kept on purpose, so without the reminder the
	// first identical call of a resumed turn is an instant repeat and the
	// user's "continue" stops again after one step.
	repeatStopPending bool
	// mutatedRun records that the current run has successfully written a file.
	// The no-write gate only applies afterwards: a read-only request is
	// expected to never write.
	mutatedRun bool
	// degradedNudged / degradedCompacted bound the recovery ladder for a
	// degradation event: one corrective retry, then one forced compaction,
	// then the turn ends. Both are run-scoped: a fresh turn starts over.
	degradedNudged    bool
	degradedCompacted bool
}

// loopGuardStateLocked returns the session's guard state. Caller holds
// a.loopGuardMu.
func (a *sessionAgent) loopGuardStateLocked(sessionID string) *loopGuardState {
	if a.loopGuards == nil {
		a.loopGuards = make(map[string]*loopGuardState)
	}
	st := a.loopGuards[sessionID]
	if st == nil {
		st = &loopGuardState{}
		a.loopGuards[sessionID] = st
	}
	return st
}

// resetRunLoopGuard clears the run-scoped part (the write flag and the
// degradation recovery ladder) at the start of a fresh turn. Signature windows
// are kept on purpose.
func (a *sessionAgent) resetRunLoopGuard(sessionID string) {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	st.mutatedRun = false
	st.degradedNudged = false
	st.degradedCompacted = false
}

// recordAssistantSignature pushes one step's assistant-output signature and
// returns the length of the consecutive run ending at this step (0 when the
// step produced no substantial output). Consecutive, not window-count: an
// alternating A-B-A-B pattern is not the verbatim self-repetition this guard
// targets and must not end a turn.
func (a *sessionAgent) recordAssistantSignature(sessionID, sig string) int {
	if sig == "" {
		return 0
	}
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	st.assistantSigs = pushSignatureWindow(st.assistantSigs, sig, loopGuardWindowSize)
	return trailingSignatureRun(st.assistantSigs, sig)
}

// recordToolInputSignature pushes one step's tool name+input signature and
// returns the length of the consecutive run ending at this step.
func (a *sessionAgent) recordToolInputSignature(sessionID, sig string) int {
	if sig == "" {
		return 0
	}
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	st.toolInputSigs = pushSignatureWindow(st.toolInputSigs, sig, loopGuardWindowSize)
	return trailingSignatureRun(st.toolInputSigs, sig)
}

// markToolInputRepetitionStop records that the turn ended on the tool-input
// repetition guard so the next fresh run can explain the stop before the
// model repeats the call against the persisted window.
func (a *sessionAgent) markToolInputRepetitionStop(sessionID string) {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	a.loopGuardStateLocked(sessionID).repeatStopPending = true
}

// takeToolInputRepetitionStop consumes the pending repetition-stop reminder.
func (a *sessionAgent) takeToolInputRepetitionStop(sessionID string) bool {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	pending := st.repeatStopPending
	st.repeatStopPending = false
	return pending
}

// recordGuardWrite folds one step's write outcome into the guard state and
// returns whether this run has modified any file so far.
func (a *sessionAgent) recordGuardWrite(sessionID string, wrote bool) bool {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	if wrote {
		st.mutatedRun = true
	}
	return st.mutatedRun
}

// Degradation recovery ladder: a duplicate step gets one corrective retry,
// then one forced compaction, then the turn ends.
const (
	degradationCorrectionNudge = iota
	degradationCorrectionCompact
	degradationCorrectionStop
)

// nextDegradationCorrection advances the per-run recovery ladder and returns
// which correction the caller should apply.
func (a *sessionAgent) nextDegradationCorrection(sessionID string) int {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	if !st.degradedNudged {
		st.degradedNudged = true
		return degradationCorrectionNudge
	}
	if !st.degradedCompacted {
		st.degradedCompacted = true
		return degradationCorrectionCompact
	}
	return degradationCorrectionStop
}

// dropLastAssistantSignature removes the signature recorded for a step that
// was just discarded, so it does not count toward the next step's run.
func (a *sessionAgent) dropLastAssistantSignature(sessionID string) {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	if n := len(st.assistantSigs); n > 0 {
		st.assistantSigs = st.assistantSigs[:n-1]
	}
}

// dropLastToolInputSignature mirrors dropLastAssistantSignature for the
// tool-input window.
func (a *sessionAgent) dropLastToolInputSignature(sessionID string) {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	if n := len(st.toolInputSigs); n > 0 {
		st.toolInputSigs = st.toolInputSigs[:n-1]
	}
}

// toolInputRepetitionNudge is the one-step warning injected when the same
// tool name+input shows up in consecutive steps. Detached long-running
// commands are the common cause (nohup + repeated status polls); the nudge
// names the supported waiting patterns so the model can switch before the
// hard stop.
func toolInputRepetitionNudge(repeats int) []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>You have called the same tool with the same arguments for %d consecutive steps. "+
			"Stop repeating that call. If you are waiting for a long-running command (build, test, download), do not detach it (`nohup ... &`) "+
			"or poll it with repeated status checks: let it auto-background and call job_output with wait=true (timeout_seconds up to 300), "+
			"or run it with run_in_background=true and wait the same way. Otherwise change the tool or its arguments, or, if you already have "+
			"enough information, answer the user. One more identical call ends the turn.</system_reminder>", repeats),
	}}
}

// toolInputRepetitionResumeNudge is injected at the start of the first fresh
// run after a repetition stop. It explains why the previous turn ended so the
// persisted window does not turn the first identical call into an instant
// stop (the "continue" trap: the window still holds the stopped turn's run).
func toolInputRepetitionResumeNudge() []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>The previous turn ended because you called the same tool with the same arguments for "+
			"%d consecutive steps. Do not resume with that same call. If you are waiting for a long-running command, let it auto-background "+
			"and call job_output with wait=true (timeout_seconds up to 300), or run it with run_in_background=true and wait the same way; "+
			"otherwise change the approach or answer the user. One identical repeat now counts against the persisted window and ends the turn immediately.</system_reminder>",
			loopGuardRepeatLimit),
	}}
}

// repetitionCorrectionNudge is the one corrective retry sent after a duplicate
// step: it names the repetition, explains that the duplicate was discarded and
// that its tools were not executed, and asks for a different concrete action.
func repetitionCorrectionNudge() []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: "<system_reminder>Your previous step repeated the exact same reasoning/output as the step before it. " +
			"That duplicate output has been discarded and its tool calls were NOT executed. Do not repeat it. " +
			"Take a different concrete action now: change the tool or its arguments, or, if you already have enough " +
			"information, answer the user directly. Do not re-read the same files.</system_reminder>",
	}}
}

// allJobOutputCalls reports whether a step consists only of job_output calls.
// Such steps are waiting while the result says "Status: running" and must not
// feed the repetition signals; completed polls are counted after execution.
func allJobOutputCalls(calls []llm.ToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, c := range calls {
		if c.Name != tools.JobOutputToolName {
			return false
		}
	}
	return true
}

// truncateTextBuilder rewinds b to n bytes. Used when a step's output is
// discarded so it does not leak into the turn's final text.
func truncateTextBuilder(b *strings.Builder, n int) {
	if b == nil || n < 0 || n >= b.Len() {
		return
	}
	s := b.String()[:n]
	b.Reset()
	b.WriteString(s)
}

func pushSignatureWindow(window []string, sig string, size int) []string {
	window = append(window, sig)
	if len(window) > size {
		window = window[len(window)-size:]
	}
	return window
}

// trailingSignatureRun returns how many times sig repeats consecutively at the
// tail of the window.
func trailingSignatureRun(window []string, sig string) int {
	n := 0
	for i := len(window) - 1; i >= 0; i-- {
		if window[i] != sig {
			break
		}
		n++
	}
	return n
}

// assistantOutputSignature hashes the model's own output (reasoning + visible
// text) after collapsing whitespace, ignoring tool arguments and results. This
// is the signal the tool-interaction detector cannot see: in the 2026-12-09
// field loop the prose and reasoning were byte-identical for 16 steps while
// only the view offsets changed.
func assistantOutputSignature(reasoning, text string) string {
	normalized := strings.TrimSpace(strings.Join(strings.Fields(reasoning+"\n"+text), " "))
	if len(normalized) < minAssistantSignatureBytes {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// toolInputSignature hashes tool names + raw inputs in call order and ignores
// results: outputs legitimately vary (timestamps, pids, build logs) while the
// model is stuck on the same calls.
func toolInputSignature(content fantasy.ResponseContent) string {
	calls := content.ToolCalls()
	if len(calls) == 0 {
		return ""
	}
	h := sha256.New()
	for _, tc := range calls {
		io.WriteString(h, tc.ToolName)
		io.WriteString(h, "\x00")
		io.WriteString(h, tc.Input)
		io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// toolCallsInputSignature hashes the pre-execution tool calls (name + raw
// input, in order, ignoring results). It lets the step loop detect a repeat
// before the tool batch is executed.
func toolCallsInputSignature(calls []llm.ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	h := sha256.New()
	for _, tc := range calls {
		io.WriteString(h, tc.Name)
		io.WriteString(h, "\x00")
		io.WriteString(h, string(tc.Input))
		io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// isWriteToolName reports whether a successful call of this tool changes files
// on disk. bash is deliberately excluded: running a build or test is useful
// work but not a write, and counting it as one would hide the read-only spin
// this gate exists to catch.
func isWriteToolName(name string) bool {
	switch name {
	case tools.EditToolName, tools.MultiEditToolName, tools.WriteToolName:
		return true
	}
	return false
}

// noWriteProgressNudge tells a model that keeps reading after it already
// changed files to stop gathering context and act or conclude.
func noWriteProgressNudge(steps int) []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>You have spent %d consecutive steps without changing any file. "+
			"Stop gathering more context. Make the actual code changes now with edit/write/multiedit, "+
			"or, if the work is complete, give the final answer. Do not re-read the same files again.</system_reminder>", steps),
	}}
}

// noWriteProgressEscalationNudge is the last-call reminder before the hard
// stop: the model must either write or conclude, not keep verifying.
func noWriteProgressEscalationNudge(steps int) []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>%d consecutive steps have not changed any file. "+
			"This is the last reminder: make the actual code change with edit/write/multiedit now, "+
			"or reply with the final answer and stop calling tools. Do not run more verification commands.</system_reminder>", steps),
	}}
}

// noWriteFinalNudge asks for one closing summary before the turn is ended. The
// model gets exactly one step to answer in text (or write); if it keeps
// verifying instead, the guard ends the turn with no_progress_guard.
func noWriteFinalNudge(steps int) []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>%d consecutive steps have not changed any file and the verification budget is exhausted. "+
			"Stop calling tools now and reply with a concise final summary: what you changed, what you verified, and what remains. "+
			"The turn will end after this reply.</system_reminder>", steps),
	}}
}

// toolResultOutputString converts a ToolResultOutputContent to a stable string
// representation for signature comparison.
func toolResultOutputString(result fantasy.ToolResultOutputContent) string {
	if result == nil {
		return ""
	}
	if text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result); ok {
		return text.Text
	}
	if errResult, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result); ok {
		if errResult.Error != nil {
			return errResult.Error.Error()
		}
		return ""
	}
	if media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result); ok {
		return media.Data
	}
	return ""
}
