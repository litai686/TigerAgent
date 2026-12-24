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

const toolResultCompressThresholdCap = 12_000

const minUsableWorkWindow = 25_000

func committedGuardLimit(cw int64) int64 {
	return contextLimit(cw)
}

func usableRequestBudget(cw, fixedOverhead int64) int64 {
	budget := committedGuardLimit(cw) - fixedOverhead
	if budget < 0 {
		return 0
	}
	return budget
}

func compactionTargetBudget(cw, fixedOverhead int64) int64 {
	return int64(float64(usableRequestBudget(cw, fixedOverhead)) * compactionHeadroomRatio)
}

func workWindowAfterCompaction(cw, fixedOverhead int64) int64 {
	return usableRequestBudget(cw, fixedOverhead) - int64(deriveSummaryMaxTokens(cw))*2
}

func contextWindowShortfall(cw, fixedOverhead int64) (usable int64, short bool) {
	usable = workWindowAfterCompaction(cw, fixedOverhead)
	return usable, usable < minUsableWorkWindow
}

func nextSummarizeResume(sig compactionSignal, resumes int) int {
	if sig.steps >= compactionProgressSteps {
		return 1
	}
	return resumes + 1
}

type compactionSignal struct {
	overGuard bool
	steps     int
}

func cacheKeyOrSessionID(sessionID string) string { return sessionID }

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

const tailBoundaryScanLimit = 8

func alignTailBoundary(msgs []message.Message, startCompress, endCompress int) int {
	if endCompress <= startCompress || endCompress >= len(msgs) {
		return endCompress
	}
	candidate := endCompress
	if msgs[endCompress].Role == message.Tool {
		if owner := toolResultOwnerIndex(msgs, endCompress, startCompress); owner > startCompress {
			candidate = owner
		} else {
			next := endCompress
			for next < len(msgs) && msgs[next].Role == message.Tool {
				next++
			}
			if next >= len(msgs) {
				return len(msgs)
			}
			candidate = next
		}
	}
	if startsUserTurn(msgs[candidate]) {
		return candidate
	}
	minIdx := startCompress + 1
	if scan := candidate - tailBoundaryScanLimit; scan > minIdx {
		minIdx = scan
	}
	for i := candidate - 1; i >= minIdx; i-- {
		if startsUserTurn(msgs[i]) {
			return i
		}
	}
	return candidate
}

func toolResultOwnerIndex(msgs []message.Message, toolIdx, floor int) int {
	callIDs := make(map[string]struct{})
	for _, tr := range msgs[toolIdx].ToolResults() {
		if tr.ToolCallID != "" {
			callIDs[tr.ToolCallID] = struct{}{}
		}
	}
	if len(callIDs) == 0 {
		return -1
	}
	for i := toolIdx - 1; i >= floor; i-- {
		if msgs[i].Role != message.Assistant {
			continue
		}
		for _, tc := range msgs[i].ToolCalls() {
			if _, ok := callIDs[tc.ID]; ok {
				return i
			}
		}
	}
	return -1
}

func messageGroupEnd(msgs []message.Message, start int) int {
	if start < 0 || start >= len(msgs) {
		return start
	}
	if msgs[start].Role != message.Assistant || len(msgs[start].ToolCalls()) == 0 {
		return start
	}
	end := start
	for end+1 < len(msgs) && msgs[end+1].Role == message.Tool {
		end++
	}
	return end
}

func startsUserTurn(m message.Message) bool {
	return m.Role == message.User || m.IsSummaryMessage
}

func deriveKeepRecentCount(msgs []message.Message, firstUserIdx int, cw, fixedOverhead int64) (int, bool) {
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
			return kept, kept != k
		}
	}
	return k, false
}

func recentTailBudget(cw, fixedOverhead int64) int64 {
	budget := compactionTargetBudget(cw, fixedOverhead)
	budget -= int64(deriveSummaryMaxTokens(cw)) * 2
	budget -= fixedOverhead / 20
	if window := usableRequestBudget(cw, fixedOverhead) -
		int64(deriveSummaryMaxTokens(cw))*2 - reservedWorkWindow(cw, fixedOverhead); window < budget {
		budget = window
	}
	if budget < 512 {
		budget = 512
	}
	return budget
}

func reservedWorkWindow(cw, fixedOverhead int64) int64 {
	half := usableRequestBudget(cw, fixedOverhead) / 2
	if half < minUsableWorkWindow {
		return half
	}
	return minUsableWorkWindow
}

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

func setMessageText(m *message.Message, text string) {
	for i, part := range m.Parts {
		if _, ok := part.(message.TextContent); ok {
			m.Parts[i] = message.TextContent{Text: text}
			return
		}
	}
	m.Parts = append([]message.ContentPart{message.TextContent{Text: text}}, m.Parts...)
}

func truncateToolOutputDeterministically(content string, cw int64) string {
	if content == "" {
		return content
	}
	capTokens := int64(deriveToolResultMaxTokens(cw))
	if approxTokenCount(content) <= capTokens {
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

func clipMiddleToTokens(text string, maxTokens int64) string {
	if maxTokens <= 0 || tokencount.Count(text) <= maxTokens {
		return text
	}
	half := maxTokens / 2
	if half < 1 {
		half = 1
	}
	return tokencount.Truncate(text, half) + "\n… [middle clipped] …\n" + tokencount.TruncateKeepTail(text, half)
}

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

//go:embed templates/title.md
var titlePrompt []byte

//go:embed templates/summary.md
var summaryPrompt []byte

//go:embed templates/summary_early.md
var earlySummaryPrompt []byte

var (
	thinkTagRegex       = regexp.MustCompile(`(?s)<think>.*?</think>`)
	orphanThinkTagRegex = regexp.MustCompile(`</?think>`)
)

type SessionAgentCall struct {
	SessionID        string
	RunID            string
	Trace            admlog.Trace
	Prompt           string
	ProviderOptions  fantasy.ProviderOptions
	Attachments      []message.Attachment
	Decision         *decision.Spec
	InlineFiles      []fantasy.FilePart
	MaxOutputTokens  int64
	Temperature      *float64
	TopP             *float64
	TopK             *int64
	FrequencyPenalty *float64
	PresencePenalty  *float64
	NonInteractive   bool
	OnComplete       func(notify.RunComplete)
	Accepted         *AcceptedRun
	acceptSeq        uint64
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

	ctxMgr *railctx.Manager

	maxToolCallsPerStep int

	workingDir           string
	noWriteNudgeAfter    int
	noWriteNudge2After   int
	noWriteHardStopAfter int
	noWriteTimeBudget    time.Duration
	jobWaitTimeBudget    time.Duration
	fingerprintWorkspace func(ctx context.Context, dir string) (string, bool)

	listReadFiles func(ctx context.Context, sessionID string) ([]string, error)

	lastSummarizeMu    sync.Mutex
	lastSummarizeAt    map[string]time.Time
	todoReportMu       sync.Mutex
	todoReported       map[string]string
	maxSummarizeTokens int64

	forceSummarizeMu sync.Mutex
	guardSignals     map[string]compactionSignal

	estimateScaleMu sync.Mutex
	estimateScale   map[string]float64

	loopGuardMu sync.Mutex
	loopGuards  map[string]*loopGuardState

	messageQueue   *csync.Map[string, []SessionAgentCall]
	activeRequests *csync.Map[string, context.CancelFunc]

	dispatchMu       *csync.Map[string, *sync.Mutex]
	acceptedRuns     *csync.Map[string, int]
	cancelMark       *csync.Map[string, uint64]
	dispatchMuCreate sync.Mutex
	acceptedMu       sync.Mutex
	acceptSeqGen     uint64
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
	mgr := railctx.NewManagerWithStoreKey(store, sharedIndexKey(dataDir))
	if projectStore == nil {
		projectStore = railctx.NewProjectStore(dataDir)
	}
	mgr.Project = projectStore
	return mgr
}

func sharedIndexKey(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dataDir); err == nil {
		return abs
	}
	return dataDir
}

func buildContextManager(opts SessionAgentOptions) *railctx.Manager {
	mgr := newContextManager(opts.ContextDataDir, opts.ProjectStore)
	mgr.FactBlock = opts.FactBlock
	mgr.ProjectMemorySync = opts.ProjectMemorySync
	if opts.Expander != nil {
		mgr.SetExpander(opts.Expander)
	}
	if mgr.Store != nil && opts.Sessions != nil && !opts.IsSubAgent {
		reconcileRail3Once(opts.ContextDataDir, opts.Sessions, mgr)
	}
	return mgr
}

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

type reconcileState struct {
	mu   sync.Mutex
	done bool
}

var reconcileStates sync.Map

func NewSessionAgent(
	opts SessionAgentOptions,
) SessionAgent {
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
		todoReported:              make(map[string]string),
		guardSignals:              make(map[string]compactionSignal),
		estimateScale:             make(map[string]float64),
		loopGuards:                make(map[string]*loopGuardState),
		maxSummarizeTokens:        opts.MaxSummarizeTokens,
	}
}

func (a *sessionAgent) summarizeLimit(cw int64) int64 {
	if a.maxSummarizeTokens > 0 {
		return a.maxSummarizeTokens
	}
	return contextLimit(cw)
}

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

func (a *sessionAgent) noteGuardTrip(sessionID string, steps int) {
	a.forceSummarizeMu.Lock()
	defer a.forceSummarizeMu.Unlock()
	sig := a.guardSignals[cacheKeyOrSessionID(sessionID)]
	sig.steps = steps
	a.guardSignals[cacheKeyOrSessionID(sessionID)] = sig
}

func (a *sessionAgent) takeGuardSignal(sessionID string) compactionSignal {
	a.forceSummarizeMu.Lock()
	defer a.forceSummarizeMu.Unlock()
	key := cacheKeyOrSessionID(sessionID)
	sig := a.guardSignals[key]
	delete(a.guardSignals, key)
	return sig
}

func (a *sessionAgent) markCompactionOverGuard(sessionID string) {
	a.forceSummarizeMu.Lock()
	defer a.forceSummarizeMu.Unlock()
	key := cacheKeyOrSessionID(sessionID)
	sig := a.guardSignals[key]
	sig.overGuard = true
	a.guardSignals[key] = sig
}

type AcceptedRun struct {
	agent     *sessionAgent
	sessionID string
	seq       uint64
	done      atomic.Bool
}

func (r *AcceptedRun) Close() {
	if r == nil {
		return
	}
	if !r.done.CompareAndSwap(false, true) {
		return
	}
	r.agent.endAccepted(r.sessionID)
}

func (r *AcceptedRun) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

func (a *sessionAgent) BeginAccepted(sessionID string) *AcceptedRun {
	a.acceptedMu.Lock()
	defer a.acceptedMu.Unlock()
	count, _ := a.acceptedRuns.Get(sessionID)
	a.acceptedRuns.Set(sessionID, count+1)
	a.acceptSeqGen++
	return &AcceptedRun{agent: a, sessionID: sessionID, seq: a.acceptSeqGen}
}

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

func (a *sessionAgent) enqueueCall(call SessionAgentCall) {
	admlog.Emit(slog.LevelInfo, "agent.queue", "agent.queue.enqueue", "Prompt queued", map[string]any{"queued": a.QueuedPrompts(call.SessionID) + 1}, call.Trace)
	existing, ok := a.messageQueue.Get(call.SessionID)
	if !ok {
		existing = []SessionAgentCall{}
	}
	queued := call
	if call.Accepted != nil {
		queued.acceptSeq = call.Accepted.seq
	}
	queued.OnComplete = nil
	queued.Accepted = nil
	existing = append(existing, queued)
	a.messageQueue.Set(call.SessionID, existing)
}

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

func (a *sessionAgent) clearQueueAndNotify(sessionID string) {
	queued, ok := a.messageQueue.Get(sessionID)
	a.messageQueue.Del(sessionID)
	if !ok {
		return
	}
	a.publishCanceledQueueDrops(queued)
}

func (a *sessionAgent) clearPendingCancel(sessionID string) {
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	a.cancelMark.Del(sessionID)
}

func (a *sessionAgent) canceledBySeq(sessionID string, seq uint64) bool {
	mark, ok := a.cancelMark.Get(sessionID)
	if !ok || mark == 0 {
		return false
	}
	return seq == 0 || seq <= mark
}

func IsSessionGoneErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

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

func (a *sessionAgent) reportIncompleteTodos(sessionID string, todos []session.Todo) int {
	sig := session.TodosProgressSignature(todos)
	a.todoReportMu.Lock()
	defer a.todoReportMu.Unlock()
	if a.todoReported == nil {
		a.todoReported = make(map[string]string)
	}
	prev, ok := a.todoReported[sessionID]
	if ok && prev == sig {
		return 0
	}
	a.todoReported[sessionID] = sig
	return session.CountIncompleteTodos(todos)
}

func providerErrorHeadline(err *llm.Error, fallback string) string {
	if title := stringext.Capitalize(strings.TrimSpace(err.Title)); title != "" {
		return title
	}
	if headline := providerErrorExcerpt(err.Message); headline != "" {
		return headline
	}
	return fallback
}

func providerErrorDetail(err *llm.Error) string {
	detail := strings.TrimSpace(err.Message)
	if err.StatusCode != 0 {
		if detail == "" {
			return fmt.Sprintf("HTTP %d", err.StatusCode)
		}
		return fmt.Sprintf("HTTP %d: %s", err.StatusCode, detail)
	}
	return detail
}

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

	var (
		genCtx           context.Context
		cancel           context.CancelFunc
		activeRegistered bool
		userMsgCreated   bool
	)

	if call.Accepted != nil {
		mu := a.sessionMu(call.SessionID)
		mu.Lock()

		if a.canceledBySeq(call.SessionID, call.Accepted.seq) {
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
			a.enqueueCall(call)
			call.Accepted.Close()
			mu.Unlock()
			return nil, nil
		}

		runCtx := context.WithValue(ctx, tools.SessionIDContextKey, call.SessionID)
		genCtx, cancel = context.WithCancel(runCtx)
		a.activeRequests.Set(call.SessionID, cancel)
		activeRegistered = true
		call.Accepted.Close()
		mu.Unlock()

		defer cancel()
		defer a.activeRequests.Del(call.SessionID)
	} else if a.IsSessionBusy(call.SessionID) {
		a.enqueueCall(call)
		return nil, nil
	}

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

	currentSession, err := a.sessions.Get(ctx, call.SessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	msgs, err := a.getSessionMessages(ctx, currentSession)
	if err != nil {
		return nil, fmt.Errorf("failed to get session messages: %w", err)
	}

	var wg sync.WaitGroup
	if !call.NonInteractive && !a.isSubAgent && !hasUserTextMessage(msgs) {
		titleCtx := ctx
		wg.Go(func() {
			a.GenerateTitle(titleCtx, call.SessionID, call.Prompt)
		})
	}
	defer wg.Wait()

	if call.summarizeResumes == 0 {
		_, err = a.createUserMessage(ctx, call)
		if err != nil {
			return nil, err
		}
		userMsgCreated = true
	}

	ctx = context.WithValue(ctx, tools.SessionIDContextKey, call.SessionID)

	if !activeRegistered {
		genCtx, cancel = context.WithCancel(ctx)
		a.activeRequests.Set(call.SessionID, cancel)

		defer cancel()
		defer a.activeRequests.Del(call.SessionID)
	}
	defer func() {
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
				slog.Debug("Ending run after session deletion instead of reporting constraint error", "session_id", call.SessionID, "error", retErr)
				complete.Cancelled = true
			} else {
				complete.Error = retErr.Error()
				complete.Cancelled = errors.Is(retErr, context.Canceled)
			}
		} else if ctx.Err() != nil {
			complete.Cancelled = true
		}
		if complete.Error == "" && !complete.Cancelled {
			complete.IncompleteTodos = a.reportIncompleteTodos(call.SessionID, currentSession.Todos)
			if currentAssistant == nil {
				complete.EmptyOutput = true
			} else if complete.Text == "" && len(currentAssistant.ToolCalls()) == 0 && !currentAssistant.HasDecisionResult() {
				complete.EmptyOutput = true
			}
		}
		a.publishRunComplete(ctx, call, complete)
	}()

	history, files := a.preparePrompt(ctx, msgs)
	files = append(files, call.InlineFiles...)

	startTime := time.Now()
	a.eventPromptSent(call.SessionID)
	a.takeGuardSignal(call.SessionID)

	var shouldSummarize bool
	var summaryResumeQueued bool
	var turnUsage turnUsageDelta
	var maxOutputTokens *int64
	if call.MaxOutputTokens > 0 {
		maxOutputTokens = &call.MaxOutputTokens
	}
	if largeModel.Client != nil {
		var ss bool
		if call.Decision != nil {
			result, ss, err = a.runDecisionTurn(genCtx, call, largeModel, systemPrompt, promptPrefix, history, files, &currentAssistant, &currentSession, &turnUsage)
		} else {
			result, ss, err = a.runMainLoopWithLLM(genCtx, call, largeModel, systemPrompt, promptPrefix, agentTools, history, files, maxOutputTokens, &currentAssistant, &currentSession, &turnUsage)
		}
		shouldSummarize = ss
	}
	a.eventPromptResponded(call.SessionID, time.Since(startTime).Truncate(time.Second))

	if err != nil {
		isCancelErr := errors.Is(err, context.Canceled)
		if currentAssistant == nil {
			if isCancelErr {
				if persistErr := a.persistCanceledTurn(ctx, call, userMsgCreated || hasUserTextMessage(msgs)); persistErr != nil {
					return nil, persistErr
				}
			}
			return result, err
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cleanupCancel()
		currentAssistant.FinishThinking()
		toolCalls := currentAssistant.ToolCalls()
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
		var llmErr *llm.Error
		const defaultTitle = "Provider Error"
		if isCancelErr {
			currentAssistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
		} else if errors.As(err, &llmErr) {
			currentAssistant.AddFinish(message.FinishReasonError, providerErrorHeadline(llmErr, defaultTitle), providerErrorDetail(llmErr))
		} else if errors.As(err, &fantasyErr) {
			currentAssistant.AddFinish(message.FinishReasonError, cmp.Or(stringext.Capitalize(fantasyErr.Title), defaultTitle), fantasyErr.Message)
		} else {
			currentAssistant.AddFinish(message.FinishReasonError, defaultTitle, err.Error())
		}
		updateErr := a.messages.Update(cleanupCtx, *currentAssistant)
		if updateErr != nil {
			return nil, updateErr
		}
		return nil, err
	}

	if shouldSummarize {
		a.activeRequests.Del(call.SessionID)
		if turnUsage.cost != 0 || turnUsage.promptTokens != 0 || turnUsage.completionTokens != 0 {
			if saveErr := a.sessions.UpdateTitleAndUsage(ctx, call.SessionID, currentSession.Title, turnUsage.promptTokens, turnUsage.completionTokens, turnUsage.cost); saveErr != nil {
				slog.Error("Failed to save session usage before summarize", "error", saveErr)
			} else {
				turnUsage = turnUsageDelta{}
			}
		}
		summarizeErr := a.Summarize(genCtx, call.SessionID, call.ProviderOptions)
		summarizeSkipped := errors.Is(summarizeErr, errSummarizeSkipped)
		if summarizeErr != nil && !summarizeSkipped {
			return nil, summarizeErr
		}
		if summarizeSkipped {
			if waitErr := a.waitSummarizeCooldown(genCtx, call.SessionID); waitErr != nil {
				return nil, waitErr
			}
		}
		if synced, sErr := a.sessions.Get(ctx, call.SessionID); sErr == nil {
			currentSession = synced
		}
		if currentAssistant == nil || len(currentAssistant.ToolCalls()) > 0 {
			sig := a.takeGuardSignal(call.SessionID)
			if !summarizeSkipped {
				call.summarizeResumes = nextSummarizeResume(sig, call.summarizeResumes)
			}
			switch {
			case sig.overGuard:
				slog.Warn("Agent loop: ending turn, compaction cannot bring the context under the guard",
					"session", call.SessionID, "steps", sig.steps)
				return nil, fmt.Errorf(
					"context compaction could not bring this session under the context limit: the messages kept verbatim (the task goal, the newest tool output and the final turn) already exceed the budget. " +
						"Start a new session, or trim the oversized output before continuing")
			case call.summarizeResumes > maxSummarizeResumes:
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
				if !strings.Contains(call.Prompt, summarizeResumeNote) {
					call.Prompt = summarizeResumeNote + "\n\n" + call.Prompt
				}
				existing = append(existing, call)
				a.messageQueue.Set(call.SessionID, existing)
				summaryResumeQueued = true
			}
		}
	}

	a.sessions.SetContextTokens(call.SessionID, currentSession.ContextTokens)
	if saveErr := a.sessions.UpdateTitleAndUsage(ctx, call.SessionID, currentSession.Title, turnUsage.promptTokens, turnUsage.completionTokens, turnUsage.cost); saveErr != nil {
		slog.Error("Failed to save session usage after turn", "error", saveErr)
	}

	a.activeRequests.Del(call.SessionID)
	cancel()

	if !call.NonInteractive && a.notify != nil && !summaryResumeQueued {
		a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
			SessionID:    call.SessionID,
			SessionTitle: currentSession.Title,
			Type:         notify.TypeAgentFinished,
		})
	}

	mu := a.sessionMu(call.SessionID)
	mu.Lock()
	queuedMessages, _ := a.messageQueue.Get(call.SessionID)
	if mark, ok := a.cancelMark.Get(call.SessionID); ok && mark > 0 && len(queuedMessages) > 0 {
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
		a.publishCanceledQueueDrops(canceledRunIDDrops)
	}
	if len(queuedMessages) == 0 {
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
	skipRunComplete = true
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
			complete.IncompleteTodos = a.reportIncompleteTodos(call.SessionID, currentSession.Todos)
		}
		a.publishRunComplete(ctx, call, complete)
	}
	return a.Run(ctx, firstQueuedMessage)
}

func (a *sessionAgent) Summarize(ctx context.Context, sessionID string, opts fantasy.ProviderOptions) error {
	if a.IsSessionBusy(sessionID) {
		return ErrSessionBusy
	}

	largeModel := a.model.Get()

	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("failed to get session: %w", err)
	}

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
		slog.Info("Agent: summarize skipped, nothing older to compress",
			"session", sessionID, "messages", len(msgs))
		return nil
	}

	a.ctxMgr.BackfillTurns(sessionID, indexByID)
	if usable, short := contextWindowShortfall(a.sizingContext(largeModel), a.fixedRequestOverhead()); short {
		slog.Warn("Agent: context window leaves a small work window; compaction will run often",
			"session", sessionID,
			"context_window", a.sizingContext(largeModel),
			"recommended_min", recommendedContextWindow,
			"work_window_tokens", usable,
			"fixed_overhead", a.fixedRequestOverhead(),
			"advice", "raise the model context window, or trim the tool catalogue / system prompt")
	}
	if a.listReadFiles != nil {
		if reads, rfErr := a.listReadFiles(ctx, sessionID); rfErr != nil {
			slog.Warn("Agent: failed to list read files for the fact block",
				"session", sessionID, "error", rfErr)
		} else {
			a.ctxMgr.MergeReadFiles(sessionID, reads)
		}
	}
	a.ctxMgr.MergeFacts(sessionID, msgs)
	compact := a.ctxMgr.CompactWithBudget(sessionID, oldMsgs,
		deriveAnchorTokenBudget(int64(largeModel.ModelInfo.ContextWindow)), indexByID)

	var prevSummaries, compressibles []message.Message
	for _, m := range oldMsgs {
		if m.IsSummaryMessage {
			prevSummaries = append(prevSummaries, m)
		} else {
			compressibles = append(compressibles, m)
		}
	}

	recentMsgs := make([]message.Message, 0, recentCount+1)
	recentMsgs = append(recentMsgs, msgs[firstUserIdx])
	recentMsgs = append(recentMsgs, msgs[endCompress:]...)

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

	ancientMsgs, midMsgs := splitCompressibleTiers(compressibles)

	tierRecentRatio := tierRatioRecent
	tierOldRatio := tierRatioOld
	summaryMax := deriveSummaryMaxTokens(a.sizingContext(largeModel))

	carryBudget := int64(summaryMax)
	if tb := recentTailBudget(a.sizingContext(largeModel), a.fixedRequestOverhead()); carryBudget > tb {
		carryBudget = tb
	}
	if carryBudget < int64(summaryMax)/2 {
		carryBudget = int64(summaryMax) / 2
	}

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
	if len(ancientMsgs) > 0 {
		ancientSystemPrompt, ancientInstruction := ancientTierPrompts(len(midMsgs) > 0, currentSession.Todos)
		if sErr := a.summarizeInto(genCtx, &summaryMessage, ancientMsgs, tierOldRatio, summaryMax, ancientSystemPrompt, ancientInstruction, &totalUsage); sErr != nil {
			if errors.Is(sErr, context.Canceled) {
				deleteErr := a.messages.Delete(ctx, summaryMessage.ID)
				return deleteErr
			}
			summaryMessage.AddFinish(message.FinishReasonError, "Summarization Error", sErr.Error())
			_ = a.messages.Update(ctx, summaryMessage)
			return sErr
		}
		if len(midMsgs) > 0 {
			summaryMessage.AppendContent("\n\n---\n\n")
			_ = a.messages.Update(genCtx, summaryMessage)
		}
	}
	if len(midMsgs) > 0 {
		midSystemPrompt, midInstruction := recentTierPrompts(currentSession.Todos)
		if sErr := a.summarizeInto(genCtx, &summaryMessage, midMsgs, tierRecentRatio, summaryMax, midSystemPrompt, midInstruction, &totalUsage); sErr != nil {
			if errors.Is(sErr, context.Canceled) {
				deleteErr := a.messages.Delete(ctx, summaryMessage.ID)
				return deleteErr
			}
			summaryMessage.AddFinish(message.FinishReasonError, "Summarization Error", sErr.Error())
			_ = a.messages.Update(ctx, summaryMessage)
			return sErr
		}
	}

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
		slog.Error("Failed to recompute post-summary token counters", "error", postErr)
		currentSession.CompletionTokens = summaryCompletionTokens(usage, summaryMessage)
		currentSession.PromptTokens = 0
		currentSession.ContextTokens = 0
	}
	_, err = a.sessions.Save(genCtx, currentSession)
	if err != nil {
		return err
	}

	a.activeRequests.Del(sessionID)
	cancel()

	queuedMessages, ok := a.messageQueue.Get(sessionID)
	admlog.Emit(slog.LevelInfo, "context.compact", "context.compact.end", "Context compaction finished", map[string]any{"tokens_before": beforeTokens, "tokens_after": currentSession.ContextTokens, "tiers": 2, "recent_kept": len(recentMsgs), "old_compressed": len(oldMsgs), "summary_chars": len(summaryMessage.Content().String()), "anchors_chars": 0, "facts_chars": 0, "estimate_scale": 1}, admlog.TraceFromContext(ctx).With("session", sessionID))
	if !ok || len(queuedMessages) == 0 {
		return nil
	}
	firstQueuedMessage := queuedMessages[0]
	a.messageQueue.Set(sessionID, queuedMessages[1:])
	handedOff = true
	detachedCtx := context.WithoutCancel(ctx)
	go func() {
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

func outlierMessageTokens(cw, fixedOverhead int64) int64 {
	threshold := compactionTargetBudget(cw, fixedOverhead) / 4
	if floor := int64(deriveToolResultMaxTokens(cw)) * 2; threshold < floor {
		threshold = floor
	}
	return threshold
}

func (a *sessionAgent) truncateOversizedKeptMessages(ctx context.Context, sessionID string, msgs []message.Message, tokens, cw, fixedOverhead int64) ([]message.Message, int64) {
	if cw <= 0 || len(msgs) == 0 || tokens <= compactionTargetBudget(cw, fixedOverhead) {
		return msgs, tokens
	}
	threshold := outlierMessageTokens(cw, fixedOverhead)
	textCap := int64(deriveToolResultMaxTokens(cw))
	for i := range msgs {
		m := &msgs[i]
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

func (a *sessionAgent) clampContextUnderLimit(ctx context.Context, msgs []message.Message, tokens int64, sessionID string, cw, fixedOverhead int64) ([]message.Message, int64) {
	if cw <= 0 {
		return msgs, tokens
	}
	limit := compactionTargetBudget(cw, fixedOverhead)
	margin := fixedOverhead / 20
	if margin < 1024 {
		margin = 1024
	}
	limit -= margin
	if limit <= 0 {
		limit = contextLimit(cw) / 4
	}
	if tokens < limit {
		return msgs, tokens
	}
	for tokens >= limit {
		dropIdx, dropEnd := -1, -1
		for i := 1; i < len(msgs); {
			if msgs[i].Role == message.User {
				i++
				continue
			}
			end := messageGroupEnd(msgs, i)
			if end >= len(msgs)-1 {
				break
			}
			dropIdx, dropEnd = i, end
			break
		}
		if dropIdx == -1 {
			slog.Warn("Agent: context above clamp threshold with no droppable messages; relying on pre-send guard",
				"session", sessionID, "tokens", tokens, "limit", limit)
			break
		}
		dropped := msgs[dropIdx : dropEnd+1]
		ids := make([]string, 0, len(dropped))
		for _, m := range dropped {
			if a.ctxMgr != nil {
				a.ctxMgr.ArchiveOriginal(sessionID, m.ID, railctx.ArchiveText(m))
			}
			ids = append(ids, m.ID)
		}
		if mErr := a.messages.MarkCompressedBatch(ctx, ids); mErr != nil {
			slog.Error("Agent: failed to mark clamped message group", "ids", ids, "error", mErr)
			break
		}
		for _, m := range dropped {
			tokens -= messageTokenCount(m)
		}
		msgs = append(msgs[:dropIdx], msgs[dropEnd+1:]...)
	}
	return msgs, tokens
}

func (a *sessionAgent) summarizeInto(
	ctx context.Context,
	summaryMessage *message.Message,
	subset []message.Message,
	ratio float64,
	maxTokens int,
	systemPrompt string,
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
	llmMsgs := fantasyMessagesToLLM(aiMsgs, false)
	stepMessages := make([]llm.Message, 0, len(llmMsgs)+2)
	systemText := systemPrompt
	if systemText == "" {
		systemText = string(summaryPrompt)
	}
	if systemPromptPrefix != "" {
		systemText = systemPromptPrefix + "\n\n" + systemText
	}
	stepMessages = append(stepMessages, llm.Message{Role: llm.RoleSystem, RawText: systemText})
	stepMessages = append(stepMessages, llmMsgs...)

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
		Model:           largeModel.ModelCfg.Model,
		Messages:        stepMessages,
		MaxTokens:       &summaryTarget,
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
		slog.Warn("Agent: summarizer cannot disable reasoning; retrying without the parameter",
			"session", summaryMessage.SessionID, "error", err)
		req.ReasoningEffort = ""
		err = client.Stream(ctx, req, handlers)
	}
	return err
}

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
	text := strings.TrimPrefix(call.Prompt, summarizeResumeNote+"\n\n")
	if siStart := strings.Index(text, "<system_info>"); siStart >= 0 {
		if siEnd := strings.Index(text[siStart:], "</system_info>"); siEnd >= 0 {
			text = strings.TrimSpace(text[:siStart] + text[siStart+siEnd+len("</system_info>"):])
		}
	}
	parts := []message.ContentPart{message.TextContent{Text: text}}
	var attachmentParts []message.ContentPart
	for _, attachment := range call.Attachments {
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

func (a *sessionAgent) compressToolResult(ctx context.Context, content string) (string, error) {
	largeModel := a.model.Get()
	client := largeModel.Client
	if client == nil {
		return "", fmt.Errorf("llm: model client is nil; cannot compress tool result")
	}
	ctx, cancel := context.WithTimeout(ctx, toolResultCompressionTimeout)
	defer cancel()
	maxTokens := deriveToolResultMaxTokens(largeModel.ModelInfo.ContextWindow)
	maxTokens64 := int64(maxTokens)

	head, tail, signal, bulk := splitToolOutputStructurally(content)
	if len(bulk) == 0 {
		return content, nil
	}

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
		Thinking:  &llm.Thinking{Type: string(config.ThinkingDisabled)},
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
	if !compressionReduces(content, assembled) {
		return "", nil
	}
	return assembled, nil
}

func compressionReduces(original, compressed string) bool {
	if compressed == "" {
		return false
	}
	return tokencount.Count(compressed)*100 < tokencount.Count(original)*toolCompressionMinGainPct
}

const toolCompressionMinGainPct = 90

const toolResultCompressionTimeout = 90 * time.Second

const (
	toolResultKeepHeadLines  = 25
	toolResultKeepTailLines  = 25
	toolResultMaxSignalLines = 50
)

var toolResultSignalMarkers = []string{
	"error", "errors", "warning", "warn", "panic", "fatal", "exception",
	"traceback", "stack trace", "stacktrace", "assert", "assertion",
	"failed", "failure", "undefined", "unresolved", "not found",
	"denied", "timeout", "timed out", "abort", "crash", "cannot",
}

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
			continue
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

const carriedSummaryHeading = "## 更早摘要（历史记录，原文保留）"

func demoteCarriedHeadings(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			lines[i] = "#" + line
		}
	}
	return strings.Join(lines, "\n")
}

func carryForwardSummaries(prevSummaries []message.Message, maxTokens int64) string {
	parts := make([]string, 0, len(prevSummaries))
	for _, m := range prevSummaries {
		if t := strings.TrimSpace(railctx.StripFactBlock(railctx.StripAnchorBlock(m.Content().Text))); t != "" {
			parts = append(parts, demoteCarriedHeadings(t))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	joined := strings.Join(parts, "\n\n---\n\n")
	if approxTokenCount(joined) <= maxTokens {
		return carriedSummaryHeading + "\n\n" + joined
	}
	return carriedSummaryHeading + "\n\n…[earliest summary content trimmed; the full text remains recallable from archived history]…\n" +
		truncateToTokensKeepTail(joined, maxTokens)
}

func truncateToTokens(s string, maxTokens int64) string {
	return tokencount.Truncate(s, maxTokens)
}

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
		history = append(history, fantasy.NewUserMessage(
			fmt.Sprintf(
				"<system_reminder>%s</system_reminder>",
				`This is a reminder to keep your task list in step with reality. DO NOT mention this reminder to the user explicitly because you are using a todo list and they are already aware.
If you are working on tasks that would benefit from a todo list, use the "todos" tool and write the full list back the moment an item's work is actually done - do not batch the updates for the end of the turn.
If not, please feel free to ignore this message.`,
			),
		))
	}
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
		if m.Role == message.Assistant && len(m.ToolCalls()) == 0 && m.Content().Text == "" && m.ReasoningContent().String() == "" {
			continue
		}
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
		for i := range aiMsgs {
			if aiMsgs[i].Role == fantasy.MessageRoleUser {
				aiMsgs[i].Content = filterFileParts(aiMsgs[i].Content)
			}
		}
		history = append(history, aiMsgs...)
	}

	return history, nil
}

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
			kept := make([]message.Message, 0, len(msgs))
			kept = append(kept, msgs[summaryMsgIndex])
			kept = append(kept, msgs[:summaryMsgIndex]...)
			kept = append(kept, msgs[summaryMsgIndex+1:]...)
			msgs = kept
			a.ctxMgr.AnchorsFor(session.ID).Merge(railctx.ParseAnchorsFromText(msgs[0].Content().Text))
			a.ctxMgr.FactsFor(session.ID).MergeFromText(msgs[0].Content().Text)
			a.ctxMgr.SetLiveSummary(session.ID, msgs[0].Content().Text)
			msgs[0].Role = message.User
		}
	}
	return msgs, all, nil
}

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

func (a *sessionAgent) GenerateTitle(ctx context.Context, sessionID string, userPrompt string) {
	if userPrompt == "" {
		return
	}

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
		return
	}

	title := strings.ReplaceAll(titleText.String(), "\n", " ")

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

	modelConfig := model.ModelInfo
	cost := modelConfig.CostPer1MInCached/1e6*float64(totalUsage.CacheCreationTokens) +
		modelConfig.CostPer1MOutCached/1e6*float64(totalUsage.CacheReadTokens) +
		modelConfig.CostPer1MIn/1e6*float64(totalUsage.InputTokens) +
		modelConfig.CostPer1MOut/1e6*float64(totalUsage.OutputTokens)

	if model.FlatRate {
		cost = 0
	}

	promptTokens := totalUsage.InputTokens + totalUsage.CacheCreationTokens
	completionTokens := totalUsage.OutputTokens

	saveErr := a.sessions.UpdateTitleAndUsage(ctx, sessionID, title, promptTokens, completionTokens, cost)
	if saveErr != nil {
		slog.Error("Failed to save session title and usage", "error", saveErr)
		return
	}
	titleSaved = true
}

func (a *sessionAgent) openrouterCost(_ fantasy.ProviderMetadata) *float64 {
	return nil
}

type turnUsageDelta struct {
	promptTokens     int64
	completionTokens int64
	cost             float64
}

func usageCost(model Model, usage fantasy.Usage) float64 {
	modelConfig := model.ModelInfo
	return modelConfig.CostPer1MInCached/1e6*float64(usage.CacheCreationTokens) +
		modelConfig.CostPer1MOutCached/1e6*float64(usage.CacheReadTokens) +
		modelConfig.CostPer1MIn/1e6*float64(usage.InputTokens) +
		modelConfig.CostPer1MOut/1e6*float64(usage.OutputTokens)
}

func effectiveUsageCost(model Model, usage fantasy.Usage, overrideCost *float64, estimated bool) float64 {
	if estimated {
		return 0
	}
	cost := usageCost(model, usage)
	if overrideCost != nil {
		cost = *overrideCost
	}
	if model.FlatRate {
		cost = 0
	}
	return cost
}

func (a *sessionAgent) updateSessionUsage(model Model, session *session.Session, usage fantasy.Usage, overrideCost *float64, estimated bool) {
	session.EstimatedUsage = estimated

	if !estimated {
		a.eventTokensUsed(session.ID, model, usage, usageCost(model, usage))
	}

	session.Cost += effectiveUsageCost(model, usage, overrideCost, estimated)
	updateSessionTokenCounters(session, usage)
}

func (a *sessionAgent) applyTurnStepUsage(sessionID string, model Model, currentSession *session.Session, usage fantasy.Usage, overrideCost *float64, estimated bool, turn *turnUsageDelta) {
	currentSession.EstimatedUsage = estimated
	if !estimated {
		a.eventTokensUsed(sessionID, model, usage, usageCost(model, usage))
	}
	if usage.OutputTokens != 0 {
		turn.completionTokens += usage.OutputTokens
	}
	if promptTokens := usage.InputTokens + usage.CacheReadTokens; promptTokens != 0 {
		turn.promptTokens += promptTokens
	}
	turn.cost += effectiveUsageCost(model, usage, overrideCost, estimated)
	currentSession.Cost += turn.cost
	currentSession.PromptTokens += turn.promptTokens
	currentSession.CompletionTokens += turn.completionTokens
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

func (a *sessionAgent) estimatePostSummarizePromptTokens(sessionID string, postHistoryTokens, toolSchemaTok int64) int64 {
	base := postHistoryTokens +
		toolSchemaTok +
		approxTokenCount(a.systemPrompt.Get()) +
		approxTokenCount(a.systemPromptPrefix.Get()) +
		a.projectMemoryTokens()
	return int64(float64(base) * a.estimateScaleFor(sessionID))
}

const (
	minEstimateScale = 1.02
	maxEstimateScale = 1.6
)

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

func (a *sessionAgent) projectMemoryTokens() int64 {
	if a.ctxMgr == nil {
		return 0
	}
	return approxTokenCount(a.ctxMgr.ProjectRender())
}

func (a *sessionAgent) fixedRequestOverhead() int64 {
	return toolSchemaTokens(buildLLMTools(a.tools.Copy())) +
		approxTokenCount(a.systemPrompt.Get()) +
		approxTokenCount(a.systemPromptPrefix.Get()) +
		a.projectMemoryTokens()
}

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
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()

	if cancel, ok := a.activeRequests.Get(sessionID); ok && cancel != nil {
		slog.Debug("Request cancellation initiated", "session_id", sessionID)
		cancel()
	}

	if cancel, ok := a.activeRequests.Get(sessionID + "-summarize"); ok && cancel != nil {
		slog.Debug("Summarize cancellation initiated", "session_id", sessionID)
		cancel()
	}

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
		a.Cancel(key)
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

func (a *sessionAgent) IsSessionActive(sessionID string) bool {
	if _, ok := a.activeRequests.Get(sessionID); ok {
		return true
	}
	n, ok := a.acceptedRuns.Get(sessionID)
	return ok && n > 0
}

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
			continue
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
	a.tools.SetSlice(withRecallTool(tools, a.ctxMgr))
}

func (a *sessionAgent) SetSystemPrompt(systemPrompt string) {
	a.systemPrompt.Set(systemPrompt)
}

func (a *sessionAgent) Model() Model {
	return a.model.Get()
}

func (a *sessionAgent) Close() {
	if a.ctxMgr == nil {
		return
	}
	if err := a.ctxMgr.Close(); err != nil {
		slog.Error("Agent: failed to close rail3 store", "error", err)
	}
}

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

func buildEarlySummaryPrompt() string {
	return "把上面的早期对话压缩成「早期历史要点」。只输出一个小节，使用标题 `## 早期历史要点（已强压缩）`，" +
		"其下用要点逐行保留后续接手仍可能用到的长期信息（目标与硬约束、已确认的决策、关键路径与命令、报错原文、已确认的死路）。" +
		"不要输出六节摘要（六节摘要由后续的近期历史单独生成），不要新增其他小节，也不要写开场白；路径、命令、报错原文必须逐字保留。"
}

func ancientTierPrompts(hasRecentTier bool, todos []session.Todo) (systemPrompt, userPrompt string) {
	if hasRecentTier {
		return string(earlySummaryPrompt),
			buildEarlySummaryPrompt() + "\n\nThis is the OLDEST conversation history. Compress aggressively into the single early-history section: keep only durable goals, constraints and decisions, exact paths and commands, verbatim error text, dead ends, and next steps still relevant. Drop scaffolding, narration, and recent details."
	}
	return string(summaryPrompt),
		buildSummaryPrompt(todos) + "\n\nThis is the OLDEST conversation history. Compress aggressively: keep only what the six sections ask for — exact paths and commands, verbatim error text, files changed, dead ends, and the next step. Drop scaffolding and redundant detail."
}

func recentTierPrompts(todos []session.Todo) (systemPrompt, userPrompt string) {
	return string(summaryPrompt),
		buildSummaryPrompt(todos) + "\n\nThis is the MORE RECENT history, just before the current turn. Compress lightly: preserve specifics the agent needs to continue — exact file paths, commands, error text, identifiers, pending steps, and the last action it was performing."
}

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
		sb.WriteRune('"')
	}
	out := strings.TrimRight(sb.String(), " \t\r\n")
	if strings.HasSuffix(out, ",") {
		out = out[:len(out)-1]
	} else if strings.HasSuffix(out, ",}") {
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
