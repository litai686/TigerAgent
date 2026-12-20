// Package agent is the core orchestration layer for tigerAgent AI agents.
//
// It provides session-based AI agent functionality for managing
// conversations, tool execution, and message handling. It coordinates
// interactions between language models, messages, sessions, and tools while
// handling features like automatic summarization, queuing, and token
// management.
package agent

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/tigerAgent/tigerAgent/internal/agent/notify"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools/mcp"
	"github.com/tigerAgent/tigerAgent/internal/config"
	railctx "github.com/tigerAgent/tigerAgent/internal/context"
	"github.com/tigerAgent/tigerAgent/internal/csync"
	"github.com/tigerAgent/tigerAgent/internal/decision"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	admlog "github.com/tigerAgent/tigerAgent/internal/log"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
	"github.com/tigerAgent/tigerAgent/internal/session"
	"github.com/tigerAgent/tigerAgent/internal/stringext"
	"github.com/tigerAgent/tigerAgent/internal/tokencount"
	"github.com/tigerAgent/tigerAgent/internal/version"
)

const (
	DefaultSessionName = "Untitled Session"

	// contextLimitRatio is the context-window rule for normal windows: 70%
	// of the model's context window is the hard ceiling for all input (system
	// prompt + history + recall + tool results). The remaining 30% is
	// reserved for model output. When committed tokens exceed this limit,
	// summarization is triggered.
	contextLimitRatio = 0.70

	// smallContextLimitRatio replaces contextLimitRatio on small windows
	// (<= smallContextWindow). Small local models degrade well before the
	// window is full AND the absolute headroom is tiny: the pre-send guard
	// works off a char/4 + anchor ESTIMATE whose error (CJK undercount,
	// cross-turn anchor gaps) easily exceeds the few-thousand-token slack a
	// 70% ceiling leaves on a 64k window — the oversized request then slips
	// through and quality craters (observed: est 43954 vs real 50185 on a
	// 65536 window). 62% trades ~5k of capacity for an error margin that
	// actually covers the estimator's bias.
	smallContextLimitRatio = 0.62

	// smallContextWindow is the context-window size at or below which
	// smallContextLimitRatio applies.
	smallContextWindow = 65536

	// outputReserveRatio is the complement of contextLimitRatio: the share of
	// the context window reserved for a single model response. The pre-send
	// guard caps input at contextLimitRatio (70%); max output tokens is capped
	// at this ratio (30%) so input + output never exceeds the window.
	outputReserveRatio = 0.30

	// Internal derivation constants (not user-configurable).
	tierRatioRecent = 0.4  // near-half compression retention
	tierRatioOld    = 0.15 // ancient-half compression retention

	// minRecentTail is the floor for the verbatim tail. It is kept even when
	// the token budget is already blown, so the turn in progress never loses
	// the tool call it is waiting on; the closure check reports the overflow
	// instead of pretending the compaction worked.
	minRecentTail = 2

	// maxSummarizeResumes bounds how many times a single turn may be
	// re-queued after a summarize-triggered interruption. Without this cap a
	// context that cannot be compressed below the guard threshold (e.g. an
	// oversized prompt or a verbose "narrate and stop" model that fills the
	// kept-recent tail) loops forever: guard -> Summarize -> re-queue ->
	// guard -> ... The cap ends the turn gracefully instead of hanging.
	maxSummarizeResumes = 4

	// summarizeResumeNote is prepended (at most once) to a call's prompt when
	// it is re-queued after summarization. It must NOT be nested on every
	// re-queue: the previous code wrapped the entire prompt in
	// "The previous session was interrupted..." each cycle, so the user
	// message grew without bound and the auto-summarize guard could never
	// settle, producing the infinite loop.
	summarizeResumeNote = "The previous session was interrupted because it got too long; resume the original task."
)

// summarizeCooldown is the minimum gap between two compactions of one session.
// Without it a fast tool loop can re-trip the pre-send guard seconds after a
// compaction finished (each step appends a tool result BEFORE the next guard
// check), and every extra compaction re-abstracts freshly distilled history,
// grows the kept tail, and blocks the loop for a full LLM round trip each time.
// A compaction that just ran has already dropped the context far under the
// guard, so one per cooldown is enough for the guard to see the reduced state.
const summarizeCooldown = 30 * time.Second

// errSummarizeSkipped reports that Summarize did nothing because a compaction
// already ran for this session inside summarizeCooldown. It is NOT a failure:
// the automatic path waits out the remaining cooldown and re-queues without
// consuming a resume slot, and the manual /summarize path treats it as a no-op.
// Without the distinction a skipped compaction looked like an ineffective one
// and the turn ended with "compaction is no longer buying usable work time".
var errSummarizeSkipped = errors.New("summarize skipped: a compaction just ran for this session")

// compactionProgressSteps is how many steps a run must complete after a
// compaction for that compaction to count as productive. A guard that trips
// again after only a step or two means the compaction bought no usable work
// window (the context refilled immediately) — that, not the total number of
// compactions, is the loop the cap exists to stop. A long turn that keeps
// making progress may compact as often as it needs to.
const compactionProgressSteps = 3

// compactionHeadroomRatio is the fraction of the usable request budget
// (guard limit minus fixed overhead) a compaction must leave occupied: the
// rest is the work window before the guard trips again. Landing right AT the
// guard made the local-model runs compact every ~4 steps, each costing 15-70s
// of LLM time, so the target sits meaningfully below it.
const compactionHeadroomRatio = 0.85

// recommendedContextWindow is the smallest window this design targets: below
// it the fixed per-request cost (system prompt + tool schemas) dominates the
// guard and every compaction lands close to the next trip. At 128k the same
// catalogue costs a small fraction of the window instead of a third, which is
// the difference between compacting every few steps and every dozen. The
// summary / tool-result caps below scale up at this point — small windows keep
// their previous behaviour exactly.
//
// The fixed cost it protects against is guarded by prefixBudgetTokens and by
// TestPrefixBudget (prefix_budget_test.go).
//
// The number is 128000, not 128KiB (131072): a model advertised as "128k" is
// configured with 128000, and the KiB boundary excluded exactly that case
// (field log: cw=128000 → guard 89600 kept the small caps and raised no
// shortfall, so the window the design treats as its minimum got none of the
// extra headroom and none of the diagnosis).
const recommendedContextWindow = 128_000

// prefixBudgetTokens caps the fixed prefix every wire request carries: the
// tool catalogue's JSON schemas plus the system prompt (with its prefix and
// the cross-session project memory block). It is spent on EVERY step of EVERY
// turn, and it is deducted from the context budget before any conversation
// history fits, so a small window pays for it twice.
//
// The budget exists because that text drifts up invisibly: the bash tool once
// carried a 5.2k-char commit/PR playbook (67% of its description) that now
// lives in the git-commit skill. Measured default catalogue (2026-11-27, 19
// tools): ~8.4k tokens, roughly 3.0k system prompt + 5.4k tool schemas,
// largest single tool (bash) ~0.9k. The headroom above that is small on
// purpose — a re-added playbook (~1.3k tokens) must fail TestPrefixBudget
// instead of silently eating the work window.
const prefixBudgetTokens = 9_400

// maxToolPrefixTokens caps what ONE tool may cost, description and schema
// together. A single tool that outgrows this is a playbook that belongs in a
// skill, not in the catalogue every request pays for.
const maxToolPrefixTokens = 1_500

// maxToolCatalogueSize caps the number of tools sent with a request. Growing
// past it means the prefix budget can no longer hold: the fix is to fold
// tools together or move a workflow into a skill, not to raise the cap.
const maxToolCatalogueSize = 32

// PrefixStats is the fixed per-request prefix broken into its two halves, so
// "the prefix grew" can be attributed to the tool catalogue or the system
// prompt without re-measuring by hand.
type PrefixStats struct {
	// ToolTokens is the JSON-schema cost of the tool catalogue.
	ToolTokens int64
	// SysTokens is the system prompt (plus its prefix and the project memory
	// block) cost.
	SysTokens int64
	// ToolCount is how many tools the catalogue carries.
	ToolCount int
}

// Total is the whole fixed prefix, in tokens.
func (s PrefixStats) Total() int64 { return s.ToolTokens + s.SysTokens }

// summaryMaxTokensCapSmall / Large: the summary output cap before and at/after
// recommendedContextWindow (see deriveSummaryMaxTokens).
const (
	summaryMaxTokensCapSmall = 3072
	summaryMaxTokensCapLarge = 6144

	toolResultMaxTokensCapSmall = 2000
	toolResultMaxTokensCapLarge = 3000
)

// toolResultCompressThresholdCap bounds the ingress-compression trigger on very
// large windows (see deriveToolResultCompressThreshold): 6% of a 1M-token
// window is 60k, which lets a single oversized tool result through exactly
// where it costs the most. It stays well above recallToolTokenBudget so a
// recall result is never re-compressed.
const toolResultCompressThresholdCap = 12_000

// minUsableWorkWindow is the work space (tokens) a compaction should leave
// under the guard for the agent to actually work in. Below it compaction is
// the dominant activity, so Summarize logs the shortfall with the numbers and
// the two levers (window size, tool catalogue size).
const minUsableWorkWindow = 25_000

// committedGuardLimit is the pre-send guard threshold (contextLimit) that the
// main loop compares a wire request against. It is exposed as a helper so the
// post-compaction closure check measures the SAME limit the loop enforces.
func committedGuardLimit(cw int64) int64 {
	return contextLimit(cw)
}

// usableRequestBudget is the guard limit minus the fixed per-request overhead
// (system prompt + tool schemas): the part of the window a compaction can
// actually influence.
func usableRequestBudget(cw, fixedOverhead int64) int64 {
	budget := committedGuardLimit(cw) - fixedOverhead
	if budget < 0 {
		return 0
	}
	return budget
}

// compactionTargetBudget is where a compaction should land: a fraction of the
// usable budget, leaving a work window before the next guard trip (see
// workWindowAfterCompaction).
func compactionTargetBudget(cw, fixedOverhead int64) int64 {
	return int64(float64(usableRequestBudget(cw, fixedOverhead)) * compactionHeadroomRatio)
}

// workWindowAfterCompaction is how much of the guard a compaction can hand back
// as verbatim history: the guard, minus the fixed per-request overhead, minus
// the summary's own allowance (two caps: the carried digest plus the fresh one).
// Sized this way it matches the tail budget compaction actually lands with, so
// the number answers "how many tokens of work until the next compaction" —
// dividing it by the per-step growth estimate gives the interval. It goes
// NEGATIVE when the fixed cost alone exceeds the guard, which means no
// compaction can land at all (32k with a large tool catalogue).
func workWindowAfterCompaction(cw, fixedOverhead int64) int64 {
	return usableRequestBudget(cw, fixedOverhead) - int64(deriveSummaryMaxTokens(cw))*2
}

// contextWindowShortfall reports whether the window is too small for the fixed
// per-request cost to leave a usable work window, and by how much. Callers log
// it so a user on a small window sees WHY compaction runs constantly instead of
// only feeling the slowdown.
func contextWindowShortfall(cw, fixedOverhead int64) (usable int64, short bool) {
	usable = workWindowAfterCompaction(cw, fixedOverhead)
	return usable, usable < minUsableWorkWindow
}

// nextSummarizeResume applies the progress rule to the stall counter: a run
// that got compactionProgressSteps steps of real work done before tripping the
// guard again means the compaction bought a usable window, so the counter
// restarts. Only runs that re-trip immediately keep accumulating — those are
// the spin the cap exists to stop.
func nextSummarizeResume(sig compactionSignal, resumes int) int {
	if sig.steps >= compactionProgressSteps {
		return 1
	}
	return resumes + 1
}

// compactionSignal is what the main loop learned when it tripped the guard, so
// the re-queue step in Run can tell a productive compaction from a spinning
// one. steps is how far the run got before tripping.
type compactionSignal struct {
	overGuard bool // the compaction could not get under the guard
	steps     int  // steps completed before the guard tripped
}

// cacheKeyOrSessionID normalizes a session key used by the per-session
// bookkeeping maps. It exists so the maps key off exactly one value.
func cacheKeyOrSessionID(sessionID string) string { return sessionID }

// deriveKeepRecent returns the number of trailing messages kept verbatim
// during summarization, scaled by context window. Clamped to [4, 12].
func deriveKeepRecent(cw, fixedOverhead int64) int {
	if cw <= 0 {
		cw = 65536
	}
	k := int(cw / 8192)
	if k < 4 {
		k = 4
	}
	if k > 12 {
		k = 12
	}
	// When fixed overhead (tool schemas + system prompt) consumes most of the
	// window, keep far fewer verbatim recent turns so the working context fits
	// under the 70% guard after compression. A fixed 9-message tail alone can
	// exceed the remaining budget on a small window with a large tool catalogue
	// and force repeated re-summarization (the summarize-resume loop). Scale
	// the kept tail down with the available budget; never below 2.
	if fixedOverhead > 0 {
		budget := contextLimit(cw) - fixedOverhead
		if budget < 0 {
			budget = 0
		}
		capByBudget := int(budget / 4096)
		if capByBudget < 2 {
			capByBudget = 2
		}
		if k > capByBudget {
			k = capByBudget
		}
	}
	return k
}

// deriveKeepRecentCount applies the message-count heuristic (deriveKeepRecent)
// and then a TOKEN budget to the actual tail.
//
// The counted heuristic alone cannot see how big the kept messages are: a
// single 88KB model output kept "verbatim" costs ~22k tokens, which on a 64k
// window with a 16k tool catalogue is more than everything left under the
// guard. The tail is therefore walked newest-first and truncated the moment it
// exceeds the budget — never below minKeep messages, so the turn in progress
// stays continuous even when the budget is already blown.
//
// It returns the number of messages to keep, plus whether the budget (rather
// than the count heuristic) decided it. The caller logs the difference, since
// a token-limited tail is the signal that the conversation carries an
// oversized single message.
// tailBoundaryScanLimit bounds how far alignTailBoundary looks back for the
// user message that owns the first kept message. A tool-heavy turn can hold a
// dozen steps; scanning past a whole turn is pointless because the goal message
// is already kept verbatim at index firstUserIdx.
const tailBoundaryScanLimit = 8

// alignTailBoundary moves the start of the verbatim tail back to the user
// message that owns it, so the tail never begins with an assistant message or
// a tool result whose user request was compressed away. A tail that starts
// mid-turn puts summary(assistant) directly before assistant(tool_call) on the
// wire, which strict providers reject and which reads as an orphaned step.
//
// The move only ever keeps MORE history (endCompress shrinks), and it never
// reaches startCompress, which would leave nothing to compress.
func alignTailBoundary(msgs []message.Message, startCompress, endCompress int) int {
	if endCompress <= startCompress || endCompress >= len(msgs) {
		return endCompress
	}
	if startsUserTurn(msgs[endCompress]) {
		return endCompress
	}
	minIdx := startCompress + 1
	if scan := endCompress - tailBoundaryScanLimit; scan > minIdx {
		minIdx = scan
	}
	for i := endCompress - 1; i >= minIdx; i-- {
		if startsUserTurn(msgs[i]) {
			return i
		}
	}
	return endCompress
}

// startsUserTurn reports whether a message is a valid tail start: a real user
// turn or a summary message (which stands in for one).
func startsUserTurn(m message.Message) bool {
	return m.Role == message.User || m.IsSummaryMessage
}

func deriveKeepRecentCount(msgs []message.Message, firstUserIdx int, cw, fixedOverhead int64) (int, bool) {
	// Trailing window must never swallow the task goal.
	maxKeep := len(msgs) - firstUserIdx - 1
	if maxKeep < 0 {
		maxKeep = 0
	}
	k := deriveKeepRecent(cw, fixedOverhead)
	if k > maxKeep {
		k = maxKeep
	}

	minKeep := minRecentTail
	if minKeep > maxKeep {
		minKeep = maxKeep
	}

	budget := recentTailBudget(cw, fixedOverhead)
	if budget <= 0 || maxKeep == 0 {
		return k, false
	}
	// Only a tail LARGER than what the heuristic would keep can be limited by
	// the budget: when the heuristic already keeps fewer messages than the
	// budget could hold, the huge message sits outside the kept tail (it is
	// compressed away), which is a different fix and not this function's job.
	if maxKeep <= k {
		return k, false
	}
	var used int64
	for i := 0; i < maxKeep; i++ {
		msg := msgs[len(msgs)-1-i]
		used += messageTokenCount(msg)
		if used > budget && i+1 > minKeep {
			kept := i
			if kept > k {
				kept = k
			}
			if kept < minKeep {
				kept = minKeep
			}
			// Only report the budget as the deciding factor when it actually
			// cut below the heuristic's choice.
			return kept, kept != k
		}
	}
	return k, false
}

// recentTailBudget is the token budget for the verbatim tail: whatever is left
// of the guard threshold after the fixed per-request overhead (tool schemas +
// system prompt) and the summary's own allowance. It mirrors the arithmetic in
// clampContextUnderLimit so the tail cannot be sized larger than the clamp can
// accept — the previous mismatch (count-only tail vs token-aware clamp) is what
// let a compacted context stay above the guard.
func recentTailBudget(cw, fixedOverhead int64) int64 {
	// Start from the compaction target (headroom reserved), not the raw guard:
	// the tail must fit the same landing zone the closure check measures.
	budget := compactionTargetBudget(cw, fixedOverhead)
	budget -= int64(deriveSummaryMaxTokens(cw)) * 2
	budget -= fixedOverhead / 20 // same margin the clamp reserves
	// The tail also must not eat the work window a compaction exists to leave.
	// Sized up to the clamp's own limit it lands the next request right under
	// the guard: the field log shows the tail growing 1.9k → 16.6k across four
	// compactions while the landing point rose 19k → 36k, i.e. a compaction
	// every few steps. Reserve that window here as well.
	if window := usableRequestBudget(cw, fixedOverhead) -
		int64(deriveSummaryMaxTokens(cw))*2 - reservedWorkWindow(cw, fixedOverhead); window < budget {
		budget = window
	}
	if budget < 512 {
		budget = 512
	}
	return budget
}

// reservedWorkWindow is how much of the usable budget the verbatim tail leaves
// for the run itself: minUsableWorkWindow where the window can afford it, and
// at most half the usable budget where it cannot (a 64k window cannot hold 25k
// of work space next to a ~23k fixed cost — the window-size warning reports
// that case separately).
func reservedWorkWindow(cw, fixedOverhead int64) int64 {
	half := usableRequestBudget(cw, fixedOverhead) / 2
	if half < minUsableWorkWindow {
		return half
	}
	return minUsableWorkWindow
}

// dedupeSummaryDigest collapses repeated lines in a summary digest. It returns
// the text unchanged (and 0) when there is nothing to collapse.
//
// Structural lines (blank, separators, headings, our own bracketed blocks) are
// kept as written — they carry the digest's shape rather than content — and
// very short lines are left alone because deduping them saves nothing.
func dedupeSummaryDigest(text string) (string, int) {
	if text == "" {
		return text, 0
	}
	lines := strings.Split(text, "\n")
	seen := make(map[string]bool, len(lines))
	out := make([]string, 0, len(lines))
	dropped := 0
	for _, line := range lines {
		key := strings.ToLower(strings.Join(strings.Fields(line), " "))
		if len(key) < 12 || strings.HasPrefix(key, "-") && len(key) < 20 ||
			strings.HasPrefix(key, "---") || strings.HasPrefix(key, "#") || strings.HasPrefix(key, "[") {
			out = append(out, line)
			continue
		}
		if seen[key] {
			dropped++
			continue
		}
		seen[key] = true
		out = append(out, line)
	}
	if dropped == 0 {
		return text, 0
	}
	return strings.Join(out, "\n"), dropped
}

// setMessageText replaces a message's text part in place, preserving every
// other part (finish, decision, attachments).
func setMessageText(m *message.Message, text string) {
	for i, part := range m.Parts {
		if _, ok := part.(message.TextContent); ok {
			m.Parts[i] = message.TextContent{Text: text}
			return
		}
	}
	m.Parts = append([]message.ContentPart{message.TextContent{Text: text}}, m.Parts...)
}

// truncateToolOutputDeterministically bounds a tool result without an LLM:
// the structural head / signal lines / tail are kept, the middle is dropped
// with a note, and the whole thing is clipped to the tool-result token cap.
//
// It exists for the ingress path: when the abstractive pass fails (provider
// error, cancellation), the alternative is that a 100k-token dump enters
// history raw — which then costs a full compaction round (two LLM calls,
// 15-70s on a local model) or several. Losing the middle of one dump is the
// cheaper failure, and the model can re-run the tool when it needs the exact
// content (the note says so).
func truncateToolOutputDeterministically(content string, cw int64) string {
	if content == "" {
		return content
	}
	capTokens := int64(deriveToolResultMaxTokens(cw))
	if approxTokenCount(content) <= capTokens {
		// Already within budget: return it byte-for-byte rather than routing it
		// through the structural splitter (which would re-flow its lines).
		return content
	}
	head, tail, signal, bulk := splitToolOutputStructurally(content)

	var out strings.Builder
	if len(head) > 0 {
		out.WriteString(strings.Join(head, "\n"))
		out.WriteString("\n")
	}
	if len(bulk) > 0 {
		fmt.Fprintf(&out, "… [%d lines of middle output dropped to fit the context window; re-run the tool if the exact content is needed] …\n", len(bulk))
	}
	if len(signal) > 0 {
		out.WriteString(strings.Join(signal, "\n"))
		out.WriteString("\n")
	}
	if len(tail) > 0 {
		fmt.Fprintf(&out, "… [%d lines of tail output kept verbatim] …\n", len(tail))
		out.WriteString(strings.Join(tail, "\n"))
	}
	res := out.String()
	if approxTokenCount(res) <= capTokens {
		return res
	}
	return clipMiddleToTokens(res, capTokens)
}

// clipMiddleToTokens keeps the first and last half of the budget and replaces
// the middle, so both the opening context and the final result survive.
func clipMiddleToTokens(text string, maxTokens int64) string {
	if maxTokens <= 0 || tokencount.Count(text) <= maxTokens {
		return text
	}
	half := maxTokens / 2
	if half < 1 {
		// A zero budget means "no limit" to Truncate, which would return the
		// whole text twice instead of clipping it.
		half = 1
	}
	return tokencount.Truncate(text, half) + "\n… [middle clipped] …\n" + tokencount.TruncateKeepTail(text, half)
}

// deriveSummaryMaxTokens returns the hard cap on summary output tokens, ~5% of
// the context window, floored at 512. The cap is 3072 below recommendedContextWindow
// and 6144 at or above it: the cap was sized for 64k-class windows, and on a
// 128k+ window a richer summary costs ~7% of the budget while keeping far more
// durable detail IN the context (which is recall accuracy that does not depend
// on the model choosing to call the recall tool).
func deriveSummaryMaxTokens(cw int64) int {
	if cw <= 0 {
		cw = 65536
	}
	m := int(float64(cw) * 0.05)
	cap := summaryMaxTokensCapSmall
	if cw >= recommendedContextWindow {
		cap = summaryMaxTokensCapLarge
	}
	if m > cap {
		m = cap
	}
	if m < 512 {
		m = 512
	}
	return m
}

// deriveToolResultMaxTokens returns the cap for compressed tool result output,
// ~3% of the context window, floored at 512. The absolute cap follows the same
// rule as the summary: 2000 below recommendedContextWindow (64k behaviour is
// unchanged) and 3000 at or above it, so a compressed result keeps more of its
// middle — and therefore more of what recall may later need to return.
func deriveToolResultMaxTokens(cw int64) int {
	if cw <= 0 {
		cw = 65536
	}
	m := int(float64(cw) * 0.03)
	cap := toolResultMaxTokensCapSmall
	if cw >= recommendedContextWindow {
		cap = toolResultMaxTokensCapLarge
	}
	if m > cap {
		m = cap
	}
	if m < 512 {
		m = 512
	}
	return m
}

// deriveToolResultCompressThreshold returns the token count above which a
// tool result is compressed at ingress, ~6% of context window, floored at 2000.
// It used to sit at 12% (≈7.7k on a 64k window), which let a single large dump
// through uncompressed on every step — the local-model runs then compacted
// every ~4 steps because each step added 10k+ tokens. Compressing earlier is
// far cheaper than a full compaction round (two LLM calls, 15-70s).
//
// The floor is 2000 rather than lower so it always stays ABOVE the recall
// tool's result budget (recallToolTokenBudget): a recall result must never be
// large enough to be re-fed to the compressor. The ceiling stops the trigger
// from scaling away on huge windows (6% of 1M = 60k): the field log shows a
// 25.6k-token fetch result entering the context untouched on a 1M-window model.
func deriveToolResultCompressThreshold(cw int64) int {
	if cw <= 0 {
		cw = 65536
	}
	t := int(float64(cw) * 0.06)
	if t < 2000 {
		t = 2000
	}
	if t > toolResultCompressThresholdCap {
		t = toolResultCompressThresholdCap
	}
	return t
}

// deriveAnchorTokenBudget scales the per-session Rail 0 anchor budget with
// the context window: ~0.5% of cw, clamped to [512, 2048]. Large-window
// models can afford more protected anchors; small windows keep the original
// floor so anchors never crowd out working context.
func deriveAnchorTokenBudget(cw int64) int {
	if cw <= 0 {
		return 512
	}
	b := int(float64(cw) * 0.005)
	if b < 512 {
		b = 512
	}
	if b > 2048 {
		b = 2048
	}
	return b
}

// contextLimit returns the input ceiling for the given context window: 70%
// for normal windows, 62% for small ones (see smallContextLimitRatio).
func contextLimit(cw int64) int64 {
	if cw <= 0 {
		cw = 65536
	}
	ratio := contextLimitRatio
	if cw <= smallContextWindow {
		ratio = smallContextLimitRatio
	}
	return int64(float64(cw) * ratio)
}

var userAgent = fmt.Sprintf("Charm-tigerAgent/%s (https://charm.land/tigerAgent)", version.Version)

//go:embed templates/title.md
var titlePrompt []byte

//go:embed templates/summary.md
var summaryPrompt []byte

// Used to remove <think> tags from generated titles.
var (
	thinkTagRegex       = regexp.MustCompile(`(?s)<think>.*?</think>`)
	orphanThinkTagRegex = regexp.MustCompile(`</?think>`)
)

type SessionAgentCall struct {
	SessionID string
	// RunID, when non-empty, is the caller-supplied correlator that
	// gets echoed back on the notify.RunComplete event emitted for
	// this turn. It is preserved when the call is enqueued behind a
	// busy session so the queued turn's terminal event is still
	// recognisable to the original caller. Callers that need a
	// reliable completion contract (e.g. non-interactive clients against a
	// session that may be busy) MUST set it; SessionID alone is
	// ambiguous when concurrent turns share the same session.
	RunID           string
	Trace           admlog.Trace
	Prompt          string
	ProviderOptions fantasy.ProviderOptions
	Attachments     []message.Attachment
	// Decision, when non-nil, switches this run to the server-side decision
	// mode: a dedicated single-shot turn (internal/agent/decision_turn.go)
	// that returns one structured result instead of running the agentic loop.
	// nil keeps the main loop, byte-for-byte as before.
	Decision *decision.Spec
	// InlineFiles 当轮内联（wire-only）的图片附件（多模态主模型直接看图）；
	// 不持久化，下轮不重放。由 coordinator 在 ingestAttachments 按
	// ModelInfo.SupportsImages 生成。
	InlineFiles []fantasy.FilePart
	// MaxOutputTokens is internal only: logged with each step, never sent (no
	// request carries max_tokens), so the provider decides its own length.
	MaxOutputTokens  int64
	Temperature      *float64
	TopP             *float64
	TopK             *int64
	FrequencyPenalty *float64
	PresencePenalty  *float64
	NonInteractive   bool
	// OnComplete, when non-nil, replaces the default RunComplete
	// publish path: the inner Run hands the terminal payload to this
	// callback instead of emitting it on the RunComplete broker. The
	// coordinator uses this hook to coalesce the unauthorized →
	// re-auth → retry chain into a single user-visible terminal
	// event, so non-interactive clients don't
	// exit on a stale failed-attempt RunComplete before the
	// successful retry. It is intentionally stripped when queueing
	// a busy-session call (see Run): the originating
	// coordinator.Run has long returned by the time the queued
	// recursion drains, so falling back to the default broker
	// publish keeps the event visible to subscribers.
	OnComplete func(notify.RunComplete)
	// Accepted, when non-nil, is the accept reservation taken by
	// BeginAccepted before the call was dispatched onto a goroutine
	// (the client/server fire-and-forget path). Run consumes it under
	// dispatchMu[SessionID] once the accepted -> (cancel-on-entry |
	// queued | active) transition has been chosen. When nil
	// (in-process / local callers like AppWorkspace), behavior is
	// unchanged and no accept tracking applies.
	Accepted *AcceptedRun
	// acceptSeq carries the accept sequence of the handle that produced
	// this call after it has been enqueued and its Accepted handle
	// stripped. The queue-drain paths compare it against a session's
	// cancel mark so a follow-up queued before a cancel is dropped while
	// one queued after the cancel survives. 0 means untracked (an
	// in-process enqueue with no accept reservation), which the drain
	// paths treat as covered by any present mark, preserving the
	// pre-sequence behavior.
	acceptSeq uint64
	// summarizeResumes counts how many times this call has been re-queued
	// after a summarize-triggered interruption. Capped by maxSummarizeResumes
	// (see above) to break the guard -> Summarize -> re-queue loop.
	summarizeResumes int
}

type SessionAgent interface {
	Run(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)
	BeginAccepted(sessionID string) *AcceptedRun
	SetModel(model Model)
	SetTools(tools []fantasy.AgentTool)
	SetSystemPrompt(systemPrompt string)
	Cancel(sessionID string)
	CancelAll()
	IsSessionBusy(sessionID string) bool
	IsSessionActive(sessionID string) bool
	IsBusy() bool
	// ActiveSessionIDs returns the IDs of the sessions that have a run which is
	// active (streaming) or accepted (dispatched, not yet streaming). Callers
	// use it to decide whether a workspace-wide filesystem operation is safe:
	// undo restores the whole working tree and would revert a sibling session's
	// changes too (see coordinator.Undo).
	ActiveSessionIDs() []string
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []string
	ClearQueue(sessionID string)
	Summarize(context.Context, string, fantasy.ProviderOptions) error
	Model() Model
	GenerateTitle(ctx context.Context, sessionID, userPrompt string)
	// Close releases resources the agent owns beyond canceled runs — today
	// the durable Rail 3 archive store (rail3.db). Call it exactly once at
	// teardown, after CancelAll and after in-flight runs have drained.
	Close()
}

type Model struct {
	Client llm.ModelRunner // OpenAI-compatible transport; drives the agentic loop. Production supplies *llm.Client; tests may supply fakes/adapters.
	// ModelInfo carries the model metadata the runtime actually needs
	// (context window, image support, reasoning capabilities, pricing)
	// sourced from tigerAgent.json rather than a vendor catalog.
	ModelInfo config.ModelInfo
	ModelCfg  config.SelectedModel
	FlatRate  bool
}

type sessionAgent struct {
	model              *csync.Value[Model]
	systemPromptPrefix *csync.Value[string]
	systemPrompt       *csync.Value[string]
	tools              *csync.Slice[fantasy.AgentTool]

	isSubAgent                bool
	sessions                  session.Service
	messages                  message.Service
	disableNarrativeStopRetry bool
	maxNarrativeStopRetries   int
	isYolo                    bool
	notify                    pubsub.Publisher[notify.Notification]
	runComplete               pubsub.Publisher[notify.RunComplete]

	// ctxMgr owns the five-rail context architecture (Rail 0 protected
	// anchors, Rail 3 retrieval index, Rail 4 externalized state). The
	// Salience Gate runs through it before every summarization so
	// low-frequency / high-stakes facts survive compression.
	ctxMgr *railctx.Manager

	// maxToolCallsPerStep caps how many tool calls a single model response may
	// produce (see SessionAgentOptions.MaxToolCallsPerStep). 0 = default.
	maxToolCallsPerStep int

	// No-write guard configuration (options.no_write_*). Zero values keep the
	// defaults in loop_detection.go. workingDir + fingerprintWorkspace let the
	// guard treat a bash/download step that changed the git workspace as
	// progress instead of reading (see loop_progress.go).
	workingDir           string
	noWriteNudgeAfter    int
	noWriteNudge2After   int
	noWriteHardStopAfter int
	noWriteTimeBudget    time.Duration
	// jobWaitTimeBudget bounds how long a turn may wait on a still-running
	// background job (options.job_wait_time_budget_ms). 0 = no wall-clock limit.
	jobWaitTimeBudget    time.Duration
	fingerprintWorkspace func(ctx context.Context, dir string) (string, bool)

	// listReadFiles supplies the Read category of the deterministic fact block
	// pinned onto summaries. Nil keeps that category off: reads are the
	// lowest-signal facts, so they are opt-in (options.fact_block_read).
	listReadFiles func(ctx context.Context, sessionID string) ([]string, error)

	// lastSummarizeAt records, per session, when the last compaction was
	// attempted. It rate-limits back-to-back compactions (see summarizeCooldown):
	// a fresh compaction leaves the context far under the guard, so an
	// immediate second one only re-abstracts what was just distilled and
	// stalls the tool loop for another LLM round trip. Guarded by lastSummarizeMu
	// because concurrent sessions share this agent.
	lastSummarizeMu sync.Mutex
	lastSummarizeAt map[string]time.Time
	// maxSummarizeTokens is the configured compaction threshold in committed
	// tokens; 0 keeps the window-derived rule (see summarizeLimit).
	maxSummarizeTokens int64

	// guardSignals carries what the main loop learned when it tripped the
	// pre-send guard for a session, so Run's re-queue step can tell a
	// productive compaction (the run did real work before tripping again) from
	// a spinning one. overGuard marks a compaction that could not get under the
	// guard; steps is how far the run got before tripping.
	forceSummarizeMu sync.Mutex
	guardSignals     map[string]compactionSignal

	// estimateScale records, per session, how much larger the provider's real
	// input count is than the fresh heuristic estimate (see
	// recordEstimateScale). A post-compaction counter has no real usage to
	// anchor to, so Summarize scales its estimate by this ratio: a field run
	// landed at 93% of the guard instead of the target because the heuristic
	// undercounted JSON tool schemas and CJK text by 18%.
	estimateScaleMu sync.Mutex
	estimateScale   map[string]float64

	// loopGuards carries the session-level repetition / no-progress guard
	// state (see loop_detection.go). It lives on the shared agent, keyed by
	// session, because one agent serves every concurrent session.
	loopGuardMu sync.Mutex
	loopGuards  map[string]*loopGuardState

	messageQueue   *csync.Map[string, []SessionAgentCall]
	activeRequests *csync.Map[string, context.CancelFunc]

	// dispatchMu holds a per-session mutex that serializes the
	// accepted -> (cancel-on-entry | queued | active) transition in
	// Run against a concurrent Cancel. The lock is held only during
	// the brief handoff (no DB or LLM I/O under the lock).
	dispatchMu *csync.Map[string, *sync.Mutex]
	// acceptedRuns counts dispatched-but-not-yet-active runs per
	// session. A counter > 0 means a dispatched prompt is in flight
	// and has not yet completed the dispatch handoff in Run. Only
	// BeginAccepted increments it; only AcceptedRun.Close decrements
	// it.
	acceptedRuns *csync.Map[string, int]
	// cancelMark records, per session, a high-water accept sequence: an
	// accepted handle is canceled by it iff the handle's sequence is at
	// or below the mark. Cancel raises the mark to the latest sequence
	// assigned at cancel time, so a single Cancel covers every prompt
	// accepted-but-not-yet-active then, while a prompt accepted later
	// (higher sequence) is never poisoned. Absent or 0 means no pending
	// cancel. It is only raised by Cancel when acceptedRuns > 0, so an
	// idle Escape never records a mark.
	cancelMark *csync.Map[string, uint64]
	// dispatchMuCreate guards lazy creation of per-session entries in
	// dispatchMu so two goroutines can't race to lock different mutex
	// instances for the same session.
	dispatchMuCreate sync.Mutex
	// acceptedMu serializes increments/decrements of acceptedRuns and
	// the assignment of accept sequence numbers from acceptSeqGen. It
	// is separate from dispatchMu so AcceptedRun.Close (which may run
	// while Run holds dispatchMu for the same session) does not
	// deadlock by re-entering the dispatch lock.
	acceptedMu sync.Mutex
	// acceptSeqGen is the monotonic source of accept sequence numbers.
	// Each BeginAccepted increments it under acceptedMu and stamps the
	// returned handle, so sequences strictly increase in accept order
	// across the agent. Cancel uses its current value as the per-session
	// high-water mark.
	acceptSeqGen uint64
}

type SessionAgentOptions struct {
	Model                     Model
	SystemPromptPrefix        string
	SystemPrompt              string
	IsSubAgent                bool
	DisableNarrativeStopRetry bool
	MaxNarrativeStopRetries   int
	IsYolo                    bool
	// MaxToolCallsPerStep caps how many tool calls a single model response may
	// produce. Local / small models that emit a huge batch in one turn easily
	// blow their output token budget and get truncated mid-call, which cascades
	// into malformed JSON, orphaned tool calls, and summarize thrash. Capping
	// the batch forces the work to spread across more (bounded) steps. 0 = use
	// the default (maxToolCallsPerStepDefault).
	MaxToolCallsPerStep int
	// WorkingDir is the workspace root used by the no-write guard's git
	// fingerprint (loop_progress.go). Empty disables fingerprint evidence.
	WorkingDir string
	// NoWriteNudgeAfter / NoWriteNudge2After / NoWriteHardStopAfter configure
	// the no-write guard thresholds (options.no_write_*). 0 = defaults
	// (10 / 15 / 30).
	NoWriteNudgeAfter    int
	NoWriteNudge2After   int
	NoWriteHardStopAfter int
	// NoWriteTimeBudget bounds how long a run may keep reading after its last
	// workspace change before the final-summary request (options.
	// no_write_time_budget_ms). 0 = default (5m).
	NoWriteTimeBudget time.Duration
	// JobWaitTimeBudget bounds how long a turn may wait on a still-running
	// background job (options.job_wait_time_budget_ms). 0 = default (60m);
	// negative = no wall-clock limit.
	JobWaitTimeBudget time.Duration
	ContextDataDir    string
	// FactBlock enables the deterministic [Session Facts] block (files
	// touched, commits, archived #N refs) on summaries. Code-extracted and
	// bounded, so it is on by default where the option is resolved.
	FactBlock bool
	// ProjectMemorySync mirrors options.project_memory_sync: false stops each
	// compaction from merging new constraints/decisions into the cross-session
	// project memory. Entries already stored keep being rendered. Nil means
	// enabled. Coordinators pass a callback that reads the live config, so a
	// config change reaches the already-built agent's compactions.
	ProjectMemorySync func() bool
	// ReadFiles lists the files a session read; nil leaves the Read category
	// out of the fact block (opt-in).
	ReadFiles func(ctx context.Context, sessionID string) ([]string, error)
	// ProjectStore is shared by every agent built by one coordinator. Sharing
	// keeps project-memory syncs in one read-modify-write domain; nil creates a
	// standalone store for direct/test SessionAgent construction.
	ProjectStore *railctx.ProjectStore
	// MaxSummarizeTokens is the compaction threshold in committed tokens
	// (system prompt + tool schemas + history + recall). Zero keeps the
	// window-derived rule; a configured value only makes compaction earlier
	// (it is clamped to the window's own guard). See
	// config.Options.MaxSummarizeTokens.
	MaxSummarizeTokens int64
	// Expander, when non-nil, enables LLM query expansion for Rail 3 recall
	// (the no-embedding answer to paraphrase recall). Nil keeps the single
	// query recall path and is the default.
	Expander    railctx.QueryExpander
	Sessions    session.Service
	Messages    message.Service
	Tools       []fantasy.AgentTool
	Notify      pubsub.Publisher[notify.Notification]
	RunComplete pubsub.Publisher[notify.RunComplete]
}

// newContextManager builds the five-rail context manager, attaching a durable
// SQLite store (rail3.db beside tigerAgent.db) when a data directory is
// configured so Rail 3 recall survives restarts. A missing or unwritable store
// degrades to in-memory recall rather than failing the session.
func newContextManager(dataDir string, projectStore *railctx.ProjectStore) *railctx.Manager {
	var store railctx.EntryStore
	if dataDir != "" {
		if st, err := railctx.NewSQLiteStore(dataDir); err == nil {
			store = st
		} else {
			slog.Error("Agent: failed to open rail3 store; falling back to in-memory recall",
				"dir", dataDir, "error", err)
		}
	}
	// Every agent built for the same data directory hydrates the same rail3
	// archive; share one copy of the retrieval indexes instead of paying
	// tens of megabytes per agent (the task sub-agent is rebuilt on every
	// config revision).
	mgr := railctx.NewManagerWithStoreKey(store, sharedIndexKey(dataDir))
	// Cross-session project memory tier: durable constraints/decisions that
	// survive session boundaries. Coordinators pass one shared store to every
	// agent; direct callers fall back to a standalone store.
	if projectStore == nil {
		projectStore = railctx.NewProjectStore(dataDir)
	}
	mgr.Project = projectStore
	return mgr
}

// sharedIndexKey scopes the shared Rail 3 retrieval indexes to one data
// directory. An empty directory means in-memory only: those managers keep
// private indexes so unrelated agents never leak recall into each other.
func sharedIndexKey(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dataDir); err == nil {
		return abs
	}
	return dataDir
}

// buildContextManager constructs the context manager and runs a best-effort
// reconcile so orphaned Rail 3 archives (from any past accident) self-heal.
func buildContextManager(opts SessionAgentOptions) *railctx.Manager {
	mgr := newContextManager(opts.ContextDataDir, opts.ProjectStore)
	mgr.FactBlock = opts.FactBlock
	mgr.ProjectMemorySync = opts.ProjectMemorySync
	if opts.Expander != nil {
		mgr.SetExpander(opts.Expander)
	}
	// The orphan prune is a maintenance job, not per-agent setup: it used to run
	// for every SessionAgent, i.e. for the coder agent and the task sub-agent of
	// every coordinator build and again on each UpdateModels rebuild (one full
	// Sessions.List + a DISTINCT scan of rail3.db each time). Run it once per
	// data directory per process, and never for sub-agents (the parent has
	// already done it in the same workspace).
	if mgr.Store != nil && opts.Sessions != nil && !opts.IsSubAgent {
		reconcileRail3Once(opts.ContextDataDir, opts.Sessions, mgr)
	}
	return mgr
}

// reconcileRail3Once runs the orphan prune at most once per data directory per
// process. Unlike a bare sync.Once it only marks the directory done after a
// successful pass, so a transient Sessions.List / Reconcile error is retried on
// the next agent build instead of disabling the GC until restart.
func reconcileRail3Once(dataDir string, sessions session.Service, mgr *railctx.Manager) {
	stateAny, _ := reconcileStates.LoadOrStore(dataDir, &reconcileState{})
	state := stateAny.(*reconcileState)

	state.mu.Lock()
	defer state.mu.Unlock()
	if state.done {
		return
	}

	list, err := sessions.List(context.Background())
	if err != nil {
		slog.Warn("Agent: rail3 reconcile skipped; could not list sessions", "error", err)
		return
	}
	valid := make([]string, 0, len(list))
	for _, s := range list {
		valid = append(valid, s.ID)
	}
	if n, err := mgr.Reconcile(valid); err != nil {
		slog.Error("Agent: rail3 reconcile failed; orphans may remain", "error", err)
		return
	} else if n > 0 {
		slog.Info("Agent: pruned orphaned rail3 entries from deleted sessions", "count", n)
	}
	state.done = true
}

// reconcileState guards one data directory's orphan prune.
type reconcileState struct {
	mu   sync.Mutex
	done bool
}

// reconcileStates maps data directory -> prune state.
var reconcileStates sync.Map

func NewSessionAgent(
	opts SessionAgentOptions,
) SessionAgent {
	// The context manager is built first so the recall tool (the model's
	// active Rail 3 retrieval channel) can be injected into the tool list
	// alongside the coordinator-provided catalogue.
	ctxMgr := buildContextManager(opts)
	return &sessionAgent{
		model:                     csync.NewValue(opts.Model),
		systemPromptPrefix:        csync.NewValue(opts.SystemPromptPrefix),
		systemPrompt:              csync.NewValue(opts.SystemPrompt),
		isSubAgent:                opts.IsSubAgent,
		sessions:                  opts.Sessions,
		messages:                  opts.Messages,
		disableNarrativeStopRetry: opts.DisableNarrativeStopRetry,
		maxNarrativeStopRetries:   opts.MaxNarrativeStopRetries,
		maxToolCallsPerStep:       opts.MaxToolCallsPerStep,
		workingDir:                opts.WorkingDir,
		noWriteNudgeAfter:         opts.NoWriteNudgeAfter,
		noWriteNudge2After:        opts.NoWriteNudge2After,
		noWriteHardStopAfter:      opts.NoWriteHardStopAfter,
		noWriteTimeBudget:         opts.NoWriteTimeBudget,
		jobWaitTimeBudget:         resolveJobWaitTimeBudget(opts.JobWaitTimeBudget),
		fingerprintWorkspace:      workspaceFingerprint,
		listReadFiles:             opts.ReadFiles,
		tools:                     csync.NewSliceFrom(withRecallTool(opts.Tools, ctxMgr)),
		isYolo:                    opts.IsYolo,
		notify:                    opts.Notify,
		runComplete:               opts.RunComplete,
		ctxMgr:                    ctxMgr,
		messageQueue:              csync.NewMap[string, []SessionAgentCall](),
		activeRequests:            csync.NewMap[string, context.CancelFunc](),
		dispatchMu:                csync.NewMap[string, *sync.Mutex](),
		acceptedRuns:              csync.NewMap[string, int](),
		cancelMark:                csync.NewMap[string, uint64](),
		lastSummarizeAt:           make(map[string]time.Time),
		guardSignals:              make(map[string]compactionSignal),
		estimateScale:             make(map[string]float64),
		loopGuards:                make(map[string]*loopGuardState),
		maxSummarizeTokens:        opts.MaxSummarizeTokens,
	}
}

// summarizeLimit is the compaction threshold in committed tokens: the
// configured options.max_summarize_tokens when set, otherwise the
// window-derived rule (contextLimit). It is what the pre-send guard and the
// post-compaction closure check compare against.
func (a *sessionAgent) summarizeLimit(cw int64) int64 {
	if a.maxSummarizeTokens > 0 {
		return a.maxSummarizeTokens
	}
	return contextLimit(cw)
}

// sizingContext is the window compaction sizes itself against. A configured
// threshold is translated back into the window it implies, so every budget
// derived from the window -- compaction target, tail budget, keep count,
// summary/tool-result caps -- follows the threshold instead of contradicting
// it (a target above the threshold would re-trip the guard immediately). A
// threshold above the window's own guard is clamped to the real window, i.e.
// it can only make compaction earlier.
func (a *sessionAgent) sizingContext(model Model) int64 {
	cw := int64(model.ModelInfo.ContextWindow)
	if a.maxSummarizeTokens <= 0 || cw <= 0 {
		return cw
	}
	ratio := contextLimitRatio
	if cw <= smallContextWindow {
		ratio = smallContextLimitRatio
	}
	scaled := int64(float64(a.maxSummarizeTokens) / ratio)
	if scaled >= cw {
		return cw
	}
	return scaled
}

// waitSummarizeCooldown blocks until the session's summarize cooldown expires
// so the caller can retry a compaction that was legitimately skipped. It is
// context-cancelable and never waits longer than one cooldown window.
func (a *sessionAgent) waitSummarizeCooldown(ctx context.Context, sessionID string) error {
	a.lastSummarizeMu.Lock()
	last := a.lastSummarizeAt[sessionID]
	a.lastSummarizeMu.Unlock()
	if last.IsZero() {
		return nil
	}
	remaining := time.Until(last.Add(summarizeCooldown))
	if remaining <= 0 {
		return nil
	}
	slog.Info("Agent: waiting out the summarize cooldown before retrying compaction",
		"session", sessionID, "remaining", remaining.String())
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// noteGuardTrip records that the main loop tripped the pre-send guard for a
// session after completing `steps` steps.
func (a *sessionAgent) noteGuardTrip(sessionID string, steps int) {
	a.forceSummarizeMu.Lock()
	defer a.forceSummarizeMu.Unlock()
	sig := a.guardSignals[cacheKeyOrSessionID(sessionID)]
	sig.steps = steps
	a.guardSignals[cacheKeyOrSessionID(sessionID)] = sig
}

// takeGuardSignal reads and clears the guard signal for a session.
func (a *sessionAgent) takeGuardSignal(sessionID string) compactionSignal {
	a.forceSummarizeMu.Lock()
	defer a.forceSummarizeMu.Unlock()
	key := cacheKeyOrSessionID(sessionID)
	sig := a.guardSignals[key]
	delete(a.guardSignals, key)
	return sig
}

// markCompactionOverGuard records that a compaction could not bring the session
// under the guard, so the re-queued turn ends with an explicit error.
func (a *sessionAgent) markCompactionOverGuard(sessionID string) {
	a.forceSummarizeMu.Lock()
	defer a.forceSummarizeMu.Unlock()
	key := cacheKeyOrSessionID(sessionID)
	sig := a.guardSignals[key]
	sig.overGuard = true
	a.guardSignals[key] = sig
}

// AcceptedRun owns exactly one accept reservation taken by
// BeginAccepted. It is the only carrier of accept-state across the
// backend.runAgent / Coordinator.Run / sessionAgent.Run layers: a
// counter > 0 means a dispatched prompt is in flight and has not yet
// completed the dispatch handoff in Run. Close is the only way to
// release the reservation and is idempotent.
type AcceptedRun struct {
	agent     *sessionAgent
	sessionID string
	// seq is the monotonic accept sequence stamped by BeginAccepted. A
	// cancel covers this handle iff seq is at or below the session's
	// cancel mark, so a handle accepted after a cancel (higher seq) is
	// never poisoned by it.
	seq  uint64
	done atomic.Bool
}

// Close decrements the accept counter for this reservation. It is safe
// to call multiple times; only the first call has effect.
func (r *AcceptedRun) Close() {
	if r == nil {
		return
	}
	if !r.done.CompareAndSwap(false, true) {
		return
	}
	r.agent.endAccepted(r.sessionID)
}

// SessionID exposes the session this reservation is for so the run path
// can use it without an extra parameter.
func (r *AcceptedRun) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

// BeginAccepted increments the accept counter for sessionID and returns
// a handle whose Close is the only way to decrement it. It is the only
// entry point that mutates acceptedRuns.
func (a *sessionAgent) BeginAccepted(sessionID string) *AcceptedRun {
	a.acceptedMu.Lock()
	defer a.acceptedMu.Unlock()
	count, _ := a.acceptedRuns.Get(sessionID)
	a.acceptedRuns.Set(sessionID, count+1)
	a.acceptSeqGen++
	return &AcceptedRun{agent: a, sessionID: sessionID, seq: a.acceptSeqGen}
}

// endAccepted decrements the accept counter for sessionID. It is only
// called via AcceptedRun.Close. It uses a dedicated lock (not the
// per-session dispatch mutex) so it can run while Run holds dispatchMu
// for the same session without deadlocking.
//
// When the count reaches zero the session's cancel mark is dropped: no
// accepted handle remains for it to cover, and any handle accepted later
// gets a strictly higher sequence that the mark would not match anyway.
// Handles canceled on entry never reach RunComplete, so this is the only
// place that clears the mark for an all-canceled batch. Sibling handles
// covered by the same mark are serialized on the per-session dispatch
// mutex and read the mark before they Close, so this never clears it out
// from under a covered handle still waiting to enter Run.
func (a *sessionAgent) endAccepted(sessionID string) {
	a.acceptedMu.Lock()
	defer a.acceptedMu.Unlock()
	count, ok := a.acceptedRuns.Get(sessionID)
	if !ok || count <= 1 {
		a.acceptedRuns.Del(sessionID)
		a.cancelMark.Del(sessionID)
		return
	}
	a.acceptedRuns.Set(sessionID, count-1)
}

// sessionMu returns the per-session dispatch mutex, creating it on first
// use. Creation is guarded so concurrent callers always observe the same
// mutex instance for a given session.
func (a *sessionAgent) sessionMu(sessionID string) *sync.Mutex {
	if mu, ok := a.dispatchMu.Get(sessionID); ok {
		return mu
	}
	a.dispatchMuCreate.Lock()
	defer a.dispatchMuCreate.Unlock()
	if mu, ok := a.dispatchMu.Get(sessionID); ok {
		return mu
	}
	mu := &sync.Mutex{}
	a.dispatchMu.Set(sessionID, mu)
	return mu
}

// enqueueCall appends call to the session's message queue. The
// OnComplete hook is stripped: the caller that supplied it (typically
// coordinator.Run) has its own retry/coalesce scope that ends when it
// returns, so by the time the queue drains nobody is left to consume the
// buffered terminal event. The recursive Run falls back to the default
// broker publish, which is what existing subscribers expect for queued
// turns.
func (a *sessionAgent) enqueueCall(call SessionAgentCall) {
	admlog.Emit(slog.LevelInfo, "agent.queue", "agent.queue.enqueue", "Prompt queued", map[string]any{"queued": a.QueuedPrompts(call.SessionID) + 1}, call.Trace)
	existing, ok := a.messageQueue.Get(call.SessionID)
	if !ok {
		existing = []SessionAgentCall{}
	}
	queued := call
	if call.Accepted != nil {
		// Preserve the accept sequence after the handle is stripped so
		// the queue-drain paths can tell a follow-up queued before a
		// cancel (covered by the mark) from one queued after it.
		queued.acceptSeq = call.Accepted.seq
	}
	queued.OnComplete = nil
	queued.Accepted = nil
	existing = append(existing, queued)
	a.messageQueue.Set(call.SessionID, existing)
}

// drainQueueForStep partitions the session's queued calls for the current
// streaming step under the per-session dispatch mutex so the filtering is
// atomic against a concurrent Cancel: canceledBySeq requires the caller to
// hold that mutex, and evaluating it here (rather than after unlocking)
// prevents a cancel recorded between the drain and the check from being
// observed inconsistently.
//
// Calls covered by a pending cancel are dropped; the dropped ones that
// carry a RunID are returned in canceledWithRunID so the caller can
// publish their terminal cancelled RunComplete (a caller waiting on that
// RunID, e.g. non-interactive clients, would otherwise hang). Uncanceled calls without
// a RunID are returned in fold to be folded into the active turn,
// preserving the existing follow-up behavior. Uncanceled calls that carry
// a RunID are left in the queue so each runs as its own turn via the
// recursive run path and publishes its own RunComplete, giving every
// RunID-bearing prompt an explicit lifecycle instead of being silently
// absorbed into another turn. fold is processed by the caller without the
// lock held.
func (a *sessionAgent) drainQueueForStep(sessionID string) (fold, canceledWithRunID []SessionAgentCall) {
	dispatchLock := a.sessionMu(sessionID)
	dispatchLock.Lock()
	defer dispatchLock.Unlock()
	queuedCalls, _ := a.messageQueue.Get(sessionID)
	var keep []SessionAgentCall
	for _, queued := range queuedCalls {
		if a.canceledBySeq(sessionID, queued.acceptSeq) {
			if queued.RunID != "" {
				canceledWithRunID = append(canceledWithRunID, queued)
			}
			continue
		}
		if queued.RunID != "" {
			keep = append(keep, queued)
			continue
		}
		fold = append(fold, queued)
	}
	if len(keep) == 0 {
		a.messageQueue.Del(sessionID)
	} else {
		a.messageQueue.Set(sessionID, keep)
	}
	return fold, canceledWithRunID
}

// publishCanceledQueueDrops emits a terminal cancelled RunComplete for
// every dropped queued call that carries a RunID. A queued prompt removed
// from the queue without ever running — covered by a pending cancel, or
// cleared by Cancel/ClearQueue — would otherwise leave a caller blocked on
// that RunID: non-interactive clients ignore live message events and exit only on a
// RunComplete whose RunID matches. Calls without a RunID had no such waiter
// and are dropped silently as before. A detached, bounded context keeps the
// must-deliver publish alive even when the run context that triggered the
// drop is already canceled.
func (a *sessionAgent) publishCanceledQueueDrops(drops []SessionAgentCall) {
	for _, d := range drops {
		emitQueueDrop(d, "cancelled")
	}
	var hasRunID bool
	for _, d := range drops {
		if d.RunID != "" {
			hasRunID = true
			break
		}
	}
	if !hasRunID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, d := range drops {
		if d.RunID == "" {
			continue
		}
		a.publishRunComplete(ctx, d, notify.RunComplete{
			SessionID: d.SessionID,
			RunID:     d.RunID,
			Cancelled: true,
		})
	}
}

// clearQueueAndNotify removes all queued prompts for the session and
// publishes a terminal cancelled RunComplete for any that carried a RunID,
// so callers waiting on those RunIDs (e.g. non-interactive clients) are not left
// hanging when their queued prompt is discarded without running.
func (a *sessionAgent) clearQueueAndNotify(sessionID string) {
	queued, ok := a.messageQueue.Get(sessionID)
	a.messageQueue.Del(sessionID)
	if !ok {
		return
	}
	a.publishCanceledQueueDrops(queued)
}

// clearPendingCancel removes any pending-cancel mark for sessionID. It
// takes the per-session dispatch lock so it is ordered against Cancel
// and the dispatch handoff.
func (a *sessionAgent) clearPendingCancel(sessionID string) {
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	a.cancelMark.Del(sessionID)
}

// canceledBySeq reports whether an accepted handle or queued call with
// the given accept sequence is covered by a pending cancel for the
// session. Callers must hold the session's dispatch mutex. A tracked
// sequence (seq > 0) is covered only when it is at or below the cancel
// high-water mark, so a prompt accepted after the cancel (higher seq) is
// never poisoned. An untracked sequence (seq == 0, an in-process enqueue
// with no accept reservation) is covered whenever any mark is present,
// preserving the pre-sequence behavior. The mark is not consumed: it
// stays so every sibling handle it covers observes the same cancel, and
// a later handle (higher seq) ignores it regardless.
func (a *sessionAgent) canceledBySeq(sessionID string, seq uint64) bool {
	mark, ok := a.cancelMark.Get(sessionID)
	if !ok || mark == 0 {
		return false
	}
	return seq == 0 || seq <= mark
}

// IsSessionGoneErr reports whether err is a SQLite foreign-key violation.
// The message/file tables' only foreign key targets sessions, so during run
// persistence this can only mean the session row was deleted (e.g. the user
// removed the conversation while the run was still active). Matched on error
// text because the codebase builds against two swappable SQLite drivers
// (modernc and ncruces); same signal as internal/shell.PersistOutput.
func IsSessionGoneErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

// persistCanceledTurn writes the user/assistant records for a turn that
// was canceled before (or just as) streaming would have produced them.
// It creates the user message only when it was not already created by an
// earlier createUserMessage call (userMsgCreated), then writes an
// assistant message with FinishReasonCanceled. Both writes use
// context.WithoutCancel(ctx) so workspace shutdown (which cancels the run
// context) can't drop them.
func (a *sessionAgent) persistCanceledTurn(ctx context.Context, call SessionAgentCall, userMsgCreated bool) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if !userMsgCreated {
		if _, err := a.createUserMessage(writeCtx, call); err != nil {
			if IsSessionGoneErr(err) {
				return nil
			}
			return err
		}
	}
	largeModel := a.model.Get()
	assistant, err := a.messages.Create(writeCtx, call.SessionID, message.CreateMessageParams{
		Role:     message.Assistant,
		Parts:    []message.ContentPart{},
		Model:    largeModel.ModelCfg.Model,
		Provider: largeModel.ModelCfg.Provider,
	})
	if err != nil {
		if IsSessionGoneErr(err) {
			return nil
		}
		return err
	}
	assistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
	err = a.messages.Update(writeCtx, assistant)
	if IsSessionGoneErr(err) {
		return nil
	}
	return err
}

// publishRunComplete emits the authoritative terminal event for a turn.
// It honors the per-call OnComplete hook when set (so the coordinator can
// coalesce retries) and otherwise falls back to the RunComplete broker.
// ctx is used only for the bounded-blocking must-deliver publish; the
// terminal payload is supplied by the caller. This is the single emit path
// shared by the streaming defer and the cancel-on-entry early return so a
// caller waiting on RunComplete (e.g. a non-interactive client with a RunID) always
// observes exactly one terminal event regardless of which Run branch ends
// the turn.
func (a *sessionAgent) publishRunComplete(ctx context.Context, call SessionAgentCall, complete notify.RunComplete) {
	if call.OnComplete != nil {
		call.OnComplete(complete)
		return
	}
	if a.runComplete == nil {
		return
	}
	a.runComplete.PublishMustDeliver(ctx, pubsub.UpdatedEvent, complete)
}

// providerErrorHeadline renders the headline stored for a provider failure.
// Some providers send no title and only a message — sometimes a raw body
// fragment such as {"model":"x"} — and falling back to a bare "Provider
// Error" hides the reason from both the chat bubble and the stored message, so
// the provider's own message becomes the headline in that case.
func providerErrorHeadline(err *fantasy.ProviderError, fallback string) string {
	if title := stringext.Capitalize(strings.TrimSpace(err.Title)); title != "" {
		return title
	}
	if headline := providerErrorExcerpt(err.Message); headline != "" {
		return headline
	}
	return fallback
}

// providerErrorDetail keeps the provider's message together with the HTTP status
// so a stored finish marker is diagnosable on its own.
func providerErrorDetail(err *fantasy.ProviderError) string {
	detail := strings.TrimSpace(err.Message)
	if err.StatusCode != 0 {
		if detail == "" {
			return fmt.Sprintf("HTTP %d", err.StatusCode)
		}
		return fmt.Sprintf("HTTP %d: %s", err.StatusCode, detail)
	}
	return detail
}

// providerErrorExcerpt collapses a provider message into one bounded line
// (headlines are rendered in the chat bubble and stored per assistant message).
func providerErrorExcerpt(message string) string {
	text := strings.Join(strings.Fields(message), " ")
	if text == "" {
		return ""
	}
	const limit = 160
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

// ValidateCall performs the cheap structural validation that
// sessionAgent.Run requires before a call can be dispatched: a call must
// carry either a non-empty prompt or a text attachment, and it must name a
// session. It is exported so callers that accept a run before dispatching it
// (e.g. backend.SendMessage) can apply the same checks and keep the error
// contract consistent.
func ValidateCall(call SessionAgentCall) error {
	if call.Prompt == "" && !message.ContainsTextAttachment(call.Attachments) {
		return ErrEmptyPrompt
	}
	if call.SessionID == "" {
		return ErrSessionMissing
	}
	if call.Decision != nil {
		spec := call.Decision.Normalize()
		if err := spec.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (a *sessionAgent) Run(ctx context.Context, call SessionAgentCall) (result *fantasy.AgentResult, retErr error) {
	if err := ValidateCall(call); err != nil {
		return nil, err
	}
	call.Trace = turnTrace(ctx, call)
	ctx = admlog.WithTrace(ctx, call.Trace)

	// genCtx/cancel are the run context and its cancel func. For the
	// accepted (fire-and-forget) dispatch path they are created under
	// dispatchMu below so a concurrent Cancel can observe the
	// activeRequests entry before the assistant message exists. For
	// the in-process path they stay nil here and are created later,
	// preserving the original ordering.
	var (
		genCtx           context.Context
		cancel           context.CancelFunc
		activeRegistered bool
		userMsgCreated   bool
	)

	if call.Accepted != nil {
		// Serialize the accepted -> (cancel-on-entry | queued |
		// active) transition against a concurrent Cancel. Cancel takes
		// the same per-session lock, so every cancel observes at least
		// one of: a cancel mark, an activeRequests entry, or a
		// messageQueue entry it then clears.
		mu := a.sessionMu(call.SessionID)
		mu.Lock()

		if a.canceledBySeq(call.SessionID, call.Accepted.seq) {
			// Cancel-on-entry: a cancel arrived while this run was
			// dispatched but not yet active, and this handle's accept
			// sequence is at or below the session's cancel mark. The
			// mark is left in place so sibling handles it also covers
			// observe the same cancel; release the accept reservation,
			// drop the lock, and persist a canceled turn without
			// entering Stream.
			//
			// This path returns before the streaming defer that
			// publishes RunComplete is installed, so emit the terminal
			// event explicitly. Without it, a caller waiting on
			// RunComplete for this RunID (e.g. a non-interactive client, which
			// ignores message events and blocks on RunComplete) would
			// hang on an immediately-canceled accepted run.
			call.Accepted.Close()
			mu.Unlock()
			complete := notify.RunComplete{
				SessionID: call.SessionID,
				RunID:     call.RunID,
				Cancelled: true,
			}
			if err := a.persistCanceledTurn(ctx, call, false); err != nil {
				complete.Error = err.Error()
				a.publishRunComplete(ctx, call, complete)
				return nil, err
			}
			a.publishRunComplete(ctx, call, complete)
			return nil, nil
		}

		if a.IsSessionBusy(call.SessionID) {
			// Busy: an earlier prompt is active. Queue this call and
			// release the accept reservation. A Cancel arriving after
			// this point sees the active entry and clears the queue.
			a.enqueueCall(call)
			call.Accepted.Close()
			mu.Unlock()
			return nil, nil
		}

		// Idle: become the active run. Register the cancel func before
		// dropping the lock so a Cancel that arrives between here and
		// assistant creation is not lost.
		runCtx := context.WithValue(ctx, tools.SessionIDContextKey, call.SessionID)
		genCtx, cancel = context.WithCancel(runCtx)
		a.activeRequests.Set(call.SessionID, cancel)
		activeRegistered = true
		call.Accepted.Close()
		mu.Unlock()

		defer cancel()
		defer a.activeRequests.Del(call.SessionID)
	} else if a.IsSessionBusy(call.SessionID) {
		// Queue the message if busy. Strip OnComplete: the caller that
		// supplied the hook (typically coordinator.Run) has its own
		// retry/coalesce scope that ends when it returns, so by the time
		// the queue drains nobody is left to consume the buffered
		// terminal event. The recursive Run will fall back to the
		// default broker publish, which is what existing subscribers
		// expect for queued turns.
		a.enqueueCall(call)
		return nil, nil
	}

	// Copy mutable fields under lock to avoid races with SetTools/SetModel.
	var currentAssistant *message.Message
	var skipRunComplete bool
	turnFinalizer := admlog.NewTurnFinalizer(call.Trace)
	startTurnEvent(call, call.Trace, a.model.Get(), 0)
	defer func() {
		if rec := recover(); rec != nil {
			panicAttrs := turnEndAttrs(call.Trace)
			panicAttrs["err"] = admlog.E("panic", "agent turn panicked")
			turnFinalizer.EndTurn("error", "unknown", panicAttrs)
			panic(rec)
		}
		empty := retErr == nil && currentAssistant == nil
		finishTurn(turnFinalizer, call, call.Trace, retErr, ctx, empty)
	}()
	agentTools := a.tools.Copy()
	largeModel := a.model.Get()
	systemPrompt := a.systemPrompt.Get()
	promptPrefix := a.systemPromptPrefix.Get()
	var instructions strings.Builder

	for _, server := range mcp.GetStates() {
		if server.State != mcp.StateConnected {
			continue
		}
		if s := server.Client.InitializeResult().Instructions; s != "" {
			instructions.WriteString(s)
			instructions.WriteString("\n\n")
		}
	}

	if s := instructions.String(); s != "" {
		systemPrompt += "\n\n<mcp-instructions>\n" + s + "\n</mcp-instructions>"
	}

	// The agentic loop is driven by runMainLoopWithLLM, the Phase 1
	// config-driven OpenAI-compatible transport. largeModel.Client is an
	// llm.ModelRunner; in production it is the concrete *llm.Client (always
	// set by the coordinator), and in tests it may be a fake/adapter (e.g. a
	// wrapper around a fantasy.LanguageModel) so the same loop is exercised
	// without a live HTTP transport.

	currentSession, err := a.sessions.Get(ctx, call.SessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	msgs, err := a.getSessionMessages(ctx, currentSession)
	if err != nil {
		return nil, fmt.Errorf("failed to get session messages: %w", err)
	}

	var wg sync.WaitGroup
	// Generate title from the first real (non-shell) user prompt.
	if !hasUserTextMessage(msgs) {
		titleCtx := ctx // Copy to avoid race with ctx reassignment below.
		wg.Go(func() {
			a.GenerateTitle(titleCtx, call.SessionID, call.Prompt)
		})
	}
	defer wg.Wait()

	// Add the user message to the session. Skip this on a summarize
	// resume: the re-queued call re-enters Run with summarizeResumes > 0,
	// and its Prompt already has summarizeResumeNote prepended (see the
	// re-queue branch below). Re-persisting it would create a SECOND user
	// message carrying that note, which the TUI then renders as if the user
	// typed "The previous session was interrupted...", making it appear on
	// every summarize-triggering turn. The original user message from the
	// first Run is already in the history; the resumed attempt still gets
	// the note via buildCurrentUserMessage (wire-only, not persisted).
	if call.summarizeResumes == 0 {
		_, err = a.createUserMessage(ctx, call)
		if err != nil {
			return nil, err
		}
		userMsgCreated = true
	}

	// Add the session to the context.
	ctx = context.WithValue(ctx, tools.SessionIDContextKey, call.SessionID)

	// For the accepted dispatch path the run context and cancel func
	// were already created and registered under dispatchMu above; reuse
	// them. For the in-process path create them here, preserving the
	// original ordering.
	if !activeRegistered {
		genCtx, cancel = context.WithCancel(ctx)
		a.activeRequests.Set(call.SessionID, cancel)

		defer cancel()
		defer a.activeRequests.Del(call.SessionID)
	}
	// Drain any debounced message updates before returning. message.Service
	// already flushes synchronously on terminal updates, but a defer here
	// guarantees the contract at every Run exit (success, error, panic
	// recovery upstream) without callers needing to know.
	//
	// After the flush completes — meaning all per-message
	// Publish(UpdatedEvent) calls have fired and been buffered into
	// every subscriber's channel — publish the authoritative
	// RunComplete event for this turn. The flush-then-publish order
	// gives well-behaved clients the best chance of seeing the final
	// message event before RunComplete; the embedded Text field
	// reconciles for clients that observe the events out of order
	// (the pubsub broker fan-in does not serialize publishes from
	// different upstream brokers).
	defer func() {
		// Use a context detached from the run context: workspace
		// shutdown cancels ctx before this goroutine returns, but the
		// buffered streaming deltas must still land before the DB is
		// closed. A short timeout bounds the flush.
		flushCtx, flushCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer flushCancel()
		if flushErr := a.messages.FlushAll(flushCtx); flushErr != nil {
			slog.Error("Failed to flush pending message updates after run", "error", flushErr)
		}
		if skipRunComplete {
			return
		}
		complete := notify.RunComplete{SessionID: call.SessionID, RunID: call.RunID}
		if currentAssistant != nil {
			complete.MessageID = currentAssistant.ID
			complete.Text = currentAssistant.Content().String()
		}
		if retErr != nil {
			if IsSessionGoneErr(retErr) {
				// The session was deleted while the run was still active, so
				// the final persistence writes had no parent row to attach to.
				// There is nothing left to report to the user: end the turn as
				// cancelled instead of surfacing the raw constraint failure.
				slog.Debug("Ending run after session deletion instead of reporting constraint error", "session_id", call.SessionID, "error", retErr)
				complete.Cancelled = true
			} else {
				complete.Error = retErr.Error()
				complete.Cancelled = errors.Is(retErr, context.Canceled)
			}
		} else if ctx.Err() != nil {
			complete.Cancelled = true
		}
		// A turn that ended "successfully" yet produced no usable output —
		// no narrative text and no tool call, or the assistant message was
		// dropped entirely because it only ever carried reasoning — is a
		// silent failure. Flag it so clients can tell the user instead of
		// treating the run as a normal completion.
		if complete.Error == "" && !complete.Cancelled {
			// Leftover todos: the model gave a final answer while its task list
			// still had open items. The stop is terminal (the main loop no longer
			// nudges prose stops based on todos); report the count so clients can
			// warn instead of trusting the closing prose.
			complete.IncompleteTodos = session.CountIncompleteTodos(currentSession.Todos)
			if currentAssistant == nil {
				complete.EmptyOutput = true
			} else if complete.Text == "" && len(currentAssistant.ToolCalls()) == 0 && !currentAssistant.HasDecisionResult() {
				// A decision turn legitimately carries its answer in a decision
				// part with no assistant text, so it is not an empty output.
				complete.EmptyOutput = true
			}
		}
		// Prefer the per-call hook when supplied so the coordinator
		// can coalesce retries (e.g. unauthorized → re-auth → retry)
		// into a single user-visible terminal event. The fallback
		// must-deliver publish applies bounded-blocking semantics to
		// the authoritative terminal event so a momentarily-full
		// subscriber channel can't silently drop it and hang
		// non-interactive clients waiting on RunComplete.
		a.publishRunComplete(ctx, call, complete)
	}()

	history, files := a.preparePrompt(ctx, msgs)
	// 当轮图片内联（wire-only）：多模态主模型直接从本请求的 image parts
	// 看图；通过独立的 wire-only 通道传递，不写入本轮 user 消息的持久化
	// parts，随轮结束即丢弃、下轮不重放。
	files = append(files, call.InlineFiles...)

	startTime := time.Now()
	a.eventPromptSent(call.SessionID)
	// A new turn clears the previous turn's compaction signal: it only guards
	// the immediate re-queue, and a fresh prompt deserves a fresh attempt (the
	// user may have started a new task, or trimmed the oversized output).
	a.takeGuardSignal(call.SessionID)

	var shouldSummarize bool
	var summaryResumeQueued bool
	// max_output_tokens is INTERNAL only: it feeds the step log (and any
	// future budget math) but is never sent to the provider — the API decides
	// how much to generate. Sending it exposed a derived cap (up to 30% of a
	// 1M window) to APIs that reject values above their own ceiling.
	var maxOutputTokens *int64
	if call.MaxOutputTokens > 0 {
		maxOutputTokens = &call.MaxOutputTokens
	}
	if largeModel.Client != nil {
		var ss bool
		if call.Decision != nil {
			// 决策轮走独立旁路（internal/agent/decision_turn.go）：单次请求 +
			// 结果校验 + 一次定向重试，主循环与其抖动恢复体系完全不变。
			result, ss, err = a.runDecisionTurn(genCtx, call, largeModel, systemPrompt, promptPrefix, history, files, &currentAssistant, &currentSession)
		} else {
			result, ss, err = a.runMainLoopWithLLM(genCtx, call, largeModel, systemPrompt, promptPrefix, agentTools, history, files, maxOutputTokens, &currentAssistant, &currentSession)
		}
		shouldSummarize = ss
	}
	a.eventPromptResponded(call.SessionID, time.Since(startTime).Truncate(time.Second))

	if err != nil {
		isCancelErr := errors.Is(err, context.Canceled)
		if currentAssistant == nil {
			// Cancel-before-assistant-creation window: the run was
			// canceled after activeRequests.Set but before PrepareStep
			// created the assistant message. Without this, the turn
			// would return with no FinishReasonCanceled marker and no
			// user-visible record. The user message was already created
			// above, so persistCanceledTurn only writes the assistant
			// record.
			if isCancelErr {
				// A resumed run enters with userMsgCreated=false (Run skips
				// createUserMessage on re-queue, see above), but the original
				// user message from the first Run is already in history. Pass
				// that fact so persistCanceledTurn does not create a duplicate
				// (note-stripped) user message on cancel-during-resume.
				if persistErr := a.persistCanceledTurn(ctx, call, userMsgCreated || hasUserTextMessage(msgs)); persistErr != nil {
					return nil, persistErr
				}
			}
			return result, err
		}
		// Persist final state with a context detached from the run
		// context. The run context (ctx) is derived from the
		// workspace context, which workspace shutdown cancels before
		// agent goroutines finish; using ctx here would drop the
		// final assistant state. WithoutCancel keeps the values
		// (e.g. session ID) while ignoring cancellation, and a short
		// timeout bounds the cleanup writes.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cleanupCancel()
		// Ensure we finish thinking on error to close the reasoning state.
		currentAssistant.FinishThinking()
		toolCalls := currentAssistant.ToolCalls()
		// INFO: we use the cleanup context here because the genCtx has been cancelled.
		msgs, createErr := a.messages.List(cleanupCtx, currentAssistant.SessionID)
		if createErr != nil {
			return nil, createErr
		}
		for _, tc := range toolCalls {
			if !tc.Finished {
				tc.Finished = true
				tc.Input = "{}"
				currentAssistant.AddToolCall(tc)
				updateErr := a.messages.Update(cleanupCtx, *currentAssistant)
				if updateErr != nil {
					return nil, updateErr
				}
			}

			found := false
			for _, msg := range msgs {
				if msg.Role == message.Tool {
					for _, tr := range msg.ToolResults() {
						if tr.ToolCallID == tc.ID {
							found = true
							break
						}
					}
				}
				if found {
					break
				}
			}
			if found {
				continue
			}
			content := "There was an error while executing the tool"
			if isCancelErr {
				content = "Error: user cancelled assistant tool calling"
			}
			toolResult := message.ToolResult{
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    content,
				IsError:    true,
			}
			_, createErr = a.messages.Create(cleanupCtx, currentAssistant.SessionID, message.CreateMessageParams{
				Role: message.Tool,
				Parts: []message.ContentPart{
					toolResult,
				},
			})
			if createErr != nil {
				return nil, createErr
			}
		}
		var fantasyErr *fantasy.Error
		var providerErr *fantasy.ProviderError
		const defaultTitle = "Provider Error"
		if isCancelErr {
			currentAssistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
		} else if errors.As(err, &providerErr) {
			currentAssistant.AddFinish(message.FinishReasonError, providerErrorHeadline(providerErr, defaultTitle), providerErrorDetail(providerErr))
		} else if errors.As(err, &fantasyErr) {
			currentAssistant.AddFinish(message.FinishReasonError, cmp.Or(stringext.Capitalize(fantasyErr.Title), defaultTitle), fantasyErr.Message)
		} else {
			currentAssistant.AddFinish(message.FinishReasonError, defaultTitle, err.Error())
		}
		// Note: we use the cleanup context here because the genCtx has been
		// cancelled.
		updateErr := a.messages.Update(cleanupCtx, *currentAssistant)
		if updateErr != nil {
			return nil, updateErr
		}
		return nil, err
	}

	if shouldSummarize {
		a.activeRequests.Del(call.SessionID)
		summarizeErr := a.Summarize(genCtx, call.SessionID, call.ProviderOptions)
		summarizeSkipped := errors.Is(summarizeErr, errSummarizeSkipped)
		if summarizeErr != nil && !summarizeSkipped {
			return nil, summarizeErr
		}
		if summarizeSkipped {
			// A compaction already ran inside the cooldown: wait it out instead
			// of re-queueing into an immediate, certain skip. The re-queue below
			// then performs a real compaction and does not consume a resume
			// slot (nothing was attempted, so nothing stalled).
			if waitErr := a.waitSummarizeCooldown(genCtx, call.SessionID); waitErr != nil {
				return nil, waitErr
			}
		}
		// Summarize reloaded its own session copy and rewrote the
		// context/token counters to reflect the COMPRESSED context (e.g.
		// ContextTokens dropped from ~46k to ~13k), then saved that to the DB.
		// Run's in-memory currentSession still holds the stale, pre-compression
		// (oversized) value. Re-sync it from the DB now so the writes below
		// (SetContextTokens / UpdateTitleAndUsage) persist Summarize's corrected
		// numbers instead of clobbering them back to the old oversized value.
		// Without this, the next step re-seeded its guard anchor from the stale
		// number, the 70% pre-send guard re-fired immediately, Summarize ran
		// again, and the turn looped until maxSummarizeResumes killed it (the
		// "压缩完就断聊" symptom).
		if synced, sErr := a.sessions.Get(ctx, call.SessionID); sErr == nil {
			currentSession = synced
		}
		// If the agent wasn't done (it had pending tool calls) or the request
		// was never sent because the pre-send guard triggered summarization
		// before any assistant message was created, re-queue the call so
		// execution resumes after the history was compressed. Guard against a
		// nil currentAssistant: the pre-send guard path breaks out of the main
		// loop before the assistant message is ever created.
		if currentAssistant == nil || len(currentAssistant.ToolCalls()) > 0 {
			// What the loop learned when it tripped: did the compaction leave
			// the request under the guard, and did the run get real work done
			// before tripping again?
			sig := a.takeGuardSignal(call.SessionID)
			if !summarizeSkipped {
				call.summarizeResumes = nextSummarizeResume(sig, call.summarizeResumes)
			}
			switch {
			case sig.overGuard:
				// Another round would compress the same oversized tail again
				// and fail the same way: end the turn with the real reason
				// instead of looping or stopping silently.
				slog.Warn("Agent loop: ending turn, compaction cannot bring the context under the guard",
					"session", call.SessionID, "steps", sig.steps)
				return nil, fmt.Errorf(
					"context compaction could not bring this session under the context limit: the messages kept verbatim (the task goal, the newest tool output and the final turn) already exceed the budget. " +
						"Start a new session, or trim the oversized output before continuing")
			case call.summarizeResumes > maxSummarizeResumes:
				// Guard against the guard -> Summarize -> re-queue spin: the
				// guard keeps tripping after only a step or two, so compaction
				// is no longer buying usable work time. End the turn with an
				// explicit error — a silent stop here reads as "the agent
				// randomly died", which is worse than the diagnosis.
				slog.Warn("Agent loop: compaction no longer buys a work window; ending turn",
					"session", call.SessionID, "consecutive", call.summarizeResumes,
					"max", maxSummarizeResumes, "steps_before_trip", sig.steps)
				return nil, fmt.Errorf(
					"context compaction is no longer buying usable work time: the context limit was hit again after only %d step(s). "+
						"Reduce the size of a single tool output (or start a new session) and retry", sig.steps)
			default:
				existing, ok := a.messageQueue.Get(call.SessionID)
				if !ok {
					existing = []SessionAgentCall{}
				}
				// Prepend the resume note at most once. Re-nesting the whole
				// prompt on every re-queue made the user message grow without
				// bound and kept the auto-summarize guard firing forever.
				if !strings.Contains(call.Prompt, summarizeResumeNote) {
					call.Prompt = summarizeResumeNote + "\n\n" + call.Prompt
				}
				existing = append(existing, call)
				a.messageQueue.Set(call.SessionID, existing)
				summaryResumeQueued = true
			}
		}
	}

	// Persist cumulative token usage (PromptTokens/CompletionTokens) for
	// cost and stats, and the current request's context size for the TUI.
	// Note: the sidebar/header display uses ContextTokens (the most recent
	// request's input size), NOT the cumulative PromptTokens total.
	a.sessions.SetContextTokens(call.SessionID, currentSession.ContextTokens)
	if saveErr := a.sessions.UpdateTitleAndUsage(ctx, call.SessionID, currentSession.Title, currentSession.PromptTokens, currentSession.CompletionTokens, currentSession.Cost); saveErr != nil {
		slog.Error("Failed to save session usage after turn", "error", saveErr)
	}

	// Release active request before publishing the notification.
	// TUI handlers poll IsSessionBusy() and only re-evaluate when a
	// tea.Msg arrives, so the cleanup must precede the notify or
	// subscribers see stale busy state at the moment of receipt.
	a.activeRequests.Del(call.SessionID)
	cancel()

	// Send notification that agent has finished its turn (skip for
	// nested/non-interactive sessions).
	if !call.NonInteractive && a.notify != nil && !summaryResumeQueued {
		a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
			SessionID:    call.SessionID,
			SessionTitle: currentSession.Title,
			Type:         notify.TypeAgentFinished,
		})
	}

	// Hand off to the next queued prompt (if any) under dispatchMu so
	// the transition from this finished run to the queued run is atomic
	// against a concurrent Cancel. activeRequests for this session was
	// just deleted above, so without the lock there is a window in
	// which the session looks idle and a cancel becomes a no-op that
	// fails to stop the queued prompt. Holding the lock lets us observe
	// a pending cancel recorded against the session and drop the queue
	// instead of running it, and (for the recursion) hand a fresh
	// accept reservation to the dequeued call so acceptedRuns stays > 0
	// across the recursive Run's own dispatch handoff — keeping the
	// session observable to Cancel for the entire transition and
	// closing the dequeue -> re-register window.
	mu := a.sessionMu(call.SessionID)
	mu.Lock()
	queuedMessages, _ := a.messageQueue.Get(call.SessionID)
	if mark, ok := a.cancelMark.Get(call.SessionID); ok && mark > 0 && len(queuedMessages) > 0 {
		// A cancel was recorded for this session (e.g. it arrived while
		// this run was active and follow-ups had been queued). Drop the
		// queued prompts it covers (accept sequence at or below the
		// mark, or untracked); keep any queued after the cancel (higher
		// sequence) so they still run.
		var kept []SessionAgentCall
		var canceledRunIDDrops []SessionAgentCall
		for _, q := range queuedMessages {
			if q.acceptSeq == 0 || q.acceptSeq <= mark {
				if q.RunID != "" {
					canceledRunIDDrops = append(canceledRunIDDrops, q)
				}
				continue
			}
			kept = append(kept, q)
		}
		queuedMessages = kept
		a.messageQueue.Set(call.SessionID, kept)
		// A dropped prompt carrying a RunID must still publish its
		// terminal cancelled RunComplete so a caller waiting on that
		// RunID does not hang.
		a.publishCanceledQueueDrops(canceledRunIDDrops)
	}
	if len(queuedMessages) == 0 {
		// No queued work. Clear the cancel mark only when no accepted
		// run remains in flight that it might still cover; otherwise a
		// sibling prompt (sequence at or below the mark) waiting to
		// enter Run would lose its cancellation. When accepted runs are
		// gone, this also clears a stale mark so it can't catch a
		// future run.
		a.messageQueue.Del(call.SessionID)
		a.acceptedMu.Lock()
		inFlight, _ := a.acceptedRuns.Get(call.SessionID)
		a.acceptedMu.Unlock()
		if inFlight == 0 {
			a.cancelMark.Del(call.SessionID)
		}
		mu.Unlock()
		return result, err
	}
	// There are queued messages, restart the loop. Suppress the outer
	// defer's emit: it would otherwise observe the recursive Run's retErr
	// (named-return clobbering through the return below) against this
	// turn's MessageID/Text and publish a mixed, racing event.
	skipRunComplete = true
	// Decide whether this turn still owes its own terminal RunComplete.
	// Each submitted prompt with a RunID has its own lifecycle, so a turn
	// that is finished and handing off to a *different* queued prompt must
	// publish its own RunComplete here — leaving it to the recursive turn
	// (which carries a different RunID) would hang a caller waiting on
	// this turn's RunID. The exception is the summarize-continuation path,
	// which re-queues this same call (same RunID) to resume after a
	// summary; in that case the eventual terminal turn for this RunID
	// publishes, so publishing now would double-emit.
	outerOwesRunComplete := call.RunID != ""
	if outerOwesRunComplete {
		for _, q := range queuedMessages {
			if q.RunID == call.RunID {
				outerOwesRunComplete = false
				break
			}
		}
	}
	firstQueuedMessage := queuedMessages[0]
	a.messageQueue.Set(call.SessionID, queuedMessages[1:])
	// Reserve a fresh accept for the dequeued prompt before dropping the
	// lock so acceptedRuns > 0 across the handoff into the recursive
	// Run. This closes the window between this dequeue and the recursive
	// Run registering its activeRequests entry: a cancel arriving in
	// that window now records a pending cancel (acceptedRuns > 0) that
	// the recursive Run's accepted path observes as cancel-on-entry.
	firstQueuedMessage.Accepted = a.BeginAccepted(call.SessionID)
	mu.Unlock()
	if outerOwesRunComplete {
		turnFinalizer.EndTurn("completed", "normal", turnEndAttrs(call.Trace))
		complete := notify.RunComplete{SessionID: call.SessionID, RunID: call.RunID}
		if currentAssistant != nil {
			complete.MessageID = currentAssistant.ID
			complete.Text = currentAssistant.Content().String()
		}
		if ctx.Err() != nil {
			complete.Cancelled = true
		} else {
			// Mirror the main-path terminal event: a normally-finished outer
			// turn that hands off to a queued prompt must report its leftover
			// todos too, otherwise the desktop silently skips the warning for
			// every queued turn.
			complete.IncompleteTodos = session.CountIncompleteTodos(currentSession.Todos)
		}
		a.publishRunComplete(ctx, call, complete)
	}
	return a.Run(ctx, firstQueuedMessage)
}

func (a *sessionAgent) Summarize(ctx context.Context, sessionID string, opts fantasy.ProviderOptions) error {
	if a.IsSessionBusy(sessionID) {
		return ErrSessionBusy
	}

	// Copy mutable fields under lock to avoid races with SetModel.
	largeModel := a.model.Get()

	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("failed to get session: %w", err)
	}

	// Rate limit: a compaction that just ran leaves the context far under the
	// guard, yet a fast tool loop can race past the guard again within seconds
	// (each step appends a tool result BEFORE the next guard check). Those
	// follow-up compactions re-abstract history that was just distilled, stall
	// the running tool loop for the length of an LLM call each time, and make
	// the KEPT tail grow rather than shrink. One compaction per cooldown is
	// enough for the fresh guard to see the reduced context.
	a.lastSummarizeMu.Lock()
	last := a.lastSummarizeAt[sessionID]
	a.lastSummarizeMu.Unlock()
	if !last.IsZero() {
		if since := time.Since(last); since < summarizeCooldown {
			slog.Info("Agent: summarize skipped, a compaction just ran for this session",
				"session", sessionID, "since", since.String(), "cooldown", summarizeCooldown.String(),
				"remaining", (summarizeCooldown - since).String())
			admlog.Emit(slog.LevelInfo, "context.compact", "context.compact.skip", "Context compaction skipped", map[string]any{"reason": "summarize_cooldown", "remaining_ms": (summarizeCooldown - since).Milliseconds(), "session": sessionID}, admlog.TraceFromContext(ctx).With("session", sessionID))
			return errSummarizeSkipped
		}
	}
	// Stamp before any work: the cooldown must also cover the failure paths so
	// a repeating failure cannot spin the loop.
	a.lastSummarizeMu.Lock()
	if a.lastSummarizeAt == nil {
		a.lastSummarizeAt = make(map[string]time.Time)
	}
	a.lastSummarizeAt[sessionID] = time.Now()
	a.lastSummarizeMu.Unlock()

	msgs, indexByID, err := a.getSessionMessagesWithIndex(ctx, currentSession)
	if err != nil {
		return err
	}
	if len(msgs) == 0 {
		// Nothing to summarize.
		return nil
	}
	beforeTokens := currentSession.ContextTokens
	admlog.Emit(slog.LevelInfo, "context.compact", "context.compact.start", "Context compaction started", map[string]any{"reason": "context_guard", "context_tokens": beforeTokens, "limit": a.sizingContext(largeModel), "cooldown_remaining_ms": 0, "session": sessionID}, admlog.TraceFromContext(ctx).With("session", sessionID))

	// --- Layered summarization -------------------------------------------------
	// The most recent turn (the "last returned context") is kept VERBATIM and
	// never compressed. Older history is compressed in tiers: the nearer half
	// at a lighter ratio, the oldest half at a heavier ratio, so detail fades
	// gracefully with age instead of being flattened into a single blob.

	// --- Decide what to KEEP VERBATIM vs. COMPRESS --------------------------
	//
	// The "last returned context" (the most recent messages) is never
	// compressed: we keep it as a trailing window of the newest messages. We
	// also always keep the very first user message (the original task goal) so
	// the goal is never lost to compression. Everything between the goal and
	// the recent tail is compressed in tiers.
	//
	// Earlier this keyed "keep" off the *last user message*. That is wrong for
	// tigerAgent's typical workflow — one task prompt followed by many tool-call
	// rounds. There is only a single user message (at index 0), so "from the
	// last user message onward" equalled the ENTIRE session, leaving nothing to
	// compress and silently turning summarization into a no-op (the context
	// then only ever grew, and the guard re-fired every turn).
	firstUserIdx := 0
	for i, m := range msgs {
		if m.Role == message.User {
			firstUserIdx = i
			break
		}
	}
	recentCount, tailBudgetLimited := deriveKeepRecentCount(msgs, firstUserIdx,
		a.sizingContext(largeModel), a.fixedRequestOverhead())
	if tailBudgetLimited {
		// The count heuristic wanted to keep more messages than the token
		// budget allows: the conversation carries one oversized message (a
		// truncated dump, an interrupted tool result). Compressing MORE of the
		// history is the only way the next request can fit, so this is a
		// feature, not a downgrade — but it is worth a log line, because the
		// cure is upstream (bound the size of a single message).
		slog.Warn("Agent: kept tail truncated to the token budget; recent history carries an oversized message",
			"session", sessionID,
			"keep_by_count", deriveKeepRecent(a.sizingContext(largeModel), a.fixedRequestOverhead()),
			"keep_by_budget", recentCount,
			"budget_tokens", recentTailBudget(a.sizingContext(largeModel), a.fixedRequestOverhead()))
	}
	startCompress := firstUserIdx + 1
	endCompress := alignTailBoundary(msgs, startCompress, len(msgs)-recentCount)
	if byCount := len(msgs) - recentCount; endCompress != byCount {
		slog.Debug("Agent: kept tail moved back to a user-turn boundary",
			"session", sessionID, "from", byCount, "to", endCompress)
	}
	oldMsgs := msgs[startCompress:endCompress]
	if len(oldMsgs) == 0 {
		// Only the task goal plus a small recent tail remain; nothing older to
		// compress. Bail so we never fold the just-returned context into a
		// summary.
		slog.Info("Agent: summarize skipped, nothing older to compress",
			"session", sessionID, "messages", len(msgs))
		return nil
	}

	// Rail 0 + Rail 3: run the Salience Gate before compressing oldMsgs.
	// Protected anchors (constraints/goals/decisions/facts) are promoted into
	// the never-compress store; the full text is archived into the retrieval
	// index so compressed-away detail stays recallable. The anchor budget
	// scales with the model's window and is passed per call (the shared
	// Manager field would race across concurrently summarizing sessions);
	// overflow is downgraded into Rail 3 and durable anchors are synced to
	// the cross-session project memory.
	// #N numbering: rewrite any archived entry that still carries a
	// slice-local turn before this compaction adds more (once per session per
	// process). Without it, a summary reference from before the upgrade could
	// resolve to the wrong entry.
	a.ctxMgr.BackfillTurns(sessionID, indexByID)
	// Window sizing advice: when the fixed per-request cost leaves too little
	// room to work in, compaction becomes the dominant activity (the local-model
	// runs compacted every ~4 steps, 15-70s each). Say so with the numbers, so
	// "it keeps pausing to compress" has a visible cause.
	if usable, short := contextWindowShortfall(a.sizingContext(largeModel), a.fixedRequestOverhead()); short {
		slog.Warn("Agent: context window leaves a small work window; compaction will run often",
			"session", sessionID,
			"context_window", a.sizingContext(largeModel),
			"recommended_min", recommendedContextWindow,
			"work_window_tokens", usable,
			"fixed_overhead", a.fixedRequestOverhead(),
			"advice", "raise the model context window, or trim the tool catalogue / system prompt")
	}
	// The Read category is opt-in: the callback is only wired when the user
	// enabled it, so a nil callback keeps reads out of the block.
	if a.listReadFiles != nil {
		if reads, rfErr := a.listReadFiles(ctx, sessionID); rfErr != nil {
			// Best-effort: a missing Read category must not fail the
			// compaction, but it must not vanish without a trace either.
			slog.Warn("Agent: failed to list read files for the fact block",
				"session", sessionID, "error", rfErr)
		} else {
			a.ctxMgr.MergeReadFiles(sessionID, reads)
		}
	}
	// Facts from the WHOLE working context, not just the range being compressed:
	// an edit/commit in the kept tail (or in a message the clamp below drops)
	// must still reach [Session Facts]. Idempotent, so re-scanning is free.
	a.ctxMgr.MergeFacts(sessionID, msgs)
	compact := a.ctxMgr.CompactWithBudget(sessionID, oldMsgs,
		deriveAnchorTokenBudget(int64(largeModel.ModelInfo.ContextWindow)), indexByID)

	// Prior summary messages are already once-compressed distillate. Feeding
	// them through the LLM tiers again re-abstracts them on every cycle, so
	// early information decays compounding round after round
	// (summary-of-summary loss). Separate them out: their text is carried
	// into the new summary VERBATIM (bounded below), while only regular
	// history goes through abstractive compression. Compact above already
	// re-parsed their anchor block and archived their text into Rail 3, and
	// the MarkCompressed loop below still retires them from the working
	// context.
	var prevSummaries, compressibles []message.Message
	for _, m := range oldMsgs {
		if m.IsSummaryMessage {
			prevSummaries = append(prevSummaries, m)
		} else {
			compressibles = append(compressibles, m)
		}
	}

	// Verbatim tail = original task goal + trailing recent window.
	recentMsgs := make([]message.Message, 0, recentCount+1)
	recentMsgs = append(recentMsgs, msgs[firstUserIdx])
	recentMsgs = append(recentMsgs, msgs[endCompress:]...)

	// Token budget of the history that will actually be compressed, and of the
	// verbatim tail (used for logging and the counter recompute).
	var oldHistoryTokens int64
	for _, m := range oldMsgs {
		oldHistoryTokens += messageTokenCount(m)
	}
	var recentTokens int64
	for _, m := range recentMsgs {
		recentTokens += messageTokenCount(m)
	}

	genCtx, cancel := context.WithCancel(ctx)
	a.activeRequests.Set(sessionID, cancel)
	// 本函数末尾可能把排队消息交给后台 goroutine 执行（a.Run 会为同一 session
	// 注册它自己的取消函数）；此时那条无条件 Del 会误删 Run 刚注册的条目，造成
	// Cancel/IsBusy 失效。用 handedOff 标记把清理限定在未交接的提前返回路径，
	// 交接路径的条目已在交接前显式 Del（Run 因此看不到 busy）。
	var handedOff bool
	defer func() {
		if !handedOff {
			a.activeRequests.Del(sessionID)
		}
	}()
	defer cancel()
	defer func() {
		if flushErr := a.messages.FlushAll(ctx); flushErr != nil {
			slog.Error("Failed to flush pending message updates after summarize", "error", flushErr)
		}
	}()

	client := largeModel.Client
	if client == nil {
		return fmt.Errorf("llm: model client is nil; cannot summarize")
	}
	summaryMessage, err := a.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:             message.Assistant,
		Model:            largeModel.ModelCfg.Model,
		Provider:         largeModel.ModelCfg.Provider,
		IsSummaryMessage: true,
	})
	if err != nil {
		return err
	}

	// Split the compressible history into a light (recent-old) tier and a heavy
	// (ancient) tier. With a single small history we take one light pass.
	ancientMsgs, midMsgs := splitCompressibleTiers(compressibles)

	tierRecentRatio := tierRatioRecent
	tierOldRatio := tierRatioOld
	summaryMax := deriveSummaryMaxTokens(a.sizingContext(largeModel))

	// Cap the carried-forward distillate so the summary itself cannot push the
	// next request over the guard. The summary competes for the SAME budget
	// as the verbatim tail (see recentTailBudget), so its allowance is bounded
	// by the summary cap (summaryMax) unless the window is too small for that
	// to leave room for the tail — then the tail's floor (minRecentTail
	// messages) wins, because a summary is worthless without the turn in
	// progress it is supposed to continue.
	carryBudget := int64(summaryMax)
	if tb := recentTailBudget(a.sizingContext(largeModel), a.fixedRequestOverhead()); carryBudget > tb {
		carryBudget = tb
	}
	if carryBudget < int64(summaryMax)/2 {
		carryBudget = int64(summaryMax) / 2
	}

	// Carry prior summaries forward verbatim (oldest first), bounded so the
	// chain cannot grow without bound across many summarize cycles. On
	// overflow the OLDEST content is trimmed first: it has been through the
	// most compressions already and stays recallable via the Rail 3 archive.
	if carried := carryForwardSummaries(prevSummaries, carryBudget); carried != "" {
		summaryMessage.AppendContent(carried)
		if len(compressibles) > 0 {
			summaryMessage.AppendContent("\n\n---\n\n")
		}
		if uErr := a.messages.Update(genCtx, summaryMessage); uErr != nil {
			return uErr
		}
	}

	var totalUsage fantasy.Usage
	basePrompt := buildSummaryPrompt(currentSession.Todos)
	if len(ancientMsgs) > 0 {
		ancientInstruction := basePrompt + "\n\nThis is the OLDEST conversation history. Compress aggressively: keep only what the six sections ask for — exact paths and commands, verbatim error text, files changed, dead ends, and the next step. Drop scaffolding and redundant detail."
		if sErr := a.summarizeInto(genCtx, &summaryMessage, ancientMsgs, tierOldRatio, summaryMax, ancientInstruction, &totalUsage); sErr != nil {
			if errors.Is(sErr, context.Canceled) {
				deleteErr := a.messages.Delete(ctx, summaryMessage.ID)
				return deleteErr
			}
			summaryMessage.AddFinish(message.FinishReasonError, "Summarization Error", sErr.Error())
			_ = a.messages.Update(ctx, summaryMessage)
			return sErr
		}
		// Visual separator between tiers in the stored summary text.
		if len(midMsgs) > 0 {
			summaryMessage.AppendContent("\n\n---\n\n")
			_ = a.messages.Update(genCtx, summaryMessage)
		}
	}
	if len(midMsgs) > 0 {
		midInstruction := basePrompt + "\n\nThis is the MORE RECENT history, just before the current turn. Compress lightly: preserve specifics the agent needs to continue — exact file paths, commands, error text, identifiers, pending steps, and the last action it was performing."
		if sErr := a.summarizeInto(genCtx, &summaryMessage, midMsgs, tierRecentRatio, summaryMax, midInstruction, &totalUsage); sErr != nil {
			if errors.Is(sErr, context.Canceled) {
				deleteErr := a.messages.Delete(ctx, summaryMessage.ID)
				return deleteErr
			}
			summaryMessage.AddFinish(message.FinishReasonError, "Summarization Error", sErr.Error())
			_ = a.messages.Update(ctx, summaryMessage)
			return sErr
		}
	}

	// Fold the digest: every compaction carries the previous digest forward and
	// appends two freshly distilled tiers, so restated decisions and file lists
	// accumulate round after round (one local-model session grew 1.4k → 4.9k
	// chars in 17 minutes) and eat the budget that should belong to new facts.
	// Dropping repeated lines is the cheap, LLM-free half of that fix; the
	// token cap in carryForwardSummaries is the other half.
	if merged, dropped := dedupeSummaryDigest(summaryMessage.Content().Text); dropped > 0 {
		setMessageText(&summaryMessage, merged)
		if err = a.messages.Update(genCtx, summaryMessage); err != nil {
			return err
		}
		slog.Debug("Agent: summary digest deduplicated",
			"session", sessionID, "dropped_lines", dropped, "digest_chars", len(merged))
	}

	summaryMessage.AddFinish(message.FinishReasonEndTurn, "", "")
	if err = a.messages.Update(genCtx, summaryMessage); err != nil {
		return err
	}

	// Rail 0 + deterministic facts: pin both blocks at the front of the summary
	// so they survive deletion of the original history and persist across
	// resumes. Anchors lead (constraints and decisions outrank the record),
	// the fact block follows.
	if compact.Anchors != "" || compact.Facts != "" {
		summaryMessage.PrependContent(pinnedSummaryPrefix(compact.Anchors, compact.Facts))
		if err = a.messages.Update(genCtx, summaryMessage); err != nil {
			return err
		}
	}

	usage := fantasy.Usage{
		InputTokens:  totalUsage.InputTokens,
		OutputTokens: totalUsage.OutputTokens,
		TotalTokens:  totalUsage.TotalTokens,
	}
	a.updateSessionUsage(largeModel, &currentSession, usage, nil, false)
	currentSession.SummaryMessageID = summaryMessage.ID
	currentSession.EstimatedUsage = usageIsZero(usage)

	// Mark the now-compressed history instead of deleting it, so the full
	// transcript survives in tigerAgent.db and the UI can still render it. The
	// summary message leads and the verbatim recent tail survives after it;
	// getSessionMessages excludes compressed messages from the working
	// context. Marking (not deleting) also keeps message_count and stats
	// accurate. oldMsgs also includes any previously-created summary that this
	// round supersedes, so it is dropped from the working context too.
	for _, m := range oldMsgs {
		if mErr := a.messages.MarkCompressed(ctx, m.ID); mErr != nil {
			slog.Error("Failed to mark compressed history message", "id", m.ID, "error", mErr)
		}
	}

	// Recompute the token counters so the auto-summarize trigger reflects the
	// *next* main-loop request size after history was replaced by this summary
	// plus the verbatim recent tail. Overhead approximates the fixed system
	// prompt + tool schemas every request carries.
	postMsgs, postErr := a.getSessionMessages(ctx, currentSession)
	if postErr == nil {
		var postHistoryTokens int64
		for _, m := range postMsgs {
			postHistoryTokens += messageTokenCount(m)
		}
		// Outlier pass: when a single surviving message is large enough to
		// keep the request over the compaction target, truncate that message
		// deterministically (its original goes to Rail 3) instead of running
		// another full summarization that cannot help — the summary replaces
		// the OLD history, while the oversized message stays in the tail.
		postMsgs, postHistoryTokens = a.truncateOversizedKeptMessages(ctx, sessionID, postMsgs, postHistoryTokens,
			a.sizingContext(largeModel), a.fixedRequestOverhead())
		// Proactive clamp: guarantee the compressed context fits under the
		// pre-send guard threshold after reserving the fixed per-request
		// overhead (tool schemas + system prompt). Only the oldest
		// dispensable recent steps are dropped, so the summary, task goal, and
		// final turn survive.
		postMsgs, postHistoryTokens = a.clampContextUnderLimit(ctx, postMsgs, postHistoryTokens, sessionID, a.sizingContext(largeModel), a.fixedRequestOverhead())
		// Post-compression request estimate: the conversation history that
		// survives compression plus the fixed system prompt + prompt prefix +
		// full tool-catalogue schemas every main-loop request carries. This
		// must NOT be derived from the summarize call's own input tokens: the
		// layered summarize re-ingests the whole context (system prompt + tool
		// schemas + recent tail) across every tier, so its input can be far
		// larger than the next main-loop request. Using it here kept
		// currentSession.PromptTokens above the auto-summarize guard threshold
		// after every compression, so the guard re-fired on the next step,
		// summarize ran again, used grew further, and the turn looped until
		// maxSummarizeResumes killed it (see agent_loop_llm.go guard + Run).
		// The tool schemas are now included so the anchor matches the guard's
		// committedTokens and the next step is measured honestly.
		schemaTok := toolSchemaTokens(buildLLMTools(a.tools.Copy()))
		currentSession.PromptTokens = a.estimatePostSummarizePromptTokens(sessionID, postHistoryTokens, schemaTok)
		currentSession.CompletionTokens = summaryCompletionTokens(usage, summaryMessage)
		// The compressed history is now the live context; reflect it in the
		// current-context signal the TUI displays.
		currentSession.ContextTokens = a.estimatePostSummarizePromptTokens(sessionID, postHistoryTokens, schemaTok)
		// Closure check: the whole point of a compaction is that the NEXT
		// request fits under the guard. When it still does not — the kept tail
		// alone is oversized, or the newest message is a single huge dump —
		// the re-queued turn ends immediately with this condition instead of
		// looping through another compaction that cannot help, and the user
		// gets the real reason rather than a turn that silently stops
		// (the "跑着跑着突然停了" symptom).
		cw := a.sizingContext(largeModel)
		if nextRequestTokens := currentSession.ContextTokens; nextRequestTokens > committedGuardLimit(cw) {
			a.markCompactionOverGuard(sessionID)
			slog.Error("Agent: compaction could not bring the context under the guard; the turn will end with this error",
				"session", sessionID,
				"next_request_tokens", nextRequestTokens,
				"limit", committedGuardLimit(cw),
				"target", compactionTargetBudget(cw, a.fixedRequestOverhead()),
				"recent_kept", len(recentMsgs),
				"recent_tokens", recentTokens,
				"old_compressed", len(oldMsgs))
		}
		slog.Info("Agent: layered summarize complete",
			"session", sessionID,
			"recent_kept", len(recentMsgs),
			"old_compressed", len(oldMsgs),
			"prev_summaries_carried", len(prevSummaries),
			"ancient_tier", len(ancientMsgs),
			"mid_tier", len(midMsgs),
			"recent_tokens", recentTokens,
			"post_history_tokens", postHistoryTokens,
			"schema_tokens", schemaTok,
			"fixed_overhead", a.fixedRequestOverhead(),
			"summary_chars", len(summaryMessage.Content().Text),
			"anchors_chars", len(compact.Anchors),
			"facts_chars", len(compact.Facts),
			"carry_budget", carryBudget,
			"tail_budget", recentTailBudget(a.sizingContext(largeModel), a.fixedRequestOverhead()),
			"tail_budget_limited", tailBudgetLimited,
			"guard_limit", committedGuardLimit(a.sizingContext(largeModel)),
			"estimate_scale", a.estimateScaleFor(sessionID),
			"context_tokens", currentSession.ContextTokens)
	} else {
		// Conservative fallback if we cannot recompute: keep the old behaviour
		// rather than guessing.
		slog.Error("Failed to recompute post-summary token counters", "error", postErr)
		currentSession.CompletionTokens = summaryCompletionTokens(usage, summaryMessage)
		currentSession.PromptTokens = 0
		// The history was still compressed above, but we have no post-summary
		// token count to anchor the next step's guard. Leave ContextTokens at 0
		// (not the stale pre-compression value) so the next run's anchor seed is
		// empty and the guard does a full fresh recompute instead of re-firing
		// off the oversized number and looping until maxSummarizeResumes.
		currentSession.ContextTokens = 0
	}
	_, err = a.sessions.Save(genCtx, currentSession)
	if err != nil {
		return err
	}

	// Release the active request before processing queued messages so that
	// Run() does not see the session as busy.
	a.activeRequests.Del(sessionID)
	cancel()

	// Process any messages that were queued while summarizing.
	queuedMessages, ok := a.messageQueue.Get(sessionID)
	admlog.Emit(slog.LevelInfo, "context.compact", "context.compact.end", "Context compaction finished", map[string]any{"tokens_before": beforeTokens, "tokens_after": currentSession.ContextTokens, "tiers": 2, "recent_kept": len(recentMsgs), "old_compressed": len(oldMsgs), "summary_chars": len(summaryMessage.Content().String()), "anchors_chars": 0, "facts_chars": 0, "estimate_scale": 1}, admlog.TraceFromContext(ctx).With("session", sessionID))
	if !ok || len(queuedMessages) == 0 {
		return nil
	}
	firstQueuedMessage := queuedMessages[0]
	a.messageQueue.Set(sessionID, queuedMessages[1:])
	// 交接标志必须先于 spawn 置位：本函数的清理 defer 由此跳过 Del，避免在
	// 后台 Run 注册取消函数之后把它误删（本函数的条目已在上方显式 Del）。
	handedOff = true
	// Run the dequeued turn detached from this summarize request. Compaction
	// is already complete and saved at this point; the request must not stay
	// open — nor own the turn's lifetime — just because a message was queued
	// behind it. With the request context, a client disconnect, a proxy
	// timeout, or a Cancel of the follow-up turn would tear down the
	// summarize request as well, surfacing a bogus "summarize failed:
	// context canceled" although compaction had succeeded. The detached turn
	// still registers its own active request, so Cancel(sessionID) and
	// CancelAll() keep working, and its RunComplete reaches subscribers
	// through the usual broker.
	detachedCtx := context.WithoutCancel(ctx)
	go func() {
		// 与 HTTP handler 路径的 recover 中间件（server.recoverHandler）对齐：
		// 旧实现里这条排队轮次跑在 handler goroutine 内、受中间件保护；脱离请求
		// 后必须自带兜底，否则一次 panic 会带走整个 server 进程。Run 自身的 defer
		// 在展开时仍已按序执行（消息落盘 / 终态事件发布），这里只记录堆栈。
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("Agent: queued turn after summarize panicked",
					"session", sessionID, "panic", rec, "stack", string(debug.Stack()))
			}
		}()
		if _, qErr := a.Run(detachedCtx, firstQueuedMessage); qErr != nil && !errors.Is(qErr, context.Canceled) {
			slog.Warn("Agent: queued turn after summarize failed", "session", sessionID, "error", qErr)
		}
	}()
	return nil
}

// outlierMessageTokens is the size above which one surviving message is treated
// as the reason the context is still over budget. It sits well above the
// tool-result cap (2x) and never below a quarter of the compaction target, so
// only genuinely oversized dumps are rewritten in place.
func outlierMessageTokens(cw, fixedOverhead int64) int64 {
	threshold := compactionTargetBudget(cw, fixedOverhead) / 4
	if floor := int64(deriveToolResultMaxTokens(cw)) * 2; threshold < floor {
		threshold = floor
	}
	return threshold
}

// truncateOversizedKeptMessages rewrites any single surviving message that is
// too large to leave a work window, instead of letting the clamp drop whole
// messages (which loses them silently) or the closure check end the turn with
// "compaction could not bring the context under the guard".
//
// The original text is archived into Rail 3 first (queryable, not #N-addressed),
// so truncation only shortens the LIVE copy: the agent can recall the archived
// excerpt (capped at maxArchiveEntryTokens; anything longer stays in the session
// transcript) instead of re-running the tool. It runs only when the
// post-compaction context is still above the target — a normal compaction needs
// none of this.
func (a *sessionAgent) truncateOversizedKeptMessages(ctx context.Context, sessionID string, msgs []message.Message, tokens, cw, fixedOverhead int64) ([]message.Message, int64) {
	if cw <= 0 || len(msgs) == 0 || tokens <= compactionTargetBudget(cw, fixedOverhead) {
		return msgs, tokens
	}
	threshold := outlierMessageTokens(cw, fixedOverhead)
	textCap := int64(deriveToolResultMaxTokens(cw))
	for i := range msgs {
		m := &msgs[i]
		// Never rewrite the summary (it is the distilled context), the user's
		// own request, or the task goal.
		if i == 0 || m.Role == message.User || m.IsSummaryMessage {
			continue
		}
		before := messageTokenCount(*m)
		if before <= threshold {
			continue
		}
		original := railctx.ArchiveText(*m)
		changed := false
		for pi, part := range m.Parts {
			switch p := part.(type) {
			case message.TextContent:
				if next := clipMiddleToTokens(p.Text, textCap); next != p.Text {
					m.Parts[pi] = message.TextContent{Text: next}
					changed = true
				}
			case message.ReasoningContent:
				if approxTokenCount(p.Thinking) > textCap {
					p.Thinking = truncateToTokens(p.Thinking, textCap) +
						"\n… [reasoning truncated to fit the context window] …"
					m.Parts[pi] = p
					changed = true
				}
			case message.ToolResult:
				if next := truncateToolOutputDeterministically(p.Content, cw); next != p.Content {
					p.Content = next
					m.Parts[pi] = p
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		if a.ctxMgr != nil {
			a.ctxMgr.ArchiveOriginal(sessionID, m.ID, original)
		}
		if err := a.messages.Update(ctx, *m); err != nil {
			slog.Warn("Agent: failed to persist the truncated oversized message",
				"session", sessionID, "id", m.ID, "error", err)
		}
		after := messageTokenCount(*m)
		tokens -= before - after
		slog.Warn("Agent: truncated an oversized message kept verbatim instead of re-compacting",
			"session", sessionID, "message", m.ID, "role", m.Role,
			"before_tokens", before, "after_tokens", after,
			"threshold", threshold, "target", compactionTargetBudget(cw, fixedOverhead))
		if tokens <= compactionTargetBudget(cw, fixedOverhead) {
			break
		}
	}
	return msgs, tokens
}

// clampContextUnderLimit guarantees the post-summarize history can never exceed
// the pre-send guard threshold (contextLimit). The layered summarize keeps a
// verbatim "recent" tail that, on its own, can still be oversized when the
// model floods it with orphaned/interrupted calls. If it is, the OLDEST
// droppable messages are removed until it fits. The summary (index 0), every
// user message (the original task goal and any follow-up), and the final turn
// are never dropped, so core memory survives. The pre-send 70% guard remains
// the hard guarantee; this clamp is the cheap proactive backstop.
//
// The target is the guard threshold MINUS the fixed per-request overhead
// (tool schemas + system prompt + prefix, passed as fixedOverhead). The older
// version targeted contextLimit/2 regardless of that overhead, which is wildly
// too generous when a large tool catalogue already consumes most of the window:
// the post-clamp history could still push committedTokens (which DOES count
// schemas) back over the guard, re-firing summarize on the very next step.
// Subtracting the real overhead makes the clamp land the next request safely
// under the limit. A small margin absorbing approxTokenCount under-count is
// reserved. When there is no fixed overhead the original half-threshold is used
// as a sane floor.
func (a *sessionAgent) clampContextUnderLimit(ctx context.Context, msgs []message.Message, tokens int64, sessionID string, cw, fixedOverhead int64) ([]message.Message, int64) {
	if cw <= 0 {
		return msgs, tokens
	}
	// Land on the compaction TARGET, not the raw guard: the difference is the
	// work window before the pre-send guard trips again. Landing right at the
	// guard made the local-model runs compact every ~4 steps, and every
	// compaction costs two LLM calls (15-70s locally).
	limit := compactionTargetBudget(cw, fixedOverhead)
	margin := fixedOverhead / 20
	if margin < 1024 {
		margin = 1024
	}
	limit -= margin
	if limit <= 0 {
		// No usable budget after fixed overhead: fall back to a conservative
		// fraction of the window so at least the summary + goal + final turn
		// survive rather than everything being dropped.
		limit = contextLimit(cw) / 4
	}
	if tokens < limit {
		return msgs, tokens
	}
	for tokens >= limit {
		// Oldest droppable message: not index 0 (summary), not a user
		// message, not the final turn.
		dropIdx := -1
		for i := 1; i < len(msgs)-1; i++ {
			if msgs[i].Role == message.User {
				continue
			}
			dropIdx = i
			break
		}
		if dropIdx == -1 {
			slog.Warn("Agent: context above clamp threshold with no droppable messages; relying on pre-send guard",
				"session", sessionID, "tokens", tokens, "limit", limit)
			break
		}
		dropped := msgs[dropIdx]
		// Archive before dropping: the clamp bypasses CompactWithBudget, so
		// without this the message would disappear from the working context
		// with no Rail 3 copy and could never be recalled.
		if a.ctxMgr != nil {
			a.ctxMgr.ArchiveOriginal(sessionID, dropped.ID, railctx.ArchiveText(dropped))
		}
		if mErr := a.messages.MarkCompressed(ctx, dropped.ID); mErr != nil {
			slog.Error("Agent: failed to mark clamped message", "id", dropped.ID, "error", mErr)
			break
		}
		msgs = append(msgs[:dropIdx], msgs[dropIdx+1:]...)
		tokens -= messageTokenCount(dropped)
	}
	return msgs, tokens
}

// summarizeInto compresses a subset of history into summaryMessage via a single
// LLM streaming call, capped at ratio*subsetTokens (with a summaryMax ceiling
// and a 512-token floor). Usage is accumulated into totalUsage so multiple
// tiers can share one running total.
func (a *sessionAgent) summarizeInto(
	ctx context.Context,
	summaryMessage *message.Message,
	subset []message.Message,
	ratio float64,
	maxTokens int,
	userPrompt string,
	totalUsage *fantasy.Usage,
) error {
	if summaryMessage == nil {
		return fmt.Errorf("llm: nil summary message")
	}
	largeModel := a.model.Get()
	client := largeModel.Client
	if client == nil {
		return fmt.Errorf("llm: model client is nil; cannot summarize")
	}
	systemPromptPrefix := a.systemPromptPrefix.Get()

	aiMsgs, _ := a.preparePromptForSummary(ctx, subset)
	// Tool-result images are skipped when summarizing: the summary only needs
	// the textual record, and hoisting base64 images would burn the budget.
	llmMsgs := fantasyMessagesToLLM(aiMsgs, false)
	stepMessages := make([]llm.Message, 0, len(llmMsgs)+2)
	// Fold the prompt prefix into the summary prompt so the request carries
	// exactly one system message. llama.cpp-served models (e.g. CoPaw-Flash)
	// reject a second system block with "System message must be at the
	// beginning."
	systemText := string(summaryPrompt)
	if systemPromptPrefix != "" {
		systemText = systemPromptPrefix + "\n\n" + systemText
	}
	stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: systemText})
	stepMessages = append(stepMessages, llmMsgs...)

	// Token budget of this tier. The length hint derives from it so a large
	// window can use the room it actually affords instead of a fixed cap sized
	// for small windows.
	var subsetTokens int64
	for _, m := range subset {
		subsetTokens += messageTokenCount(m)
	}
	summaryTarget := int64(float64(subsetTokens) * ratio)
	if summaryTarget > int64(maxTokens) {
		summaryTarget = int64(maxTokens)
	}
	if summaryTarget < 512 {
		summaryTarget = 512
	}
	stepMessages = append(stepMessages, llm.Message{Role: llm.RoleUser, RawText: userPrompt + summaryLengthHint(summaryTarget)})
	req := &llm.Request{
		Model:     largeModel.ModelCfg.Model,
		Messages:  stepMessages,
		MaxTokens: &summaryTarget,
		// Summarization does not need chain-of-thought: reasoning tokens are
		// billed against MaxTokens and can cut the six-section digest mid-way
		// (the last sections, including 下一步, are lost). Disable reasoning the
		// same way decision turns do; the llm client probes both spellings and
		// caches whichever one the provider accepts.
		ReasoningEffort: "none",
	}
	var wroteOutput bool
	handlers := llm.Handlers{
		ReasoningDelta: func(_ string, text string) error {
			wroteOutput = true
			summaryMessage.AppendReasoningContent(text)
			return a.messages.Update(ctx, *summaryMessage)
		},
		TextDelta: func(_ string, text string) error {
			wroteOutput = true
			summaryMessage.AppendContent(text)
			return a.messages.Update(ctx, *summaryMessage)
		},
		StepFinish: func(step llm.StepResult) error {
			totalUsage.InputTokens += int64(step.Usage.PromptTokens)
			totalUsage.OutputTokens += int64(step.Usage.CompletionTokens)
			totalUsage.TotalTokens = totalUsage.InputTokens + totalUsage.OutputTokens
			return nil
		},
	}
	err := client.Stream(ctx, req, handlers)
	if err != nil && !wroteOutput && llm.ThinkingModeUnsupported(err) {
		// The provider refuses every "stop reasoning" spelling. Fall back to
		// the previous behaviour (parameter omitted) instead of failing the
		// compaction: the six-section contract still applies to the output.
		slog.Warn("Agent: summarizer cannot disable reasoning; retrying without the parameter",
			"session", summaryMessage.SessionID, "error", err)
		req.ReasoningEffort = ""
		err = client.Stream(ctx, req, handlers)
	}
	return err
}

// summaryLengthHint renders the length budget for one summary tier. A fixed
// cap (previously ~600 tokens in summary.md) under-used the room a large
// window affords: at a 600k context the per-tier cap is 6144 tokens, so the
// digest legitimately may need a few thousand tokens to keep the paths,
// commands and errors of a much larger history. 80% of the hard MaxTokens
// leaves headroom for tokenizer differences; the 600-token floor preserves the
// brevity that keeps small tiers from truncating mid-section.
func summaryLengthHint(summaryTarget int64) string {
	budget := summaryTarget * 4 / 5
	if budget < 600 {
		budget = 600
	}
	maxItems := int(budget / 250)
	if maxItems < 6 {
		maxItems = 6
	}
	if maxItems > 12 {
		maxItems = 12
	}
	return fmt.Sprintf("\n\n篇幅：全文尽量不超过约 %d tokens；每节最多 %d 条，每条一行，宁短勿长，但必须保住路径、命令和报错原文。", budget, maxItems)
}

func (a *sessionAgent) createUserMessage(ctx context.Context, call SessionAgentCall) (message.Message, error) {
	// Never persist the summarize-resume note. On a summarize re-queue the
	// note is prepended to call.Prompt (see the re-queue branch in Run) and
	// delivered to the model wire-only via buildCurrentUserMessage. If this
	// function is ever reached with a note-prefixed prompt (e.g. the
	// cancel-during-resume path), strip it so a user-visible message never
	// carries "The previous session was interrupted...". The model still
	// receives the note through the wire request.
	text := strings.TrimPrefix(call.Prompt, summarizeResumeNote+"\n\n")
	// 剥离 Vision Bridge 注入的 <system_info> 路径引导，避免逐轮累积；
	// 模型当轮仍通过 wire 请求收到该引导（见 buildCurrentUserMessage / prompt 前缀）。
	if siStart := strings.Index(text, "<system_info>"); siStart >= 0 {
		if siEnd := strings.Index(text[siStart:], "</system_info>"); siEnd >= 0 {
			text = strings.TrimSpace(text[:siStart] + text[siStart+siEnd+len("</system_info>"):])
		}
	}
	parts := []message.ContentPart{message.TextContent{Text: text}}
	var attachmentParts []message.ContentPart
	for _, attachment := range call.Attachments {
		// 图片附件持久化时只存 Path，不内联 Data（避免逐轮重放 base64）：
		// 识别由服务端在附件 ingest 时直调，文字描述已作为 assistant 文本留存，
		// 足以跨轮记忆。
		data := attachment.Content
		if strings.HasPrefix(attachment.MimeType, "image/") {
			data = nil
		}
		attachmentParts = append(attachmentParts, message.BinaryContent{Path: attachment.FilePath, MIMEType: attachment.MimeType, Data: data})
	}
	parts = append(parts, attachmentParts...)
	msg, err := a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: parts,
	})
	if err != nil {
		return message.Message{}, fmt.Errorf("failed to create user message: %w", err)
	}
	return msg, nil
}

// compressToolResult condenses an oversized tool result at ingress so it never
// enters the conversation history raw. A hybrid strategy is used: the head and
// tail of the output are kept VERBATIM (these usually carry the command header
// and the final result / errors), and any lines that look like errors,
// warnings or stack traces are also kept verbatim. Only the bulk MIDDLE is sent
// to the LLM for an abstractive summary. This preserves the precise details the
// next turn's reasoning depends on (identifiers, paths, error text) while still
// cutting the token count of large dumps dramatically. Unlike a pure-abstract
// summary, the model never "forgets" an exact identifier or garbles a stack
// frame, because those lines are never paraphrased.
func (a *sessionAgent) compressToolResult(ctx context.Context, content string) (string, error) {
	largeModel := a.model.Get()
	client := largeModel.Client
	if client == nil {
		return "", fmt.Errorf("llm: model client is nil; cannot compress tool result")
	}
	// A stalled or slowly-dribbling summarizer stream must not hold the turn
	// hostage: the llm client only enforces an idle timeout between chunks,
	// so bound the whole call here and let the caller fall back to
	// deterministic truncation when it expires.
	ctx, cancel := context.WithTimeout(ctx, toolResultCompressionTimeout)
	defer cancel()
	maxTokens := deriveToolResultMaxTokens(largeModel.ModelInfo.ContextWindow)
	maxTokens64 := int64(maxTokens)

	// Split into verbatim head/tail + signal lines, and the bulk middle that
	// will be abstractively summarized.
	head, tail, signal, bulk := splitToolOutputStructurally(content)
	if len(bulk) == 0 {
		// Nothing to summarize (output already fits in head+tail, or only
		// signal lines exist). Keep it verbatim.
		return content, nil
	}

	// Bound the bulk we send to the summarizer so the compression request
	// itself can never approach the context window. The head/tail/signal are
	// kept verbatim and never sent to the LLM.
	bulkText := strings.Join(bulk, "\n")
	if cw := int64(largeModel.ModelInfo.ContextWindow); cw > 0 {
		safe := cw - int64(maxTokens) - 4096
		if safe > 0 {
			bulkText = truncateToTokens(bulkText, safe)
		}
	}

	req := &llm.Request{
		Model: largeModel.ModelCfg.Model,
		Messages: []llm.Message{
			{
				Role: llm.RoleSystem,
				RawText: "You summarize the MIDDLE portion of a tool output for an AI coding agent. " +
					"Keep all file paths, identifiers, error messages, counts, and key findings. " +
					"Drop verbatim dumps and redundant lines. Be concise.",
			},
			{Role: llm.RoleUser, RawText: bulkText},
		},
		MaxTokens: &maxTokens64,
		// One-shot summarization: reasoning tokens here are pure latency
		// and token waste, so thinking is explicitly off regardless of the
		// session setting.
		Thinking: &llm.Thinking{Type: string(config.ThinkingDisabled)},
	}
	var sb strings.Builder
	handlers := llm.Handlers{
		TextDelta: func(_ string, text string) error {
			sb.WriteString(text)
			return nil
		},
	}
	if err := client.Stream(ctx, req, handlers); err != nil {
		return "", err
	}
	summary := sb.String()

	// Assemble: verbatim head, an omitted-middle note, the summary, the
	// verbatim signal (error/warning) lines, then verbatim tail.
	var out strings.Builder
	out.WriteString(strings.Join(head, "\n"))
	if len(head) > 0 {
		out.WriteString("\n")
	}
	out.WriteString(fmt.Sprintf("… [%d lines of middle output omitted, summarized below] …\n", len(bulk)))
	if summary != "" {
		out.WriteString(summary)
		out.WriteString("\n")
	}
	if len(signal) > 0 {
		out.WriteString(strings.Join(signal, "\n"))
		out.WriteString("\n")
	}
	if len(tail) > 0 {
		out.WriteString(fmt.Sprintf("… [%d lines of tail output kept verbatim] …\n", len(tail)))
		out.WriteString(strings.Join(tail, "\n"))
	}
	assembled := out.String()
	// An abstraction that does not actually shrink the payload is a wasted
	// model call: degenerate dumps get echoed back nearly verbatim, and the
	// caller would then tag the raw output as "compressed" (field run:
	// "[compressed tool output, ~3012→3012 tokens]"). Report failure instead so
	// the caller falls back to deterministic truncation.
	if !compressionReduces(content, assembled) {
		return "", nil
	}
	return assembled, nil
}

// compressionReduces reports whether an abstraction pass shrank the payload
// enough to be worth using instead of the raw text.
func compressionReduces(original, compressed string) bool {
	if compressed == "" {
		return false
	}
	return tokencount.Count(compressed)*100 < tokencount.Count(original)*toolCompressionMinGainPct
}

// toolCompressionMinGainPct is the minimum size an abstraction pass must keep
// as a percentage of the original token count; anything above means the pass
// saved nothing worth the extra model call.
const toolCompressionMinGainPct = 90

// toolResultCompressionTimeout bounds the whole compressToolResult LLM
// call. The llm client only enforces an idle timeout between stream
// chunks, so without this a slow summarizer stream could stall the turn
// indefinitely while the deterministic-truncation fallback waits.
const toolResultCompressionTimeout = 90 * time.Second

// toolResultKeepHeadLines / toolResultKeepTailLines bound the verbatim head and
// tail we preserve from a tool result. toolResultMaxSignalLines caps how many
// error/warning lines we keep verbatim (beyond this they are summarized too).
const (
	toolResultKeepHeadLines  = 25
	toolResultKeepTailLines  = 25
	toolResultMaxSignalLines = 50
)

// toolResultSignalMarkers flags lines that carry decision-relevant signal
// (errors, warnings, stack traces). Such lines are kept verbatim rather than
// paraphrased, because the next turn often reasons directly from them.
var toolResultSignalMarkers = []string{
	"error", "errors", "warning", "warn", "panic", "fatal", "exception",
	"traceback", "stack trace", "stacktrace", "assert", "assertion",
	"failed", "failure", "undefined", "unresolved", "not found",
	"denied", "timeout", "timed out", "abort", "crash", "cannot",
}

// splitToolOutputStructurally keeps the first/last N lines verbatim and pulls
// out any signal (error/warning) lines, returning the remaining bulk middle
// that should be abstractively summarized. If the output is small enough that
// head and tail already cover everything, bulk is empty (caller keeps it
// verbatim).
func splitToolOutputStructurally(content string) (head, tail, signal, bulk []string) {
	lines := strings.Split(content, "\n")
	n := len(lines)
	headEnd := toolResultKeepHeadLines
	if headEnd > n {
		headEnd = n
	}
	tailStart := n - toolResultKeepTailLines
	if tailStart < headEnd {
		tailStart = headEnd
	}
	for i := 0; i < n; i++ {
		if i < headEnd || i >= tailStart {
			continue // belongs to the verbatim head or tail
		}
		low := strings.ToLower(lines[i])
		if len(signal) < toolResultMaxSignalLines && matchesAnyMarker(low, toolResultSignalMarkers) {
			signal = append(signal, lines[i])
			continue
		}
		bulk = append(bulk, lines[i])
	}
	head = lines[:headEnd]
	if tailStart < n {
		tail = lines[tailStart:]
	}
	return head, tail, signal, bulk
}

func matchesAnyMarker(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// pinnedSummaryPrefix renders the summary's pinned prefix — Rail 0 anchors
// followed by the deterministic fact block — inside the "---" fences. A block
// without content is omitted so an empty one never leaves a stray divider.
func pinnedSummaryPrefix(anchors, facts string) string {
	body := anchors
	if facts != "" {
		if body != "" {
			body += "\n\n"
		}
		body += facts
	}
	return "---\n" + body + "\n---\n"
}

// carryForwardSummaries concatenates prior summary messages' text (anchor and
// fact blocks stripped — both live blocks are re-rendered from their stores and
// pinned onto the new summary separately) so an existing summary is never
// re-abstracted by the LLM. The result is bounded to maxTokens by dropping
// the OLDEST content first: the newest summary content is the most relevant
// to the ongoing task, and everything trimmed remains recallable via Rail 3.
func carryForwardSummaries(prevSummaries []message.Message, maxTokens int64) string {
	parts := make([]string, 0, len(prevSummaries))
	for _, m := range prevSummaries {
		if t := strings.TrimSpace(railctx.StripFactBlock(railctx.StripAnchorBlock(m.Content().Text))); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	joined := strings.Join(parts, "\n\n---\n\n")
	if approxTokenCount(joined) <= maxTokens {
		return joined
	}
	return "…[earliest summary content trimmed; the full text remains recallable from archived history]…\n" +
		truncateToTokensKeepTail(joined, maxTokens)
}

// truncateToTokens returns a rune-safe prefix of s estimated to fit within
// maxTokens tokens, so multi-byte characters are never split.
func truncateToTokens(s string, maxTokens int64) string {
	return tokencount.Truncate(s, maxTokens)
}

// truncateToTokensKeepTail is the suffix-keeping counterpart of
// truncateToTokens. Used when the NEWEST content matters most (e.g.
// carried-forward summaries, where age already implies heavier loss).
func truncateToTokensKeepTail(s string, maxTokens int64) string {
	return tokencount.TruncateKeepTail(s, maxTokens)
}

func splitCompressibleTiers(compressibles []message.Message) (ancientMsgs, midMsgs []message.Message) {
	if len(compressibles) == 0 {
		return nil, nil
	}
	midCount := len(compressibles) / 2
	if midCount == 0 {
		return nil, compressibles
	}
	split := len(compressibles) - midCount
	for split < len(compressibles) && compressibles[split].Role == message.Tool {
		split++
	}
	return compressibles[:split], compressibles[split:]
}

func (a *sessionAgent) preparePrompt(ctx context.Context, msgs []message.Message) ([]fantasy.Message, []fantasy.FilePart) {
	return a.buildPrompt(ctx, msgs, true)
}

func (a *sessionAgent) preparePromptForSummary(ctx context.Context, msgs []message.Message) ([]fantasy.Message, []fantasy.FilePart) {
	return a.buildPrompt(ctx, msgs, false)
}

func (a *sessionAgent) buildPrompt(ctx context.Context, msgs []message.Message, pruneOrphans bool) ([]fantasy.Message, []fantasy.FilePart) {
	var history []fantasy.Message
	if !a.isSubAgent {
		// Keep this text BYTE-STABLE across turns: it is the first message of
		// every request, so any per-turn change (an earlier version asserted
		// "your todo list is currently empty", which was both false once the
		// model had created a list and tempting to re-derive) invalidates the
		// provider prompt cache for the whole conversation. Live progress is
		// carried by the tail-injected todoStateReminder/todoProgressReminder
		// in the main loop instead.
		history = append(history, fantasy.NewUserMessage(
			fmt.Sprintf(
				"<system_reminder>%s</system_reminder>",
				`This is a reminder to keep your task list in step with reality. DO NOT mention this reminder to the user explicitly because you are using a todo list and they are already aware.
If you are working on tasks that would benefit from a todo list, use the "todos" tool and write the full list back the moment an item's work is actually done - do not batch the updates for the end of the turn.
If not, please feel free to ignore this message.`,
			),
		))
	}
	// Collect all tool call IDs present in assistant messages and all tool
	// result IDs present in tool messages. This lets us detect both orphaned
	// tool results (result without a call) and orphaned tool calls (call
	// without a result).
	knownToolCallIDs := make(map[string]struct{})
	knownToolResultIDs := make(map[string]struct{})
	if pruneOrphans {
		for _, m := range msgs {
			switch m.Role {
			case message.Assistant:
				for _, tc := range m.ToolCalls() {
					knownToolCallIDs[tc.ID] = struct{}{}
				}
			case message.Tool:
				for _, tr := range m.ToolResults() {
					knownToolResultIDs[tr.ToolCallID] = struct{}{}
				}
			}
		}
	}

	for _, m := range msgs {
		if len(m.Parts) == 0 {
			continue
		}
		// Assistant message without content or tool calls (cancelled before it returned anything).
		if m.Role == message.Assistant && len(m.ToolCalls()) == 0 && m.Content().Text == "" && m.ReasoningContent().String() == "" {
			continue
		}
		// Orphaned tool calls/results are dropped from the wire AND deleted
		// from the persisted store (SQLite) so they stop accumulating across
		// turns. An orphan is a call/result left dangling when the context
		// guard interrupted generation mid-stream: it never executed and
		// carries no real state, but if left in the store it is re-read every
		// turn, inflates recent_tokens, and keeps the summarize-resume loop
		// alive. Failed-but-executed calls (real error result present) are
		// preserved.
		if pruneOrphans {
			switch m.Role {
			case message.Tool:
				if filterOrphanedToolResults(ctx, a.messages, &m, knownToolCallIDs) {
					continue
				}
			case message.Assistant:
				if dropOrphanedToolCalls(ctx, a.messages, &m, knownToolResultIDs) {
					continue
				}
			}
		}
		aiMsgs := m.ToAIMessage()
		// 历史图片不携带 FilePart：落库的图片附件 Data 恒为空（见
		// ingestAttachments / createUserMessage），ToAIMessage 不会构造
		// FilePart，只追加轻量占位提示（vision 子命令已删除，不能再次
		// 本地识别）。此处 filterFileParts 为纯防御性兜底（幂等）。
		for i := range aiMsgs {
			if aiMsgs[i].Role == fantasy.MessageRoleUser {
				aiMsgs[i].Content = filterFileParts(aiMsgs[i].Content)
			}
		}
		history = append(history, aiMsgs...)
	}

	// 历史轮次图片一律不重放 base64（files 仅承载当轮 tool-result 媒体与
	// call.InlineFiles，见 Run 里 files = append(files, call.InlineFiles...)）；
	// 需要再次查看原图时需由用户重新发送图片（vision 子命令已删除）。
	return history, nil
}

// filterFileParts removes fantasy.FilePart entries from a slice of message
// parts. Used to strip image attachments from historical user messages when
// the current model does not support them.
func filterFileParts(parts []fantasy.MessagePart) []fantasy.MessagePart {
	filtered := make([]fantasy.MessagePart, 0, len(parts))
	for _, part := range parts {
		if _, ok := fantasy.AsMessagePart[fantasy.FilePart](part); ok {
			continue
		}
		filtered = append(filtered, part)
	}
	return filtered
}

// filterOrphanedToolResults removes tool result parts from m whose
// tool_call_id has no matching tool call in the known set, in place, and
// returns true if m is now empty and should be deleted from the store. An
// orphaned result (its call was dropped or never persisted) causes API
// validation to fail on every subsequent turn, permanently locking the
// session. We delete it from both the wire and the persisted store so orphans
// stop accumulating across turns and re-inflating recent_tokens.
func filterOrphanedToolResults(ctx context.Context, store message.Service, m *message.Message, knownToolCallIDs map[string]struct{}) bool {
	results := m.ToolResults()
	if len(results) == 0 {
		return false
	}
	kept := make([]message.ToolResult, 0, len(results))
	for _, tr := range results {
		if _, known := knownToolCallIDs[tr.ToolCallID]; known {
			kept = append(kept, tr)
			continue
		}
		slog.Warn(
			"Dropping orphaned tool result with no matching tool call",
			"tool_call_id", tr.ToolCallID,
		)
	}
	if len(kept) == len(results) {
		return false
	}
	if len(kept) == 0 {
		// Every result was orphaned. Delete the message only if it carries
		// nothing else; otherwise keep it with its other parts.
		if m.Content().Text == "" && m.ReasoningContent().String() == "" && len(m.ToolCalls()) == 0 {
			if err := store.Delete(ctx, m.ID); err != nil {
				slog.Error("Agent: failed to delete orphaned tool result message", "error", err, "message_id", m.ID)
			}
			return true
		}
		m.SetToolResults(nil)
	} else {
		m.SetToolResults(kept)
	}
	if err := store.Update(ctx, *m); err != nil {
		slog.Error("Agent: failed to update orphaned tool result message", "error", err, "message_id", m.ID)
	}
	_ = store.Flush(ctx, m.ID)
	return false
}

// dropOrphanedToolCalls removes tool calls from m that have no matching tool
// result, in place, and returns true if m is now empty (no text, no reasoning,
// no remaining tool calls) and should be deleted from the store. This replaces
// syntheticToolResultsForOrphanedCalls: rather than inventing a result for a
// dangling tool_use (which keeps an invalid-by-intent call alive and nudges
// the model to retry it), we delete the call entirely — from both the wire and
// the persisted store. Orphaned calls are interrupted mid-generation and never
// executed, so discarding them loses no real state. Failed-but-executed calls
// (a real error result is present) are kept; only the genuine orphans go.
func dropOrphanedToolCalls(ctx context.Context, store message.Service, m *message.Message, knownToolResultIDs map[string]struct{}) bool {
	calls := m.ToolCalls()
	if len(calls) == 0 {
		return false
	}
	kept := make([]message.ToolCall, 0, len(calls))
	for _, tc := range calls {
		if _, hasResult := knownToolResultIDs[tc.ID]; hasResult {
			kept = append(kept, tc)
			continue
		}
		slog.Warn("Agent: dropping orphaned tool call with no result; it was interrupted and never executed",
			"tool_call_id", tc.ID, "tool_name", tc.Name)
	}
	if len(kept) == len(calls) {
		return false
	}
	if len(kept) == 0 {
		// Every tool call was orphaned. Delete the message only if it carries
		// nothing else; otherwise keep it with its narrative text/reasoning.
		if m.Content().Text == "" && m.ReasoningContent().String() == "" {
			if err := store.Delete(ctx, m.ID); err != nil {
				slog.Error("Agent: failed to delete orphaned tool call message", "error", err, "message_id", m.ID)
			}
			return true
		}
		m.SetToolCalls(nil)
	} else {
		m.SetToolCalls(kept)
	}
	if err := store.Update(ctx, *m); err != nil {
		slog.Error("Agent: failed to update orphaned tool call message", "error", err, "message_id", m.ID)
	}
	_ = store.Flush(ctx, m.ID)
	return false
}

func (a *sessionAgent) getSessionMessages(ctx context.Context, session session.Session) ([]message.Message, error) {
	msgs, _, err := a.sessionMessages(ctx, session)
	return msgs, err
}

// getSessionMessagesWithIndex is getSessionMessages plus the session-global
// message index: every message id mapped to its position in the session's
// ordered message list (the same ordering messages.List returns). Archived
// Rail 3 entries are numbered with this map, so a summary reference like
// (#1253) resolves back to the exact message no matter how often the session
// was compacted in between. Only callers that address entries by #N need it,
// so the map is built here rather than on every session read.
func (a *sessionAgent) getSessionMessagesWithIndex(ctx context.Context, session session.Session) ([]message.Message, map[string]int, error) {
	msgs, all, err := a.sessionMessages(ctx, session)
	if err != nil {
		return nil, nil, err
	}
	indexByID := make(map[string]int, len(all))
	for i, m := range all {
		if m.ID != "" {
			indexByID[m.ID] = i
		}
	}
	return msgs, indexByID, nil
}

// sessionMessages loads a session's working context and the raw ordered list it
// was derived from. The raw list is the #N numbering space of session-global
// entry references; plain readers ignore it.
func (a *sessionAgent) sessionMessages(ctx context.Context, session session.Session) ([]message.Message, []message.Message, error) {
	all, err := a.messages.List(ctx, session.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list messages: %w", err)
	}
	msgs := all

	// Working context: drop messages that summarization has compressed. They
	// survive verbatim in tigerAgent.db (so the full transcript is still
	// reviewable in the UI) but must not re-enter the LLM prompt or the token
	// accounting. The current summary message and the verbatim recent tail are
	// never marked compressed, so they remain.
	uncompressed := make([]message.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.IsCompressed {
			continue
		}
		uncompressed = append(uncompressed, m)
	}
	msgs = uncompressed

	if session.SummaryMessageID != "" {
		summaryMsgIndex := -1
		for i, msg := range msgs {
			if msg.ID == session.SummaryMessageID {
				summaryMsgIndex = i
				break
			}
		}
		if summaryMsgIndex != -1 {
			// The summary message is the newest row at summarize time, but new
			// turns may be appended after it. Every other surviving message is
			// the verbatim "recent" context that layered summarization kept
			// uncompressed (or new turns since). Reorder so the summary leads
			// and all other messages follow it in chronological order. When
			// nothing was kept (single summary, no verbatim tail) this
			// degrades to the original behaviour.
			kept := make([]message.Message, 0, len(msgs))
			kept = append(kept, msgs[summaryMsgIndex])
			kept = append(kept, msgs[:summaryMsgIndex]...)
			kept = append(kept, msgs[summaryMsgIndex+1:]...)
			msgs = kept
			// Rail 0: repopulate protected anchors and the deterministic fact
			// ledger from the persisted blocks so both survive process
			// restarts and accumulate across multiple summarizations.
			// Idempotent (anchors dedupe by key, facts by value).
			a.ctxMgr.AnchorsFor(session.ID).Merge(railctx.ParseAnchorsFromText(msgs[0].Content().Text))
			a.ctxMgr.FactsFor(session.ID).MergeFromText(msgs[0].Content().Text)
			// Remember the live summary so query-based recall skips archived
			// entries whose text the model is already looking at (the model
			// already had this content, and re-injecting it only burns budget).
			a.ctxMgr.SetLiveSummary(session.ID, msgs[0].Content().Text)
			msgs[0].Role = message.User
		}
	}
	return msgs, all, nil
}

// hasUserTextMessage reports whether any user message in msgs contains
// text content (as opposed to only shell commands or other non-text parts).
func hasUserTextMessage(msgs []message.Message) bool {
	for _, msg := range msgs {
		if msg.Role != message.User {
			continue
		}
		for _, part := range msg.Parts {
			if tc, ok := part.(message.TextContent); ok && tc.Text != "" {
				return true
			}
		}
	}
	return false
}

// GenerateTitle generates a session title based on the initial prompt.
func (a *sessionAgent) GenerateTitle(ctx context.Context, sessionID string, userPrompt string) {
	if userPrompt == "" {
		return
	}

	// Ensure the session always gets a title even if every path below
	// fails or the context is cancelled before we finish.
	var titleSaved bool
	defer func() {
		if !titleSaved {
			fallbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := a.sessions.Rename(fallbackCtx, sessionID, DefaultSessionName); err != nil {
				slog.Error("Failed to save fallback session title", "error", err)
			}
		}
	}()

	model := a.model.Get()
	systemPromptPrefix := a.systemPromptPrefix.Get()

	var titleText strings.Builder
	tokenCap := int64(40)
	if model.ModelInfo.CanReason {
		// Reasoning models need headroom for their thinking trace before
		// the title. Derive a modest cap from the context window instead
		// of the removed default_max_tokens field.
		if cw := model.ModelInfo.ContextWindow; cw > 0 {
			tokenCap = int64(float64(cw) * outputReserveRatio)
			if tokenCap > 2048 {
				tokenCap = 2048
			}
		} else {
			tokenCap = 1024
		}
	}
	if model.Client == nil {
		slog.Error("Title generation skipped: model client is nil")
		return
	}
	system := string(titlePrompt) + "\n \n\n</think>"
	if systemPromptPrefix != "" {
		system = systemPromptPrefix + "\n" + system
	}
	stepMessages := []llm.Message{
		{Role: llm.RoleSystem, RawText: system},
		{Role: llm.RoleUser, RawText: fmt.Sprintf("Generate a concise title for the following content:\n\n%s\n </think>\n\n</think>", userPrompt)},
	}
	req := &llm.Request{
		Model:     model.ModelCfg.Model,
		Messages:  stepMessages,
		MaxTokens: &tokenCap,
		Thinking:  effectiveThinking(model),
	}
	var totalUsage fantasy.Usage
	handlers := llm.Handlers{
		TextDelta: func(_ string, text string) error {
			titleText.WriteString(text)
			return nil
		},
		StepFinish: func(step llm.StepResult) error {
			totalUsage.InputTokens += int64(step.Usage.PromptTokens)
			totalUsage.OutputTokens += int64(step.Usage.CompletionTokens)
			totalUsage.TotalTokens = totalUsage.InputTokens + totalUsage.OutputTokens
			return nil
		},
	}
	if err := model.Client.Stream(ctx, req, handlers); err != nil {
		slog.Error("Error generating title", "err", err)
		// The deferred fallback will save the default session name.
		return
	}

	// Clean up title.
	title := strings.ReplaceAll(titleText.String(), "\n", " ")

	// Remove thinking tags if present.
	title = thinkTagRegex.ReplaceAllString(title, "")
	title = orphanThinkTagRegex.ReplaceAllString(title, "")

	title = strings.TrimSpace(title)
	if title == "" {
		fallback := strings.ReplaceAll(userPrompt, "\n", " ")
		fallback = strings.TrimSpace(fallback)
		if len(fallback) > 50 {
			fallback = ansi.Truncate(fallback, 50, "\u2026")
		}
		title = cmp.Or(fallback, DefaultSessionName)
	}

	// Calculate usage and cost.
	modelConfig := model.ModelInfo
	cost := modelConfig.CostPer1MInCached/1e6*float64(totalUsage.CacheCreationTokens) +
		modelConfig.CostPer1MOutCached/1e6*float64(totalUsage.CacheReadTokens) +
		modelConfig.CostPer1MIn/1e6*float64(totalUsage.InputTokens) +
		modelConfig.CostPer1MOut/1e6*float64(totalUsage.OutputTokens)

	// Skip cost accumulation
	if model.FlatRate {
		cost = 0
	}

	promptTokens := totalUsage.InputTokens + totalUsage.CacheCreationTokens
	completionTokens := totalUsage.OutputTokens

	// Atomically update only title and usage fields to avoid overriding other
	// concurrent session updates.
	saveErr := a.sessions.UpdateTitleAndUsage(ctx, sessionID, title, promptTokens, completionTokens, cost)
	if saveErr != nil {
		slog.Error("Failed to save session title and usage", "error", saveErr)
		return
	}
	titleSaved = true
}

// openrouterCost previously extracted cost metadata from OpenRouter provider
// responses. With the OpenAI-compatible transport (internal/llm) there is no
// structured provider metadata, so cost estimation falls back to the model's
// configured pricing in updateSessionUsage. Kept as a no-op for signature
// stability.
func (a *sessionAgent) openrouterCost(_ fantasy.ProviderMetadata) *float64 {
	return nil
}

func (a *sessionAgent) updateSessionUsage(model Model, session *session.Session, usage fantasy.Usage, overrideCost *float64, estimated bool) {
	session.EstimatedUsage = estimated

	modelConfig := model.ModelInfo
	cost := modelConfig.CostPer1MInCached/1e6*float64(usage.CacheCreationTokens) +
		modelConfig.CostPer1MOutCached/1e6*float64(usage.CacheReadTokens) +
		modelConfig.CostPer1MIn/1e6*float64(usage.InputTokens) +
		modelConfig.CostPer1MOut/1e6*float64(usage.OutputTokens)

	if !estimated {
		a.eventTokensUsed(session.ID, model, usage, cost)
	}

	if estimated {
		cost = 0
	} else {
		// Use override cost if available (e.g., from OpenRouter).
		if overrideCost != nil {
			cost = *overrideCost
		}

		// Skip cost accumulation
		if model.FlatRate {
			cost = 0
		}
	}

	session.Cost += cost
	updateSessionTokenCounters(session, usage)
}

func updateSessionTokenCounters(session *session.Session, usage fantasy.Usage) {
	if usage.OutputTokens != 0 {
		session.CompletionTokens = usage.OutputTokens
	}
	if promptTokens := usage.InputTokens + usage.CacheReadTokens; promptTokens != 0 {
		session.PromptTokens = promptTokens
	}
}

func summaryCompletionTokens(usage fantasy.Usage, summaryMessage message.Message) int64 {
	if usage.OutputTokens != 0 {
		return usage.OutputTokens
	}
	return approxTokenCount(summaryMessage.Content().Text) + approxTokenCount(summaryMessage.ReasoningContent().String())
}

// estimatePostSummarizePromptTokens returns the estimated input-token size of
// the NEXT main-loop request after history compression: the surviving
// conversation history (postHistoryTokens) plus the FIXED overhead every
// main-loop request carries on top of it — the system prompt, the prompt
// prefix, and the full tool-catalogue JSON schemas.
//
// This deliberately ignores the summarize call's own input tokens. The layered
// summarize re-ingests the whole context (system prompt + tool schemas + recent
// tail) across every tier, so its cumulative input can be far larger than the
// next real request. Estimating the post-summary token counter from those
// summarize inputs kept currentSession.PromptTokens above the auto-summarize
// guard threshold after every compression, so the guard re-fired on the next
// step, summarize ran again, used grew further, and the turn looped until
// maxSummarizeResumes killed it. Post-compression the request is genuinely
// small, so the estimate must be small too.
//
// The tool schemas MUST be included here: the pre-send guard's committedTokens
// counts them (toolSchemaTokens in agent_loop_llm.go), and the guard anchors
// its estimate to currentSession.ContextTokens (set from this value). Omitting
// the schema made the post-compression anchor far too low, so the guard thought
// there was huge headroom, the model refilled the verbatim recent tail, and the
// 70% guard re-fired — the summarize-resume loop. Including the schema keeps
// the anchor honest so the next step's committedTokens is measured correctly.
func (a *sessionAgent) estimatePostSummarizePromptTokens(sessionID string, postHistoryTokens, toolSchemaTok int64) int64 {
	base := postHistoryTokens +
		toolSchemaTok +
		approxTokenCount(a.systemPrompt.Get()) +
		approxTokenCount(a.systemPromptPrefix.Get()) +
		a.projectMemoryTokens()
	// A post-compaction counter is a pure heuristic sum with no real usage to
	// anchor to, and the lossy estimator systematically undercounts JSON tool
	// schemas and CJK text (field run: estimate 19567 vs provider 23150). Scale
	// by the bias measured while real usage was still available, so the first
	// request after a compaction keeps the headroom the landing target promised.
	return int64(float64(base) * a.estimateScaleFor(sessionID))
}

// minEstimateScale / maxEstimateScale bound the learned correction. Below the
// floor the estimate is already honest (over-estimating is harmless); above the
// ceiling the session is so far off that compaction needs a different fix (a
// smaller window or a smaller single tool output), not a larger multiplier.
const (
	minEstimateScale = 1.02
	maxEstimateScale = 1.6
)

// recordEstimateScale learns the heuristic's bias from a step whose real input
// count is known. fresh is the pre-anchor heuristic sum, actual is what the
// provider billed. Ratios under minEstimateScale are ignored: only an
// undercount (actual > estimate) is dangerous to the guard.
func (a *sessionAgent) recordEstimateScale(sessionID string, fresh, actual int64) {
	if fresh <= 0 || actual <= 0 {
		return
	}
	ratio := float64(actual) / float64(fresh)
	if ratio < minEstimateScale {
		return
	}
	a.estimateScaleMu.Lock()
	defer a.estimateScaleMu.Unlock()
	if a.estimateScale == nil {
		a.estimateScale = make(map[string]float64)
	}
	if prev, ok := a.estimateScale[sessionID]; ok {
		ratio = (prev + ratio) / 2
	}
	if ratio > maxEstimateScale {
		ratio = maxEstimateScale
	}
	a.estimateScale[sessionID] = ratio
}

// estimateScaleFor returns the learned correction for a session, 1 when none
// has been measured yet. Nil-safe for tests without the map.
func (a *sessionAgent) estimateScaleFor(sessionID string) float64 {
	a.estimateScaleMu.Lock()
	defer a.estimateScaleMu.Unlock()
	if a.estimateScale == nil {
		return 1
	}
	ratio, ok := a.estimateScale[sessionID]
	if !ok || ratio < minEstimateScale {
		return 1
	}
	if ratio > maxEstimateScale {
		return maxEstimateScale
	}
	return ratio
}

// projectMemoryTokens estimates the cross-session project memory block every
// main-loop request now carries. Nil-safe for tests without a manager.
func (a *sessionAgent) projectMemoryTokens() int64 {
	if a.ctxMgr == nil {
		return 0
	}
	return approxTokenCount(a.ctxMgr.ProjectRender())
}

// fixedRequestOverhead estimates the token cost every main-loop wire request
// carries regardless of conversation content: the tool-catalogue JSON schemas
// plus the fixed system prompt, prompt prefix, and cross-session project
// memory block. This is the floor the context budget must reserve before any
// conversation history can fit.
func (a *sessionAgent) fixedRequestOverhead() int64 {
	return toolSchemaTokens(buildLLMTools(a.tools.Copy())) +
		approxTokenCount(a.systemPrompt.Get()) +
		approxTokenCount(a.systemPromptPrefix.Get()) +
		a.projectMemoryTokens()
}

// PrefixStats splits fixedRequestOverhead into the tool catalogue and the
// system-prompt halves, and reports the tool count. Callers use it to make
// prefix growth visible (the build-time budget warning, the loop's per-step
// log, and the eval report) without each of them rebuilding the catalogue.
func (a *sessionAgent) PrefixStats() PrefixStats {
	llmTools := buildLLMTools(a.tools.Copy())
	return PrefixStats{
		ToolTokens: toolSchemaTokens(llmTools),
		SysTokens: approxTokenCount(a.systemPrompt.Get()) +
			approxTokenCount(a.systemPromptPrefix.Get()) +
			a.projectMemoryTokens(),
		ToolCount: len(llmTools),
	}
}

func (a *sessionAgent) Cancel(sessionID string) {
	// Serialize against the dispatch handoff in Run so the accepted ->
	// (cancel-on-entry | queued | active) transition is atomic against
	// this cancel. Every cancel observes at least one of: an active
	// request, an accepted run (recorded as a pending cancel), or a
	// queue entry it then clears. If none of those hold, an idle Escape
	// is a true no-op and must not poison the next prompt.
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()

	// Cancel regular requests. Don't use Take() here - we need the entry to
	// remain in activeRequests so IsBusy() returns true until the goroutine
	// fully completes (including error handling that may access the DB).
	// The defer in processRequest will clean up the entry.
	if cancel, ok := a.activeRequests.Get(sessionID); ok && cancel != nil {
		slog.Debug("Request cancellation initiated", "session_id", sessionID)
		cancel()
	}

	// Also check for summarize requests.
	if cancel, ok := a.activeRequests.Get(sessionID + "-summarize"); ok && cancel != nil {
		slog.Debug("Summarize cancellation initiated", "session_id", sessionID)
		cancel()
	}

	// Record a pending cancel only when a dispatched-but-not-yet-active
	// run exists. This catches runs still in the goroutine scheduler or
	// about to enter Run's busy-queue branch, while leaving an idle
	// session untouched. Active and accepted are not mutually exclusive:
	// when a run is active and a follow-up has been accepted, both the
	// cancel above and this pending record fire.
	//
	// Raise the session's cancel mark to the latest accept sequence
	// assigned so far. Every prompt currently accepted-but-not-yet-
	// active has a sequence at or below that value, so one cancel covers
	// all of them; a prompt accepted after this cancel gets a strictly
	// higher sequence and is never poisoned. Using max keeps repeated
	// cancels idempotent while the same prompts are in flight and lets a
	// later cancel extend coverage to prompts accepted since.
	a.acceptedMu.Lock()
	count, ok := a.acceptedRuns.Get(sessionID)
	mark := a.acceptSeqGen
	a.acceptedMu.Unlock()
	if ok && count > 0 {
		slog.Debug("Recording cancel mark for accepted runs", "session_id", sessionID, "count", count, "mark", mark)
		existing, _ := a.cancelMark.Get(sessionID)
		a.cancelMark.Set(sessionID, max(existing, mark))
	}

	if a.QueuedPrompts(sessionID) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID)
		a.clearQueueAndNotify(sessionID)
	}
}

func (a *sessionAgent) ClearQueue(sessionID string) {
	if a.QueuedPrompts(sessionID) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID)
		a.clearQueueAndNotify(sessionID)
	}
}

func (a *sessionAgent) CancelAll() {
	if !a.IsBusy() {
		return
	}
	for key := range a.activeRequests.Seq2() {
		a.Cancel(key) // key is sessionID
	}

	timeout := time.After(5 * time.Second)
	for a.IsBusy() {
		select {
		case <-timeout:
			return
		default:
			time.Sleep(200 * time.Millisecond)
		}
	}
}

func (a *sessionAgent) IsBusy() bool {
	var busy bool
	for cancelFunc := range a.activeRequests.Seq() {
		if cancelFunc != nil {
			busy = true
			break
		}
	}
	return busy
}

func (a *sessionAgent) IsSessionBusy(sessionID string) bool {
	_, busy := a.activeRequests.Get(sessionID)
	return busy
}

// IsSessionActive reports whether sessionID has a run that is either
// active (registered in activeRequests) or accepted-but-not-yet-active
// (acceptedRuns > 0: dispatched and still inside coordinator.run's
// readyWg.Wait/UpdateModels before Run registers activeRequests).
//
// This is for external status reporting ONLY (e.g. the REST/SSE
// per-session is_busy signal) so a client that reconnects during the
// dispatch window still sees the run as in-flight. It must NEVER be used
// for dispatch/queue decisions the way IsSessionBusy is: those run
// inside Run for the in-flight accepted call itself, which is still
// counted in acceptedRuns here and would therefore queue forever.
func (a *sessionAgent) IsSessionActive(sessionID string) bool {
	if _, ok := a.activeRequests.Get(sessionID); ok {
		return true
	}
	n, ok := a.acceptedRuns.Get(sessionID)
	return ok && n > 0
}

// ActiveSessionIDs returns the IDs of sessions whose run is active (registered
// in activeRequests) or accepted-but-not-yet-active (acceptedRuns > 0, i.e.
// dispatched and still inside the coordinator's ready/UpdateModels window).
//
// Used by coordinator.Undo to refuse rolling back the working tree while other
// runs in the same working directory are in flight: undo is a whole-worktree
// operation (git reset --hard + checkout-index + clean) that would revert a
// sibling session's changes and commits as well.
func (a *sessionAgent) ActiveSessionIDs() []string {
	var ids []string
	for sessionID := range a.activeRequests.Seq2() {
		ids = append(ids, sessionID)
	}
	for sessionID, n := range a.acceptedRuns.Seq2() {
		if n <= 0 {
			continue
		}
		if _, already := a.activeRequests.Get(sessionID); already {
			continue // already listed via activeRequests
		}
		ids = append(ids, sessionID)
	}
	return ids
}

func (a *sessionAgent) QueuedPrompts(sessionID string) int {
	l, ok := a.messageQueue.Get(sessionID)
	if !ok {
		return 0
	}
	return len(l)
}

func (a *sessionAgent) QueuedPromptsList(sessionID string) []string {
	l, ok := a.messageQueue.Get(sessionID)
	if !ok {
		return nil
	}
	prompts := make([]string, len(l))
	for i, call := range l {
		prompts[i] = call.Prompt
	}
	return prompts
}

func (a *sessionAgent) SetModel(model Model) {
	a.model.Set(model)
}

func (a *sessionAgent) SetTools(tools []fantasy.AgentTool) {
	// Always re-inject the agent-owned recall tool: SetTools replaces the
	// whole catalogue (e.g. on model/config changes) and the coordinator
	// doesn't know about agent-internal tools.
	a.tools.SetSlice(withRecallTool(tools, a.ctxMgr))
}

func (a *sessionAgent) SetSystemPrompt(systemPrompt string) {
	a.systemPrompt.Set(systemPrompt)
}

func (a *sessionAgent) Model() Model {
	return a.model.Get()
}

// Close releases the durable Rail 3 store. Without it the rail3.db SQLite
// handle leaks for the process lifetime; on Windows the leaked handle also
// keeps the file locked so the data directory cannot be deleted.
func (a *sessionAgent) Close() {
	if a.ctxMgr == nil {
		return
	}
	if err := a.ctxMgr.Close(); err != nil {
		slog.Error("Agent: failed to close rail3 store", "error", err)
	}
}

// convertToToolResult converts a fantasy tool result to a message tool result.
func (a *sessionAgent) convertToToolResult(result fantasy.ToolResultContent) message.ToolResult {
	baseResult := message.ToolResult{
		ToolCallID: result.ToolCallID,
		Name:       result.ToolName,
		Metadata:   result.ClientMetadata,
	}

	switch result.Result.GetType() {
	case fantasy.ToolResultContentTypeText:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Result); ok {
			baseResult.Content = r.Text
		}
	case fantasy.ToolResultContentTypeError:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result.Result); ok {
			baseResult.Content = r.Error.Error()
			baseResult.IsError = true
		}
	case fantasy.ToolResultContentTypeMedia:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result.Result); ok {
			if !stringext.IsValidBase64(r.Data) {
				slog.Warn(
					"Tool returned media with invalid base64 data, discarding image",
					"tool", result.ToolName,
					"tool_call_id", result.ToolCallID,
				)
				baseResult.Content = "Tool returned image data with invalid encoding"
				baseResult.IsError = true
			} else {
				content := r.Text
				if content == "" {
					content = fmt.Sprintf("Loaded %s content", r.MediaType)
				}
				baseResult.Content = content
				baseResult.Data = r.Data
				baseResult.MIMEType = r.MediaType
			}
		}
	}

	return baseResult
}

func buildSummaryPrompt(todos []session.Todo) string {
	var sb strings.Builder
	sb.WriteString("把上面的对话压缩成摘要。只输出要求的 6 个小节（1 目标、2 已确认、3 改动、4 检查、5 死路、6 下一步），" +
		"不要新增其他小节，也不要写开场白。路径、命令、报错原文必须逐字保留。")
	if len(todos) > 0 {
		sb.WriteString("\n\n当前待办（并入「6. 下一步」，保留各自状态，并要求接力者继续用 `todos` 工具跟踪）：\n")
		for _, t := range todos {
			fmt.Fprintf(&sb, "- [%s] %s\n", t.Status, t.Content)
		}
	}
	return sb.String()
}

func providerRetryLogFields(err *fantasy.ProviderError, delay time.Duration) []any {
	fields := []any{
		"retry_delay", delay.String(),
	}
	if err == nil {
		return fields
	}
	fields = append(fields, "status_code", err.StatusCode)
	if err.Title != "" {
		fields = append(fields, "title", err.Title)
	}
	if err.Message != "" {
		fields = append(fields, "message", err.Message)
	}
	return fields
}

// sanitizeToolInput validates tool call JSON from the provider.
// Malformed input is replaced with an empty object to prevent
// stuck conversations from truncated or malformed model output.
// The second return value indicates whether sanitization occurred.
// sanitizeToolInput ensures a tool-call argument string is valid JSON before
// it reaches the tool. Provider output is occasionally malformed, most often
// when a local model is truncated mid tool call by its output token limit:
//
//   - valid JSON is returned unchanged (clean, not flagged).
//   - a truncated JSON object that can still be repaired (unterminated string
//     or unbalanced braces, trailing comma) is salvaged and returned; the tool
//     then executes normally with the best-effort repair instead of failing
//     outright. It is NOT flagged as sanitized, so the downstream "arguments
//     were not valid JSON" error override does not fire.
//   - anything unrecoverable is replaced with "{}" and flagged, which makes the
//     tool result report an argument error rather than crashing the loop.
func sanitizeToolInput(toolName, toolCallID, input string) (string, bool) {
	if json.Valid([]byte(input)) {
		return input, false
	}
	if repaired := salvageToolInputJSON(input); repaired != "" {
		slog.Warn(
			"Repaired truncated tool call JSON from provider",
			"tool", toolName,
			"id", toolCallID,
			"input_len", len(input),
		)
		return repaired, false
	}
	slog.Warn(
		"Malformed tool call JSON from provider, replacing with empty object",
		"tool", toolName,
		"id", toolCallID,
		"input_len", len(input),
	)
	return "{}", true
}

// salvageToolInputJSON attempts to repair a JSON object that was truncated
// mid-generation (e.g. the local model hit its output token limit while
// streaming tool-call arguments). It closes any unterminated string and
// balances unclosed braces, and tolerates a trailing comma left before the
// closing brace. It returns "" if the input cannot be made valid, in which
// case the caller falls back to an empty object.
func salvageToolInputJSON(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) == 0 || s[0] != '{' {
		return ""
	}
	if json.Valid([]byte(s)) {
		return s
	}
	var sb strings.Builder
	inString := false
	escaped := false
	depth := 0
	for _, r := range s {
		switch {
		case escaped:
			// The previous rune was a backslash; this one is part of the
			// escape sequence and must not toggle string state.
			escaped = false
		case r == '\\':
			escaped = true
		case r == '"':
			inString = !inString
		case !inString && r == '{':
			depth++
		case !inString && r == '}':
			depth--
		}
		sb.WriteRune(r)
	}
	if escaped {
		// A backslash with no following character means the escape sequence
		// was truncated mid-stream. Drop the dangling backslash; the string is
		// still logically open, so we close it below.
		b := []rune(sb.String())
		if len(b) > 0 && b[len(b)-1] == '\\' {
			b = b[:len(b)-1]
			sb.Reset()
			for _, r := range b {
				sb.WriteRune(r)
			}
		}
		inString = true
	}
	if inString {
		// Close the dangling string so the value is well-formed.
		sb.WriteRune('"')
	}
	out := strings.TrimRight(sb.String(), " \t\r\n")
	if strings.HasSuffix(out, ",") {
		// Drop a trailing comma left before the closing brace.
		out = out[:len(out)-1]
	} else if strings.HasSuffix(out, ",}") {
		// Drop a comma left directly before an already-present closing brace.
		out = out[:len(out)-2] + "}"
	}
	for depth > 0 {
		out += "}"
		depth--
	}
	if json.Valid([]byte(out)) {
		return out
	}
	return ""
}
