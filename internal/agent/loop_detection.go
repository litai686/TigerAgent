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
	maxConsecutiveToolFailures     = 3
	maxConsecutiveToolFailuresHard = 5
	maxUnavailableToolSteps        = 2
	maxUnavailableToolStepsHard    = 4
	jobPollRunningPrefix           = "Status: running"
	jobPollQuickMaxSteps           = 8
	jobPollQuickNudgeAfter         = 3
	defaultJobWaitTimeBudget       = 60 * time.Minute
)

func resolveJobWaitTimeBudget(d time.Duration) time.Duration {
	if d == 0 {
		return defaultJobWaitTimeBudget
	}
	if d < 0 {
		return 0
	}
	return d
}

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

func jobPollWaitNudge() []llm.Message {
	return []llm.Message{{
		Role:    llm.RoleUser,
		RawText: "You are quick-polling a still-running background job. Call job_output with wait=true (timeout_seconds up to 300) so the server waits and returns when the job finishes or the timeout elapses. Do not spend a full model turn on each status check; use wait=false only when you need to do other work while the job runs.",
	}}
}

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

func bashPollSignatureInput(input string) string {
	var params struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(input), &params); err == nil && params.Command != "" {
		return params.Command
	}
	return input
}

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

func flakyToolNudge(name string, failures int) string {
	return fmt.Sprintf("The tool '%s' has failed %d times in a row (likely a network or timeout error). Do not call it again. Use a different tool (e.g. fetch or web_fetch) or answer using the information you already have.", name, failures)
}

func unavailableToolNudge(name string) string {
	return fmt.Sprintf("The tool '%s' is not available in this session and will never succeed. Stop calling it. Use only the tools provided to you, or reply in plain text with your findings/plan based on what you already have.", name)
}

func countsAsToolFailure(toolName, content string) bool {
	if tools.IsStaleReadError(content) {
		return false
	}
	return !(toolName == tools.WriteToolName && tools.IsMustReadError(content))
}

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

func resetInactiveToolFailures(counts map[string]int, used map[string]struct{}) {
	for name := range counts {
		if _, ok := used[name]; !ok {
			delete(counts, name)
		}
	}
}

func toolInCatalogue(tools []fantasy.AgentTool, name string) bool {
	return findToolByName(tools, name) != nil
}

const (
	loopGuardWindowSize         = 8
	loopGuardRepeatLimit        = 3
	loopGuardRepeatNudgeAt      = loopGuardRepeatLimit - 1
	minAssistantSignatureBytes  = 200
	defaultNoWriteNudgeAfter    = 10
	defaultNoWriteNudge2After   = 15
	defaultNoWriteHardStopAfter = 30
	defaultNoWriteTimeBudget    = 5 * time.Minute
)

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
	return noWriteGuardLimits{
		nudgeAfter:    nudgeAfter,
		nudge2After:   nudge2After,
		hardStopAfter: hardStopAfter,
		timeBudget:    timeBudget,
	}
}

type loopGuardState struct {
	assistantSigs     []string
	toolInputSigs     []string
	repeatStopPending bool
	mutatedRun        bool
	degradedNudged    bool
	degradedCompacted bool
}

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

func (a *sessionAgent) resetRunLoopGuard(sessionID string) {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	st.mutatedRun = false
	st.degradedNudged = false
	st.degradedCompacted = false
}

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

func (a *sessionAgent) markToolInputRepetitionStop(sessionID string) {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	a.loopGuardStateLocked(sessionID).repeatStopPending = true
}

func (a *sessionAgent) takeToolInputRepetitionStop(sessionID string) bool {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	pending := st.repeatStopPending
	st.repeatStopPending = false
	return pending
}

func (a *sessionAgent) recordGuardWrite(sessionID string, wrote bool) bool {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	if wrote {
		st.mutatedRun = true
	}
	return st.mutatedRun
}

const (
	degradationCorrectionNudge = iota
	degradationCorrectionCompact
	degradationCorrectionStop
)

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

func (a *sessionAgent) dropLastAssistantSignature(sessionID string) {
	a.loopGuardMu.Lock()
	defer a.loopGuardMu.Unlock()
	st := a.loopGuardStateLocked(sessionID)
	if n := len(st.assistantSigs); n > 0 {
		st.assistantSigs = st.assistantSigs[:n-1]
	}
}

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

func repetitionCorrectionNudge() []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: "<system_reminder>Your previous step repeated the exact same reasoning/output as the step before it. " +
			"That duplicate output has been discarded and its tool calls were NOT executed. Do not repeat it. " +
			"Take a different concrete action now: change the tool or its arguments, or, if you already have enough " +
			"information, answer the user directly. Do not re-read the same files.</system_reminder>",
	}}
}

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

func assistantOutputSignature(reasoning, text string) string {
	normalized := strings.TrimSpace(strings.Join(strings.Fields(reasoning+"\n"+text), " "))
	if len(normalized) < minAssistantSignatureBytes {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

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

func noWriteProgressNudge(steps int) []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>You have spent %d consecutive steps without changing any file. "+
			"Stop gathering more context. Make the actual code changes now with edit/write/multiedit, "+
			"or, if the work is complete, give the final answer. Do not re-read the same files again.</system_reminder>", steps),
	}}
}

func noWriteProgressEscalationNudge(steps int) []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>%d consecutive steps have not changed any file. "+
			"This is the last reminder: make the actual code change with edit/write/multiedit now, "+
			"or reply with the final answer and stop calling tools. Do not run more verification commands.</system_reminder>", steps),
	}}
}

func noWriteFinalNudge(steps int) []llm.Message {
	return []llm.Message{{
		Role: llm.RoleUser,
		RawText: fmt.Sprintf("<system_reminder>%d consecutive steps have not changed any file and the verification budget is exhausted. "+
			"Stop calling tools now and reply with a concise final summary: what you changed, what you verified, and what remains. "+
			"The turn will end after this reply.</system_reminder>", steps),
	}}
}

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
