package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

const (
	// loopDetectionWindowSize is how many recent steps we examine for a
	// repeated tool-call signature.
	loopDetectionWindowSize = 10
	// loopDetectionMaxRepeats is how many times an identical tool
	// interaction (same tool + input + output) may appear within the
	// window before we treat the agent as stuck and end the turn.
	loopDetectionMaxRepeats = 5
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
	// jobPollWaitMaxSteps caps how many waiting polls one turn may exempt from
	// the repeat counter. Without the cap a job that never finishes (dev
	// server, watcher) would keep the turn alive until the step cap; 8 waits
	// at the job_output default of 120s ≈ 16 minutes, far beyond any build
	// this is meant to cover.
	jobPollWaitMaxSteps = 8
)

// hasRepeatedToolCalls checks whether the agent is stuck in a loop by
// looking at recent steps' tool interactions. It examines the last
// windowSize steps and returns true if any tool-call signature appears
// more than maxRepeats times. contents must carry each step's real
// tool calls paired with their results (an empty content is skipped).
func hasRepeatedToolCalls(contents []fantasy.ResponseContent, windowSize, maxRepeats int) bool {
	if len(contents) < windowSize {
		return false
	}

	window := contents[len(contents)-windowSize:]
	counts := make(map[string]int)
	// Waiting is exempt only up to a bound: a job that never finishes must not
	// hold the turn open forever.
	exemptWaiting := countPendingJobPolls(contents) <= jobPollWaitMaxSteps

	for _, c := range window {
		// Polling a background shell that is still running is waiting, not
		// spinning: job_output returns byte-identical text ("Status: running")
		// on every poll until the job finishes, so repeated such steps in a
		// window would otherwise end a perfectly healthy turn while it waits
		// out a long build. Repeats of a *finished* job ("Status: completed")
		// stay detectable.
		if exemptWaiting && isPendingJobPoll(c) {
			continue
		}
		sig := getToolInteractionSignature(c)
		if sig == "" {
			continue
		}
		counts[sig]++
		if counts[sig] > maxRepeats {
			return true
		}
	}

	return false
}

// countPendingJobPolls returns how many of the given steps are waiting polls of
// a still-running background shell.
func countPendingJobPolls(contents []fantasy.ResponseContent) int {
	polls := 0
	for _, c := range contents {
		if isPendingJobPoll(c) {
			polls++
		}
	}
	return polls
}

// isPendingJobPoll reports whether a step consists only of job_output calls
// that report a still-running background shell. Such a step is progress of a
// kind — the model is waiting for real work — so it must not feed the repeat
// counter. A mixed step (job_output plus anything else) is NOT exempt: the
// other call may be the stuck one.
func isPendingJobPoll(content fantasy.ResponseContent) bool {
	toolCalls := content.ToolCalls()
	if len(toolCalls) == 0 {
		return false
	}
	for _, tc := range toolCalls {
		if tc.ToolName != tools.JobOutputToolName {
			return false
		}
	}
	for _, tr := range content.ToolResults() {
		if strings.HasPrefix(toolResultOutputString(tr.Result), jobPollRunningPrefix) {
			return true
		}
	}
	return false
}

// getToolInteractionSignature computes a hash signature for the tool
// interactions in a single step's content. It pairs tool calls with their
// results (matched by ToolCallID) and returns a hex-encoded SHA-256 hash.
// If the step contains no tool calls, it returns "".
func getToolInteractionSignature(content fantasy.ResponseContent) string {
	toolCalls := content.ToolCalls()
	if len(toolCalls) == 0 {
		return ""
	}

	// Index tool results by their ToolCallID for fast lookup.
	resultsByID := make(map[string]fantasy.ToolResultContent)
	for _, tr := range content.ToolResults() {
		resultsByID[tr.ToolCallID] = tr
	}

	h := sha256.New()
	for _, tc := range toolCalls {
		output := ""
		if tr, ok := resultsByID[tc.ToolCallID]; ok {
			output = toolResultOutputString(tr.Result)
		}
		io.WriteString(h, tc.ToolName)
		io.WriteString(h, "\x00")
		io.WriteString(h, tc.Input)
		io.WriteString(h, "\x00")
		io.WriteString(h, output)
		io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil))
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
