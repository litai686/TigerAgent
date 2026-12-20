package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/agent/notify"
	"github.com/tigerAgent/tigerAgent/internal/agent/prompt"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/config"
	railctx "github.com/tigerAgent/tigerAgent/internal/context"
	"github.com/tigerAgent/tigerAgent/internal/filetracker"
	"github.com/tigerAgent/tigerAgent/internal/history"
	"github.com/tigerAgent/tigerAgent/internal/hooks"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/permission"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
	"github.com/tigerAgent/tigerAgent/internal/session"
	"github.com/tigerAgent/tigerAgent/internal/shell"
	"github.com/tigerAgent/tigerAgent/internal/skills"
	"github.com/tigerAgent/tigerAgent/internal/undo"
	"github.com/tigerAgent/tigerAgent/internal/vision"
	"golang.org/x/sync/errgroup"

	"github.com/qjebbs/go-jsons"
)

// Coordinator errors.
var (
	errCoderAgentNotConfigured          = errors.New("coder agent not configured")
	errModelProviderNotConfigured       = errors.New("model provider not configured")
	errActiveModelNotSelected           = errors.New("active model not selected")
	errActiveModelProviderNotConfigured = errors.New("active model provider not configured")
	errActiveModelNotFound              = errors.New("active model not found in provider config")
	errActiveModelUnavailable           = errors.New("active model is temporarily unavailable (no backend available)")
)

// OpenCode models that user Anthropic Messages API instead of Chat Completions.
var opencodeMessagesModels = map[string]bool{
	"qwen3.7-max": true,
}

type Coordinator interface {
	// INFO: (kujtim) this is not used yet we will use this when we have multiple agents
	// SetMainAgent(string)
	Run(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error)
	// RunAccepted runs a call that was already accepted via
	// BeginAccepted on the fire-and-forget dispatch path. The handle is
	// the only carrier of accept-state across the backend.runAgent /
	// Coordinator / sessionAgent.Run layers: it reaches
	// sessionAgent.Run as SessionAgentCall.Accepted, where it is
	// consumed under dispatchMu once the accepted -> (cancel-on-entry |
	// queued | active) transition is chosen.
	RunAccepted(ctx context.Context, accept *AcceptedRun, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error)
	BeginAccepted(sessionID string) *AcceptedRun
	Cancel(sessionID string)
	CancelAll()
	IsSessionBusy(sessionID string) bool
	IsSessionActive(sessionID string) bool
	IsBusy() bool
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []string
	ClearQueue(sessionID string)
	Summarize(context.Context, string) error
	// Undo rolls back an agent turn: it restores the working tree to that
	// turn's pre-turn state and deletes the database rows the turn produced
	// (messages + file-history versions). An empty anchor means the most
	// recent turn; a non-empty anchor rolls back that turn and every turn
	// after it (the desktop per-round undo button).
	Undo(ctx context.Context, sessionID, anchor string) error
	// PurgeUndoData removes every undo checkpoint and git ref for a session.
	PurgeUndoData(sessionID string)
	Model() Model
	UpdateModels(ctx context.Context) error
	GenerateTitle(ctx context.Context, sessionID, prompt string)
	// Close releases resources owned by the coordinator's agents (today the
	// durable Rail 3 archive stores). Call once at teardown, after CancelAll
	// and after in-flight runs have drained.
	Close()
}

// ProjectMemoryStore exposes the cross-session project memory tier ("Rail
// 0.5") to the API layer. It is a separate interface on purpose: the desktop
// project-memory editor is the only caller, and test doubles of Coordinator do
// not need to model memory.
type ProjectMemoryStore interface {
	// ProjectMemory returns the anchors a later compaction would merge into.
	ProjectMemory() []railctx.Anchor
	// SetProjectMemory replaces them and persists the result. Only durable
	// kinds (constraint / decision) survive.
	SetProjectMemory([]railctx.Anchor) error
}

// Undo errors.
var (
	// ErrUndoUnavailable means the coordinator has no snapshotter wired.
	ErrUndoUnavailable = errors.New("undo is unavailable")
	// ErrUndoConcurrentSession means a run is still in flight in the same
	// working directory, so restoring the previous turn's checkpoint would
	// also revert that run's file changes (the restore is whole-worktree).
	ErrUndoConcurrentSession = errors.New("undo is unavailable while an agent run is in progress in this working directory; wait for it to finish and retry")
	// ErrNothingToUndo means there is genuinely no previous turn to roll
	// back (the session has no messages at all).
	ErrNothingToUndo = errors.New("nothing to undo: this session has no previous turn to roll back")
)

type coordinator struct {
	cfg         *config.ConfigStore
	sessions    session.Service
	messages    message.Service
	permissions permission.Service
	history     history.Service
	filetracker filetracker.Service
	// shellOwnerID identifies this workspace's jobs in the process-wide
	// background shell manager. Runs carry it in their context so bash/job_*
	// only resolve jobs owned by this workspace while quotas stay process-wide.
	shellOwnerID string
	notify       pubsub.Publisher[notify.Notification]
	runComplete  pubsub.Publisher[notify.RunComplete]
	snapshotter  *undo.Snapshotter
	// projectStore is shared by the top-level and task agents so concurrent
	// compactions cannot overwrite each other's project_memory.json updates.
	projectStore *railctx.ProjectStore

	// contextHashes maps the read identity of every file the system prompt
	// injects in full to its content hash. The write guard treats those bytes
	// as seen: overwriting a file whose current content still equals what the
	// prompt carried destroys nothing the model has not seen.
	contextHashes map[string]string

	currentAgent SessionAgent
	agents       map[string]SessionAgent

	// builtAgents tracks every SessionAgent this coordinator constructed
	// (the coder agent and task sub-agents), so Close can release each
	// agent's rail3.db handle. closed marks that Close already ran: agents
	// built after that (buildTools runs async in readyWg and can outlive a
	// fast workspace teardown) are closed immediately on registration
	// instead of leaking their store. Both guarded by builtAgentsMu.
	builtAgents   []SessionAgent
	builtAgentsMu sync.Mutex
	closed        bool

	// Skills discovery results (session-start snapshot).
	allSkills    []*skills.Skill // Pre-filter: all discovered after dedup.
	activeSkills []*skills.Skill // Post-filter: active skills only.
	skillTracker *skills.Tracker

	// taskTool caches the `agent` sub-agent tool across buildTools calls.
	// Building it constructs a whole task SessionAgent (rail3.db handle,
	// context manager), which dominated the per-run UpdateModels rebuild.
	// The cache is invalidated by the config revision: any published config
	// snapshot (model change, skills reload, /config/set) rebuilds it.
	// taskAgent is the agent behind the cached tool, so a rebuild can retire
	// the previous one instead of keeping every revision's agent alive until
	// the workspace closes. taskToolBuildMu serializes builds: buildTools runs
	// on every turn and concurrent sessions can miss the revision cache
	// together, which without it would build (and retire) two sub-agents for
	// the same revision.
	taskToolMu      sync.Mutex
	taskTool        fantasy.AgentTool
	taskAgent       *taskToolAgent
	taskToolRev     uint64
	taskToolBuilt   bool
	taskToolBuildMu sync.Mutex

	// apiKeyRefreshMu serializes refreshApiKeyTemplate's read-modify-write
	// of the shared provider config so concurrent 401 retries cannot lose
	// each other's update.
	apiKeyRefreshMu sync.Mutex

	readyWg errgroup.Group

	// prefixWarnOnce makes the "prefix over budget" warning fire once per
	// coordinator instead of once per run: every run waits on readyWg and the
	// prefix is fixed for the lifetime of the built agent, so repeating it
	// would only spam the log.
	prefixWarnOnce sync.Once
}

// CoordinatorOption configures a coordinator built by NewCoordinator.
type CoordinatorOption func(*coordinator)

// WithBackgroundShellOwner binds the coordinator's agent runs to the given
// workspace ownership token for background shell jobs. Runs carry it in their
// context so bash/job_output/job_kill only resolve jobs owned by this
// workspace. Empty leaves the legacy ownerless scope.
func WithBackgroundShellOwner(ownerID string) CoordinatorOption {
	return func(c *coordinator) { c.shellOwnerID = ownerID }
}

func NewCoordinator(
	ctx context.Context,
	cfg *config.ConfigStore,
	sessions session.Service,
	messages message.Service,
	permissions permission.Service,
	history history.Service,
	filetracker filetracker.Service,
	notify pubsub.Publisher[notify.Notification],
	runComplete pubsub.Publisher[notify.RunComplete],
	skillsMgr *skills.Manager,
	options ...CoordinatorOption,
) (Coordinator, error) {
	// Skills are pre-discovered by the caller (see app.New /
	// backend.CreateWorkspace) and passed in via the manager. If no
	// manager was provided (legacy callers), fall back to an in-line
	// discovery so the coordinator still works.
	var allSkills, activeSkills []*skills.Skill
	if skillsMgr != nil {
		allSkills = skillsMgr.AllSkills()
		activeSkills = skillsMgr.ActiveSkills()
	} else {
		allSkills, activeSkills = discoverSkills(cfg)
	}
	skillTracker := skills.NewTracker(activeSkills)

	c := &coordinator{
		cfg:          cfg,
		sessions:     sessions,
		messages:     messages,
		permissions:  permissions,
		history:      history,
		filetracker:  filetracker,
		notify:       notify,
		runComplete:  runComplete,
		projectStore: railctx.NewProjectStore(cfg.Config().Options.DataDirectory),
		agents:       make(map[string]SessionAgent),
		allSkills:    allSkills,
		activeSkills: activeSkills,
		skillTracker: skillTracker,
	}
	for _, opt := range options {
		if opt != nil {
			opt(c)
		}
	}

	// The snapshotter underpins per-turn undo. Its index lives under the
	// config DataDirectory (outside the repo) so tree restores never disturb
	// it. The retention window (undo_checkpoints) is what bounds how far back
	// cross-turn undo can revert file changes.
	undoDir := filepath.Join(cfg.Config().Options.DataDirectory, "undo")
	c.snapshotter = undo.NewSnapshotter(cfg.WorkingDir(), undoDir, messages, cfg.Config().Options.UndoCheckpoints)

	// Context files are injected in full into the system prompt, so their
	// content is what the model sees; keep the hashes the write guard
	// compares against. See tools.guardWrite.
	c.contextHashes = injectedContextHashes(cfg)

	agentCfg, ok := cfg.Config().Agents[config.AgentCoder]
	if !ok {
		return nil, errCoderAgentNotConfigured
	}

	// TODO: make this dynamic when we support multiple agents
	prompt, err := coderPrompt(
		prompt.WithWorkingDir(c.cfg.WorkingDir()),
		// Reuse the workspace skill discovery instead of re-walking the skill
		// directories inside prompt.Build (the task sub-agent gets the same
		// snapshot in agentTool).
		prompt.WithSkillSnapshot(c.activeSkills),
	)
	if err != nil {
		return nil, err
	}

	agent, err := c.buildAgent(ctx, prompt, agentCfg, false)
	if err != nil {
		return nil, err
	}
	c.currentAgent = agent
	c.agents[config.AgentCoder] = agent
	return c, nil
}

// Run implements Coordinator.
func (c *coordinator) Run(ctx context.Context, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.run(ctx, nil, sessionID, prompt, attachments...)
}

// RunAccepted implements Coordinator.
func (c *coordinator) RunAccepted(ctx context.Context, accept *AcceptedRun, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.run(ctx, accept, sessionID, prompt, attachments...)
}

// run is the shared implementation behind Run and RunAccepted. When
// accept is non-nil it is threaded onto the SessionAgentCall as
// Accepted so sessionAgent.Run can consume the accept reservation under
// dispatchMu; when nil (the in-process/local path) no accept tracking
// applies.
func (c *coordinator) run(ctx context.Context, accept *AcceptedRun, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	// Carry the workspace ownership token through every tool call in this
	// run (including sub-agents, which inherit the parent tool ctx).
	ctx = shell.WithOwner(ctx, c.shellOwnerID)
	tReady := time.Now()
	if err := c.readyWg.Wait(); err != nil {
		return nil, err
	}
	slog.Info("coordinator.run: readyWg.Wait done", "elapsed", time.Since(tReady))

	// The system prompt and the tool catalogue are only known once the async
	// build finished, so this is the first point where the fixed prefix can
	// be measured. Warn (never block) when it outgrew prefixBudgetTokens: the
	// request still works, it just eats the work window that compaction is
	// supposed to hand back.
	c.prefixWarnOnce.Do(func() { c.warnIfPrefixOverBudget() })

	// refresh models before each run
	if err := c.UpdateModels(ctx); err != nil {
		return nil, fmt.Errorf("failed to update models: %w", err)
	}

	model := c.currentAgent.Model()

	// 统一附件处理（落盘缓存 + 按主模型能力的双路径图片识别）：
	//   - Content 非空的附件（桌面端图片 base64 / TUI 等）统一落盘缓存；
	//   - 图片附件按模型能力分流：supportsImages=true → 当轮 base64 内联
	//     （wire-only 走 inlineFiles，不落库）；false → 服务端进程内直调
	//     多模态模型识别（hint 取当轮 prompt），描述注入 <system_info>。
	// 全部附件路径注入 system_info 读取引导（文本 → view）。
	var attachHint string
	var inlineFiles []fantasy.FilePart
	if len(attachments) > 0 {
		// 纯文本主模型 + 图片：识别需调 B 模型（有耗时），先发进度提示让前端
		// 显示“正在识别图片…”（复用 thinking 事件通道，前端零改动）。
		if !model.ModelInfo.SupportsImages && hasImageAttachments(attachments) {
			c.notify.Publish(pubsub.CreatedEvent, notify.Notification{
				SessionID: sessionID,
				Type:      notify.TypeAgentThinking,
				Message:   "正在识别图片…",
			})
		}
		dataDir := c.cfg.Config().Options.DataDirectory
		attachments, attachHint, inlineFiles = ingestAttachments(
			ctx, dataDir, sessionID, attachments,
			model.ModelInfo.SupportsImages, prompt,
			func(ctx context.Context, path, hint string) (string, error) {
				return vision.Describe(ctx, c.cfg, path, hint)
			})
		if attachHint != "" {
			prompt = prompt + "\n\n" + attachHint
		}
	}

	providerCfg, ok := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	if !ok {
		return nil, errModelProviderNotConfigured
	}

	// max_output_tokens is INTERNAL: logged with every step (and available to
	// future budget math) but never sent — no request carries max_tokens, so the
	// provider decides how much to generate. The value comes from the model's
	// configured output_tokens or, when unset, is derived from the room the
	// compaction threshold leaves in the window, clamped to the provider's hard
	// ceiling.
	maxTokens := effectiveMaxTokens(model.ModelInfo, c.cfg.Config().Options.MaxSummarizeTokens)

	mergedOptions, temp, topP, topK, freqPenalty, presPenalty := mergeCallOptions(model, providerCfg)

	// Coalesce per-attempt RunComplete payloads so only the final
	// outcome reaches subscribers. Without this, the first attempt's
	// failed RunComplete (unauthorized) would race ahead of the
	// retry's success, and a non-interactive client would exit on the stale error
	// before ever seeing the retry result. Each attempt's
	// SessionAgentCall.OnComplete hook overwrites latest; we publish
	// exactly once after retries resolve, via PublishMustDeliver, so
	// a momentarily-full subscriber buffer can't silently drop the
	// terminal event.
	var (
		completeMu sync.Mutex
		latest     notify.RunComplete
		hasLatest  bool
	)
	// onComplete may be invoked on a different goroutine than the one that
	// reads latest/hasLatest below, so guard the shared state with a mutex
	// rather than relying on the (unspecified) callback threading contract.
	onComplete := func(rc notify.RunComplete) {
		completeMu.Lock()
		latest = rc
		hasLatest = true
		completeMu.Unlock()
	}
	// Propagate the caller-supplied RunID (set via agent.WithRunID
	// at the HTTP boundary in backend.SendMessage) onto the
	// SessionAgentCall so the terminal RunComplete event echoes it
	// back. Both attempts in the retry chain reuse the same RunID;
	// the coalesce closure publishes the final outcome under that
	// same correlator.
	runID := RunIDFromContext(ctx)
	run := func() (*fantasy.AgentResult, error) {
		return c.currentAgent.Run(ctx, SessionAgentCall{
			SessionID:        sessionID,
			RunID:            runID,
			Prompt:           prompt,
			Attachments:      attachments,
			InlineFiles:      inlineFiles,
			MaxOutputTokens:  maxTokens,
			ProviderOptions:  mergedOptions,
			Temperature:      temp,
			TopP:             topP,
			TopK:             topK,
			FrequencyPenalty: freqPenalty,
			PresencePenalty:  presPenalty,
			OnComplete:       onComplete,
			Accepted:         accept,
			// 决策轮规格由 API 边界通过 context 传下（见 decision_ctx.go）；
			// 普通轮为 nil，调用链与参数逐字节不变。
			Decision: decisionSpecFromContext(ctx),
		})
	}
	beforeLoaded := c.skillTracker.LoadedNames()
	var result *fantasy.AgentResult
	originalErr := c.runWithUnauthorizedRetry(ctx, providerCfg, func() error {
		var err error
		result, err = run()
		return err
	})
	logTurnSkillUsage(sessionID, prompt, c.activeSkills, c.skillTracker, beforeLoaded)

	completeMu.Lock()
	gotLatest := hasLatest
	latestComplete := latest
	completeMu.Unlock()
	if gotLatest && c.runComplete != nil {
		c.runComplete.PublishMustDeliver(ctx, pubsub.UpdatedEvent, latestComplete)
		// Signal to the dispatcher (backend.runAgent) that the
		// authoritative terminal RunComplete for this run was already
		// emitted, so it does not publish a duplicate fallback for the
		// error it is about to receive.
		MarkRunCompletePublished(ctx)
	}
	return result, originalErr
}

// effectiveReasoningEffort returns the reasoning effort to apply for provider
// calls. It prefers the user-selected effort when valid, then the model
// default, and finally "medium". The legacy stored values "" and "auto"
// (older ADM frontends offered both) are treated as "not selected" so old
// configs keep working and fall through to the defaults.
func effectiveThinking(model Model) *llm.Thinking {
	cfg := model.ModelCfg.Thinking
	if cfg == nil {
		return nil
	}
	switch cfg.Type {
	case config.ThinkingEnabled, config.ThinkingDisabled:
		return &llm.Thinking{Type: string(cfg.Type)}
	default:
		return nil
	}
}

func effectiveReasoningEffort(model Model) string {
	if !model.ModelInfo.CanReason {
		return ""
	}
	if model.ModelCfg.Thinking != nil && model.ModelCfg.Thinking.Type == config.ThinkingDisabled {
		return ""
	}
	levels := model.ModelInfo.ReasoningLevels
	valid := func(effort string) bool {
		if effort == "" || effort == "auto" {
			return false
		}
		if effort == "none" || effort == "off" {
			return true
		}
		if len(levels) > 0 {
			return slices.Contains(levels, effort)
		}
		// No levels advertised by the model: accept the standard efforts.
		return effort == "low" || effort == "medium" || effort == "high"
	}
	var effort string
	if e := model.ModelCfg.ReasoningEffort; valid(e) {
		effort = e
	} else if e := model.ModelInfo.DefaultReasoningEffort; valid(e) {
		effort = e
	} else if len(levels) > 0 {
		if slices.Contains(levels, "medium") {
			effort = "medium"
		} else {
			effort = levels[0]
		}
	} else {
		// No levels metadata and nothing explicitly selected: omit the parameter
		// and let the provider decide, matching the previous behaviour.
		return ""
	}
	if effort == "off" || effort == "none" {
		if model.ModelCfg.Thinking != nil && model.ModelCfg.Thinking.Type == config.ThinkingEnabled {
			effort = ""
			if e := model.ModelInfo.DefaultReasoningEffort; e != "" && e != "none" && e != "off" {
				effort = e
			} else if len(levels) > 0 {
				if slices.Contains(levels, "medium") {
					effort = "medium"
				} else {
					effort = levels[0]
				}
			} else {
				return ""
			}
		} else if effort == "off" {
			effort = "none"
		}
	}
	// DeepSeek uses "max" as its highest reasoning tier instead of "high".
	if isDeepSeekModel(model) && effort == "high" {
		return "max"
	}
	return effort
}

// isDeepSeekModel reports whether the active model is served by DeepSeek,
// checking provider ID and model ID for the "deepseek" keyword.
func isDeepSeekModel(model Model) bool {
	s := strings.ToLower(model.ModelCfg.Provider + " " + model.ModelInfo.ID)
	return strings.Contains(s, "deepseek")
}

// effectiveMaxTokens returns the model's configured output_tokens, clamped to
// the provider-enforced hard output ceiling (provider_max_output_tokens) so a
// misconfigured value is never rejected by the API. When the model sets none,
// the cap is derived from the room the compaction threshold leaves in the
// window (maxSummarizeTokens, or the window's own ratio when 0): the prompt
// never exceeds the threshold, so the derived value can never exceed what the
// provider accepts. The result is INTERNAL: it is logged with every step and
// never sent as max_tokens, so the provider decides how much to generate.
func effectiveMaxTokens(info config.ModelInfo, maxSummarizeTokens int64) int64 {
	maxTokens := info.DefaultMaxTokens
	if maxTokens <= 0 {
		if cw := info.ContextWindow; cw > 0 {
			limit := maxSummarizeTokens
			if limit <= 0 {
				limit = contextLimit(cw)
			}
			if left := cw - limit; left > 0 {
				maxTokens = left
			}
		}
	}
	if limit := info.MaxOutputTokens; limit > 0 && maxTokens > limit {
		maxTokens = limit
	}
	return maxTokens
}

func getProviderOptions(model Model, providerCfg config.ProviderConfig) fantasy.ProviderOptions {
	options := fantasy.ProviderOptions{}

	cfgOpts := []byte("{}")
	providerCfgOpts := []byte("{}")
	catwalkOpts := []byte("{}")

	if model.ModelCfg.ProviderOptions != nil {
		data, err := json.Marshal(model.ModelCfg.ProviderOptions)
		if err == nil {
			cfgOpts = data
		}
	}

	if providerCfg.ProviderOptions != nil {
		data, err := json.Marshal(providerCfg.ProviderOptions)
		if err == nil {
			providerCfgOpts = data
		}
	}

	if model.ModelInfo.Options.ProviderOptions != nil {
		data, err := json.Marshal(model.ModelInfo.Options.ProviderOptions)
		if err == nil {
			catwalkOpts = data
		}
	}

	readers := []io.Reader{
		bytes.NewReader(catwalkOpts),
		bytes.NewReader(providerCfgOpts),
		bytes.NewReader(cfgOpts),
	}

	got, err := jsons.Merge(readers)
	if err != nil {
		slog.Error("Could not merge call config", "err", err)
		return options
	}

	mergedOptions := make(map[string]any)

	err = json.Unmarshal([]byte(got), &mergedOptions)
	if err != nil {
		slog.Error("Could not create config for call", "err", err)
		return options
	}

	// The fantasy multi-provider framework was removed; tigerAgent now talks
	// directly to its OpenAI-compatible transport (internal/llm). That
	// transport consumes the fields it understands (reasoning_effort,
	// extra_body, etc.) from the per-request struct, not from structured
	// provider options, so we return the generic merged options as an open
	// map. Provider-specific branching (anthropic/bedrock/google/openrouter/
	// vercel/azure) is gone.
	return mergedOptions
}

func mergeCallOptions(model Model, cfg config.ProviderConfig) (fantasy.ProviderOptions, *float64, *float64, *int64, *float64, *float64) {
	modelOptions := getProviderOptions(model, cfg)
	temp := cmp.Or(model.ModelCfg.Temperature, model.ModelInfo.Options.Temperature)
	topP := cmp.Or(model.ModelCfg.TopP, model.ModelInfo.Options.TopP)
	topK := cmp.Or(model.ModelCfg.TopK, model.ModelInfo.Options.TopK)
	freqPenalty := cmp.Or(model.ModelCfg.FrequencyPenalty, model.ModelInfo.Options.FrequencyPenalty)
	presPenalty := cmp.Or(model.ModelCfg.PresencePenalty, model.ModelInfo.Options.PresencePenalty)
	return modelOptions, temp, topP, topK, freqPenalty, presPenalty
}

func (c *coordinator) buildAgent(ctx context.Context, prompt *prompt.Prompt, agent config.Agent, isSubAgent bool) (SessionAgent, error) {
	model, err := c.buildAgentModels(ctx, isSubAgent)
	if err != nil {
		return nil, err
	}

	providerCfg, _ := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	opts := c.cfg.Config().Options
	// The Read category of the fact block is opt-in: wiring the callback is
	// the switch, so a disabled option costs nothing.
	var readFiles func(ctx context.Context, sessionID string) ([]string, error)
	if opts.FactBlockRead && c.filetracker != nil {
		readFiles = c.filetracker.ListReadFiles
	}
	// Project-memory sync is read through a callback, not a captured value:
	// this agent is built once per coordinator and reused by every run and by
	// the manual /summarize path, so a bool snapshot here would ignore
	// options.project_memory_sync until the server restarted. Reading the live
	// store makes /config/set (which reloads it) apply to the next compaction.
	projectMemorySync := func() bool {
		o := c.cfg.Config().Options
		return o.ProjectMemorySync == nil || *o.ProjectMemorySync
	}
	result := NewSessionAgent(SessionAgentOptions{
		Model:                     model,
		SystemPromptPrefix:        cmp.Or(providerCfg.SystemPromptPrefix, ""),
		SystemPrompt:              "",
		IsSubAgent:                isSubAgent,
		DisableNarrativeStopRetry: opts.DisableNarrativeStopRetry,
		MaxNarrativeStopRetries:   opts.MaxNarrativeStopRetries,
		ContextDataDir:            opts.DataDirectory,
		ProjectStore:              c.projectStore,
		FactBlock:                 opts.FactBlock == nil || *opts.FactBlock,
		ProjectMemorySync:         projectMemorySync,
		ReadFiles:                 readFiles,
		MaxSummarizeTokens:        opts.MaxSummarizeTokens,
		WorkingDir:                c.cfg.WorkingDir(),
		NoWriteNudgeAfter:         c.cfg.Config().Options.NoWriteNudgeAfter,
		NoWriteNudge2After:        c.cfg.Config().Options.NoWriteNudge2After,
		NoWriteHardStopAfter:      c.cfg.Config().Options.NoWriteHardStopAfter,
		NoWriteTimeBudget:         time.Duration(c.cfg.Config().Options.NoWriteTimeBudgetMS) * time.Millisecond,
		JobWaitTimeBudget:         time.Duration(c.cfg.Config().Options.JobWaitTimeBudgetMS) * time.Millisecond,
		// LLM query expansion (no-embedding recall) is wired on
		// unconditionally: this is a local-model agent with no per-call
		// cost, and the goal is to keep recall accurate as history grows
		// inside a fixed context window. The active model is used for the
		// expansion side-task; the expander degrades to the original query
		// on any error, so it can never reduce recall.
		Expander:    railctx.NewLLMExpander(newExpanderCompletion(model.Client, model.ModelInfo.ID, effectiveThinking(model))),
		IsYolo:      c.permissions.SkipRequests(),
		Sessions:    c.sessions,
		Messages:    c.messages,
		Tools:       nil,
		Notify:      c.notify,
		RunComplete: c.runComplete,
	})

	// Register for teardown: Close releases each built agent's rail3.db
	// handle (the store is opened in NewSessionAgent via the context
	// manager). If Close already ran — the async buildTools path can build
	// the task sub-agent after a fast workspace teardown — release the
	// store right now instead of leaking it; the agent itself keeps working
	// in-memory for the (already dead) coordinator.
	c.builtAgentsMu.Lock()
	if c.closed {
		c.builtAgentsMu.Unlock()
		result.Close()
	} else {
		c.builtAgents = append(c.builtAgents, result)
		c.builtAgentsMu.Unlock()
	}

	c.readyWg.Go(func() error {
		systemPrompt, err := prompt.Build(ctx, model.ModelCfg.Provider, model.ModelCfg.Model, c.cfg)
		if err != nil {
			return err
		}
		result.SetSystemPrompt(systemPrompt)
		return nil
	})

	c.readyWg.Go(func() error {
		tools, err := c.buildTools(ctx, agent, isSubAgent)
		if err != nil {
			return err
		}
		result.SetTools(tools)
		return nil
	})

	return result, nil
}

// injectedContextHashes maps the read identity of each fully injected context
// file to the SHA-256 of the bytes the system prompt carries. The write guard
// uses these hashes instead of a read record: the prompt is what the model
// saw, and identical bytes on disk mean overwriting them destroys nothing.
func injectedContextHashes(store *config.ConfigStore) map[string]string {
	files := prompt.InjectedContextFiles(store)
	if len(files) == 0 {
		return nil
	}
	hashes := make(map[string]string, len(files))
	for _, file := range files {
		sum := sha256.Sum256([]byte(file.Content))
		hashes[filetracker.ReadKey(file.Path)] = hex.EncodeToString(sum[:])
	}
	return hashes
}

// newExpanderCompletion returns a CompletionFunc that asks the given local
// model for short text (used by Rail 3 LLM query expansion). The call is
// deliberately cheap and deterministic: a low token cap and a cool temperature
// keep the per-step recall overhead small. Local models have no per-call cost,
// so the expander is wired on unconditionally to keep recall accurate as
// history grows inside a fixed context window.
func newExpanderCompletion(client llm.ModelRunner, modelID string, thinkingModes ...*llm.Thinking) railctx.CompletionFunc {
	maxTok := int64(256)
	temp := 0.2
	var thinking *llm.Thinking
	if len(thinkingModes) > 0 {
		thinking = thinkingModes[0]
	}
	return func(ctx context.Context, prompt string) (string, error) {
		var sb strings.Builder
		req := &llm.Request{
			Model:       modelID,
			Messages:    []llm.Message{{Role: llm.RoleUser, RawText: prompt}},
			MaxTokens:   &maxTok,
			Temperature: &temp,
			Thinking:    thinking,
		}
		err := client.Stream(ctx, req, llm.Handlers{
			TextDelta: func(_ string, text string) error {
				sb.WriteString(text)
				return nil
			},
		})
		if err != nil {
			return "", err
		}
		return sb.String(), nil
	}
}

// supportsImageViewing reports whether the active model can look at images on
// its own. When it cannot, the view tool describes images through the vision
// bridge instead of returning raw image bytes.
func supportsImageViewing(cfg *config.ConfigStore) bool {
	if cfg == nil {
		return false
	}
	info := cfg.Config().ActiveModelInfo()
	return info != nil && info.SupportsImages
}

// visionDescriber adapts the vision bridge to the view tool's ImageDescriber,
// so images read by view honour the configured agent_vision_model.
func visionDescriber(cfg *config.ConfigStore) tools.ImageDescriber {
	return func(ctx context.Context, imagePath, hint string) (string, error) {
		return vision.Describe(ctx, cfg, imagePath, hint)
	}
}

func (c *coordinator) buildTools(ctx context.Context, agent config.Agent, isSubAgent bool) ([]fantasy.AgentTool, error) {
	var allTools []fantasy.AgentTool
	if slices.Contains(agent.AllowedTools, AgentToolName) {
		tAgent := time.Now()
		agentTool, err := c.agentTool(ctx)
		slog.Info("buildTools: agentTool done", "elapsed", time.Since(tAgent), "error", err)
		if err != nil {
			return nil, err
		}
		allTools = append(allTools, agentTool)
	}

	if slices.Contains(agent.AllowedTools, tools.AgenticFetchToolName) {
		tFetch := time.Now()
		agenticFetchTool, err := c.agenticFetchTool(ctx, nil)
		slog.Info("buildTools: agenticFetchTool done", "elapsed", time.Since(tFetch), "error", err)
		if err != nil {
			return nil, err
		}
		allTools = append(allTools, agenticFetchTool)
	}

	// Get the model name for the agent
	modelID := ""
	if modelInfo := c.cfg.Config().ActiveModelInfo(); modelInfo != nil {
		modelID = modelInfo.ID
	}

	logFile := config.GlobalLogPath()

	// Build hook runner if PreToolUse hooks are configured.
	var hookRunner *hooks.Runner
	if preToolHooks := c.cfg.Config().Hooks[hooks.EventPreToolUse]; len(preToolHooks) > 0 {
		hookRunner = hooks.NewRunner(preToolHooks, c.cfg.WorkingDir(), c.cfg.WorkingDir())
	}

	// Files the system prompt injects in full are content the model has seen;
	// the write guard may overwrite them when their bytes are unchanged.
	var injectedHash func(path string) (string, bool)
	if len(c.contextHashes) > 0 {
		injectedHash = func(path string) (string, bool) {
			hash, ok := c.contextHashes[filetracker.ReadKey(path)]
			return hash, ok
		}
	}

	allTools = append(
		allTools,
		tools.NewBashTool(c.permissions, c.cfg.WorkingDir(), c.cfg.Config().Options.Attribution, modelID, c.cfg.Config().Options.BashAllowAll, c.filetracker),
		tools.NewTigerAgentInfoTool(c.cfg, c.allSkills, c.activeSkills, c.skillTracker),
		tools.NewTigerAgentLogsTool(logFile),
		tools.NewJobOutputTool(),
		tools.NewJobKillTool(),
		tools.NewDownloadTool(c.permissions, c.cfg.WorkingDir(), nil),
		tools.NewEditTool(c.permissions, c.history, c.filetracker, c.cfg.WorkingDir()),
		tools.NewMultiEditTool(c.permissions, c.history, c.filetracker, c.cfg.WorkingDir()),
		tools.NewFetchTool(c.permissions, c.cfg.WorkingDir(), nil),
		tools.NewWebSearchTool(nil),
		tools.NewGlobTool(c.cfg.WorkingDir(), c.cfg.Config().Tools.Glob),
		tools.NewGrepTool(c.cfg.WorkingDir(), c.cfg.Config().Tools.Grep),
		tools.NewLsTool(c.permissions, c.cfg.WorkingDir(), c.cfg.Config().Tools.Ls),
		tools.NewSourcegraphTool(nil),
		tools.NewTodosTool(c.sessions),
		tools.NewViewTool(
			c.permissions, c.filetracker, c.skillTracker, c.cfg.WorkingDir(),
			supportsImageViewing(c.cfg), visionDescriber(c.cfg),
			c.cfg.Config().Options.SkillsPaths...,
		),
		tools.NewWriteTool(c.permissions, c.history, c.filetracker, c.cfg.WorkingDir(), injectedHash),
	)

	if c.cfg.Config().BrowserToolsEnabled() {
		allTools = append(allTools, tools.NewBrowserTool(
			c.cfg,
			c.permissions,
			c.cfg.WorkingDir(),
			supportsImageViewing(c.cfg),
			visionDescriber(c.cfg),
		))
	}

	if len(c.cfg.Config().EnabledMCPNames()) > 0 {
		allTools = append(
			allTools,
			tools.NewListMCPResourcesTool(c.cfg, c.permissions),
			tools.NewReadMCPResourceTool(c.cfg, c.permissions),
		)
	}

	var filteredTools []fantasy.AgentTool
	for _, tool := range allTools {
		if slices.Contains(agent.AllowedTools, tool.Info().Name) {
			filteredTools = append(filteredTools, tool)
		}
	}

	for _, tool := range tools.GetMCPTools(c.permissions, c.cfg, c.cfg.WorkingDir()) {
		if agent.AllowedMCP == nil {
			// No MCP restrictions
			filteredTools = append(filteredTools, tool)
			continue
		}
		if len(agent.AllowedMCP) == 0 {
			// No MCPs allowed
			slog.Debug("No MCPs allowed", "tool", tool.Name(), "agent", agent.Name)
			break
		}

		for mcp, tools := range agent.AllowedMCP {
			if mcp != tool.MCP() {
				continue
			}
			if len(tools) == 0 || slices.Contains(tools, tool.MCPToolName()) {
				filteredTools = append(filteredTools, tool)
				break
			}
			slog.Debug("MCP not allowed", "tool", tool.Name(), "agent", agent.Name)
		}
	}
	slices.SortFunc(filteredTools, func(a, b fantasy.AgentTool) int {
		return strings.Compare(a.Info().Name, b.Info().Name)
	})

	// Wrap tools with hook interception and (top-level only) undo
	// snapshots. Sub-agents (the `agent` task tool, `agentic_fetch`, etc.)
	// run without hook interception to avoid firing the user's hook N times
	// per delegated turn, and without snapshots because the parent's
	// full-tree snapshot already covers their mutations.
	filteredTools = wrapToolsWithHooks(filteredTools, hookRunner, isSubAgent, c.snapshotter)

	return filteredTools, nil
}

// PrefixStats reports the fixed per-request prefix of the main agent: the tool
// catalogue plus the system prompt every wire request carries. It is
// deliberately NOT part of the Coordinator interface — only a caller holding a
// concrete coordinator (the eval harness) needs it, and adding it there would
// force every Coordinator stub to grow an implementation.
func (c *coordinator) PrefixStats() PrefixStats {
	type prefixReporter interface{ PrefixStats() PrefixStats }
	if c.currentAgent == nil {
		return PrefixStats{}
	}
	reporter, ok := c.currentAgent.(prefixReporter)
	if !ok {
		return PrefixStats{}
	}
	return reporter.PrefixStats()
}

// warnIfPrefixOverBudget logs the measured fixed prefix once per coordinator
// when it outgrew prefixBudgetTokens or maxToolCatalogueSize. It never blocks a
// run: the request stays valid, the work window just shrinks.
func (c *coordinator) warnIfPrefixOverBudget() {
	stats := c.PrefixStats()
	if stats.Total() <= prefixBudgetTokens && stats.ToolCount <= maxToolCatalogueSize {
		return
	}
	slog.Warn("Agent: fixed request prefix is over budget",
		"prefix_tokens", stats.Total(),
		"budget_tokens", prefixBudgetTokens,
		"tool_tokens", stats.ToolTokens,
		"sys_tokens", stats.SysTokens,
		"tools", stats.ToolCount,
		"max_tools", maxToolCatalogueSize)
}

// buildAgentModels resolves and builds the single active model used for all
// agent work (generation, summarization, and query expansion).
func (c *coordinator) buildAgentModels(ctx context.Context, isSubAgent bool) (Model, error) {
	activeCfg := c.cfg.Config().ActiveModel
	if activeCfg.Model == "" {
		return Model{}, errActiveModelNotSelected
	}

	providerCfg, ok := c.cfg.Config().Providers.Get(activeCfg.Provider)
	if !ok {
		return Model{}, errActiveModelProviderNotConfigured
	}

	var modelInfo *config.ModelInfo
	for i := range providerCfg.Models {
		m := &providerCfg.Models[i]
		if m.ID == activeCfg.Model {
			modelInfo = m
		}
	}
	if modelInfo == nil {
		return Model{}, errActiveModelNotFound
	}
	// A display model whose backend group is empty (remote pool fetch failed
	// and no fallback exists) must not be selected: the runner would only
	// fail with "model pool empty" at request time.
	if modelInfo.Disabled {
		return Model{}, errActiveModelUnavailable
	}

	modelID := activeCfg.Model
	if activeCfg.Provider == "openrouter" && isExactoSupported(modelID) {
		modelID += ":exacto"
	}

	// Display models backed by the remote backend pool pick one sticky
	// backend per client (random first pick, switched only after a request
	// fails) and never use a plain client, so their provider has no base_url
	// by design. Locally configured models build the plain client here, and
	// must specify base_url.
	if modelInfo.BackendPool != nil {
		model := Model{
			Client:    config.NewRoundRobinRunner(*modelInfo, c.llmClientOpts(providerCfg)...),
			ModelInfo: *modelInfo,
			ModelCfg:  activeCfg,
			FlatRate:  providerCfg.FlatRate,
		}
		return model, nil
	}
	client, err := c.newLLMClient(providerCfg, activeCfg)
	if err != nil {
		return Model{}, err
	}
	model := Model{
		Client:    client,
		ModelInfo: *modelInfo,
		ModelCfg:  activeCfg,
		FlatRate:  providerCfg.FlatRate,
	}
	return model, nil
}

// newLLMClient builds the config-driven, OpenAI-compatible client used by the
// Phase 1 agentic loop. It speaks the standard /chat/completions protocol and
// is not tied to any vendor SDK. For non-OpenAI-compatible providers the caller
// should fall back to the fantasy.LanguageModel path.
func (c *coordinator) newLLMClient(providerCfg config.ProviderConfig, modelCfg config.SelectedModel) (*llm.Client, error) {
	apiKey, _ := c.cfg.Resolve(providerCfg.APIKey)
	baseURL, _ := c.cfg.Resolve(providerCfg.BaseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("provider %q has no base_url configured", providerCfg.ID)
	}
	_ = modelCfg // reserved: model id is sent per-request via llm.Request.Model.
	return llm.New(baseURL, apiKey, c.llmClientOpts(providerCfg)...), nil
}

// llmClientOpts builds the per-provider client options shared by the direct
// client and the sticky-backend pool runner.
func (c *coordinator) llmClientOpts(providerCfg config.ProviderConfig) []llm.Option {
	opts := []llm.Option{}
	if len(providerCfg.ExtraHeaders) > 0 {
		opts = append(opts, llm.WithHeaders(providerCfg.ExtraHeaders))
	}
	if len(providerCfg.ExtraBody) > 0 {
		opts = append(opts, llm.WithExtraBody(providerCfg.ExtraBody))
	}
	if providerCfg.IdleTimeoutSeconds != nil {
		// Seconds -> duration. 0 means "use the client default" (do not pass
		// WithTimeout at all); a negative value disables the idle timeout.
		secs := *providerCfg.IdleTimeoutSeconds
		if secs != 0 {
			opts = append(opts, llm.WithTimeout(time.Duration(secs)*time.Second))
		}
	}
	return opts
}

func isExactoSupported(modelID string) bool {
	supportedModels := []string{
		"moonshotai/kimi-k2-0905",
		"deepseek/deepseek-v3.1-terminus",
		"z-ai/glm-4.6",
		"openai/gpt-oss-120b",
		"qwen/qwen3-coder",
	}
	return slices.Contains(supportedModels, modelID)
}

// BeginAccepted reserves an accept slot for sessionID on the active
// agent and returns the ownership handle. It is the fire-and-forget
// dispatch path's only way to mark a run as accepted-but-not-yet-active
// so a cancel arriving before the run registers in activeRequests is not
// lost.
func (c *coordinator) BeginAccepted(sessionID string) *AcceptedRun {
	return c.currentAgent.BeginAccepted(sessionID)
}

func (c *coordinator) Cancel(sessionID string) {
	c.currentAgent.Cancel(sessionID)
}

func (c *coordinator) CancelAll() {
	c.currentAgent.CancelAll()
}

// Close releases the rail3.db store of every agent this coordinator built.
// Agents still being built asynchronously (readyWg) self-close on
// registration once the closed flag is set. Idempotent per agent
// (Manager.Close tolerates repeat calls).
func (c *coordinator) Close() {
	c.builtAgentsMu.Lock()
	c.closed = true
	agents := slices.Clone(c.builtAgents)
	c.builtAgents = nil
	c.builtAgentsMu.Unlock()
	for _, ag := range agents {
		ag.Close()
	}
}

func (c *coordinator) ClearQueue(sessionID string) {
	c.currentAgent.ClearQueue(sessionID)
}

func (c *coordinator) IsBusy() bool {
	return c.currentAgent.IsBusy()
}

func (c *coordinator) IsSessionBusy(sessionID string) bool {
	return c.currentAgent.IsSessionBusy(sessionID)
}

func (c *coordinator) IsSessionActive(sessionID string) bool {
	return c.currentAgent.IsSessionActive(sessionID)
}

func (c *coordinator) Model() Model {
	return c.currentAgent.Model()
}

func (c *coordinator) UpdateModels(ctx context.Context) error {
	start := time.Now()
	slog.Info("UpdateModels: start")
	defer func() {
		slog.Info("UpdateModels: done", "elapsed", time.Since(start))
	}()

	// build the model again so we make sure we get the latest config
	t0 := time.Now()
	model, err := c.buildAgentModels(ctx, false)
	slog.Info("UpdateModels: buildAgentModels done", "elapsed", time.Since(t0), "error", err)
	if err != nil {
		return err
	}
	c.currentAgent.SetModel(model)

	agentCfg, ok := c.cfg.Config().Agents[config.AgentCoder]
	if !ok {
		return errCoderAgentNotConfigured
	}

	t1 := time.Now()
	tools, err := c.buildTools(ctx, agentCfg, false)
	slog.Info("UpdateModels: buildTools done", "elapsed", time.Since(t1), "tools", len(tools), "error", err)
	if err != nil {
		return err
	}
	c.currentAgent.SetTools(tools)
	return nil
}

func (c *coordinator) QueuedPrompts(sessionID string) int {
	return c.currentAgent.QueuedPrompts(sessionID)
}

func (c *coordinator) QueuedPromptsList(sessionID string) []string {
	return c.currentAgent.QueuedPromptsList(sessionID)
}

func (c *coordinator) Summarize(ctx context.Context, sessionID string) error {
	providerCfg, ok := c.cfg.Config().Providers.Get(c.currentAgent.Model().ModelCfg.Provider)
	if !ok {
		return errModelProviderNotConfigured
	}

	summarize := func() error {
		err := c.currentAgent.Summarize(ctx, sessionID, getProviderOptions(c.currentAgent.Model(), providerCfg))
		if errors.Is(err, errSummarizeSkipped) {
			// A manual /summarize inside the cooldown is a no-op, not a failure:
			// the previous compaction already ran and the caller asked for the
			// same work twice in a row.
			return nil
		}
		return err
	}

	return c.runWithUnauthorizedRetry(ctx, providerCfg, summarize)
}

// Undo rolls back an agent turn. With an empty anchor it rolls back the most
// recent turn (the TUI's ctrl+b); with an anchor it rolls back that turn and
// every turn after it (the desktop client's per-round undo).
//
// If the turn has a file-level snapshot the working tree is restored to that
// turn's pre-turn state and then the turn's messages and file-history versions
// are deleted. If it has none — a conversation-only turn, a turn older than the
// retention window (options.undo_checkpoints), or a non-git working directory —
// the conversation is still rolled back from that turn on; the file changes of
// those turns cannot be recovered because no snapshot of them exists.
func (c *coordinator) Undo(ctx context.Context, sessionID, anchor string) error {
	if c.snapshotter == nil {
		return ErrUndoUnavailable
	}
	// Refuse while any run is still in flight in this working directory.
	// undo.Snapshotter.Restore is whole-worktree (git reset --hard to the
	// pre-turn HEAD, then checkout-index + clean): running it while a sibling
	// session keeps editing the same directory would silently revert that
	// session's files, and reset --hard would also drop commits it created.
	// The same applies to this session's own run (undoing a turn while its
	// tools are still writing is never meaningful).
	// currentAgent is nil only for coordinators that never built an agent
	// (unit tests, or a workspace whose init failed), where nothing can be
	// running either.
	var active []string
	if c.currentAgent != nil {
		active = c.currentAgent.ActiveSessionIDs()
	}
	if len(active) > 0 {
		// The active session list goes to the log only: it is diagnostic
		// (which run is in the way), while the user-facing error has to stay
		// readable in the TUI and in the desktop client.
		slog.Warn("Undo refused: agent run in progress", "session", sessionID, "active_sessions", active)
		return ErrUndoConcurrentSession
	}

	rec, err := c.undoRecord(ctx, sessionID, anchor)
	if err != nil {
		return err
	}
	// Full undo first: revert the working tree to the turn's pre-snapshot state.
	// The tree is reverted before the DB cleanup so a cleanup failure still
	// leaves a usable checkpoint to retry against.
	if rec.Tree != "" {
		if err := c.snapshotter.Restore(ctx, sessionID, rec.Anchor); err != nil {
			return err
		}
	}
	if err := c.cleanupAfterUndo(ctx, sessionID, rec); err != nil {
		return err
	}
	// Drop this checkpoint and every newer one: once the tree is rolled back to
	// an older turn, the newer snapshots describe states it no longer has, and
	// keeping them would let a later undo resurrect files the rollback removed.
	c.snapshotter.RemoveFrom(sessionID, rec.Anchor)
	slog.Info("Undo complete",
		"session", sessionID, "anchor", rec.Anchor, "file_restore", rec.Tree != "")
	return nil
}

// undoRecord resolves the turn to roll back: the checkpoint captured for
// anchor, or a synthesized record (anchor + timestamp only, no tree) when the
// turn has no snapshot. An empty anchor targets the most recent turn, which
// keeps the TUI's single-turn undo behaviour unchanged.
func (c *coordinator) undoRecord(ctx context.Context, sessionID, anchor string) (*undo.Record, error) {
	if anchor == "" {
		rec, err := c.snapshotter.Latest(sessionID)
		if err != nil {
			return nil, err
		}
		if rec != nil {
			return rec, nil
		}
		users, err := c.messages.ListUserMessages(ctx, sessionID)
		if err != nil {
			return nil, fmt.Errorf("undo: list user messages: %w", err)
		}
		if len(users) == 0 {
			return nil, ErrNothingToUndo
		}
		latest := users[0] // ListUserMessages returns most-recent first.
		return &undo.Record{Anchor: latest.ID, AnchorCreatedAt: latest.CreatedAt}, nil
	}

	rec, err := c.snapshotter.Lookup(sessionID, anchor)
	if err != nil {
		return nil, err
	}
	if rec != nil {
		return rec, nil
	}
	// No checkpoint for that turn. Only proceed when the anchor really is an
	// opening user message of this session: a stale or foreign ID would
	// otherwise delete this session's rows by the CreatedAt fallback.
	users, err := c.messages.ListUserMessages(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("undo: list user messages: %w", err)
	}
	for _, u := range users {
		if u.ID == anchor {
			return &undo.Record{Anchor: u.ID, AnchorCreatedAt: u.CreatedAt}, nil
		}
	}
	return nil, ErrNothingToUndo
}

// cleanupAfterUndo deletes the database rows a turn produced: the turn's
// opening user message and everything after it, plus every file-history
// version created during the turn.
//
// Messages are deleted by position (from the anchor to the end of the
// conversation) rather than by a CreatedAt comparison. created_at has only
// 1-second resolution (strftime('%s','now')), so two turns a moment apart can
// share the same timestamp; a >= comparison would then delete earlier turns
// too. Position-based deletion is exact regardless of timestamp granularity.
func (c *coordinator) cleanupAfterUndo(ctx context.Context, sessionID string, rec *undo.Record) error {
	msgs, err := c.messages.List(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("undo: list messages: %w", err)
	}

	anchorIdx := -1
	for i, m := range msgs {
		if m.ID == rec.Anchor {
			anchorIdx = i
			break
		}
	}
	if anchorIdx == -1 {
		// Anchor not present (already deleted or filtered out): fall back
		// to a CreatedAt comparison so we still make progress instead of
		// leaving orphaned rows behind.
		for _, m := range msgs {
			if m.CreatedAt >= rec.AnchorCreatedAt {
				if err := c.messages.Delete(ctx, m.ID); err != nil {
					return fmt.Errorf("undo: delete message %s: %w", m.ID, err)
				}
			}
		}
	} else {
		for _, m := range msgs[anchorIdx:] {
			if err := c.messages.Delete(ctx, m.ID); err != nil {
				return fmt.Errorf("undo: delete message %s: %w", m.ID, err)
			}
		}
	}

	// Purge nested tool sub-agent sessions (e.g. agentic_fetch's analysis
	// session, or an invoked sub-agent) spawned during the undone turn. They
	// live under their own session ID and are never part of the main message
	// list, so without this they linger in the sessions table — and, because
	// session.Delete cascades, their own messages and read_files too.
	turnMsgs := msgs
	if anchorIdx != -1 {
		turnMsgs = msgs[anchorIdx:]
	}
	for _, m := range turnMsgs {
		for _, tc := range m.ToolCalls() {
			nestedID := c.sessions.CreateAgentToolSessionID(m.ID, tc.ID)
			if err := c.sessions.Delete(ctx, nestedID); err != nil {
				// A tool call interrupted before its sub-agent session was
				// created has nothing to delete; ignore the not-found case.
				if !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("undo: delete nested session %s: %w", nestedID, err)
				}
			}
		}
	}

	// Drop the "recently read files" entries the undone turn wrote, so the
	// tracker no longer points at files that turn touched. Reads from turns
	// that survive the rollback stay valid (the guard would otherwise reject
	// every edit of a file whose view is still in the surviving context).
	if err := c.sessions.DeleteReadFilesFrom(ctx, sessionID, rec.AnchorCreatedAt); err != nil {
		return fmt.Errorf("undo: delete read files: %w", err)
	}

	files, err := c.history.ListBySession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("undo: list history: %w", err)
	}
	for _, f := range files {
		if f.CreatedAt >= rec.AnchorCreatedAt {
			if err := c.history.Delete(ctx, f.ID); err != nil {
				return fmt.Errorf("undo: delete history %s: %w", f.ID, err)
			}
		}
	}
	return nil
}

// PurgeUndoData removes every undo checkpoint and git ref for a session.
func (c *coordinator) PurgeUndoData(sessionID string) {
	if c.snapshotter == nil {
		return
	}
	c.snapshotter.PurgeSession(sessionID)
}

// ProjectMemory returns the cross-session anchors held in memory. The store is
// the same instance every compaction merges into, so reading it here never
// races with a stale file copy.
func (c *coordinator) ProjectMemory() []railctx.Anchor {
	return c.projectStore.Anchors()
}

// SetProjectMemory replaces the cross-session anchors and persists them (the
// desktop project-memory editor).
func (c *coordinator) SetProjectMemory(anchors []railctx.Anchor) error {
	return c.projectStore.Replace(anchors)
}

// GenerateTitle generates a session title using the current agent.
func (c *coordinator) GenerateTitle(ctx context.Context, sessionID, prompt string) {
	if c.currentAgent == nil {
		return
	}
	c.currentAgent.GenerateTitle(ctx, sessionID, prompt)
}

// runWithUnauthorizedRetry executes fn. If fn returns a 401 error, it
// attempts to refresh credentials and re-runs fn once. Returns the
// final error: from the retry if a retry was attempted, otherwise from
// the original run. Callers that need to notify the user on persistent
// failure should check isUnauthorized on the returned error.
func (c *coordinator) runWithUnauthorizedRetry(ctx context.Context, providerCfg config.ProviderConfig, fn func() error) error {
	err := fn()
	if err != nil && c.isUnauthorized(err) {
		if retryErr := c.retryAfterUnauthorized(ctx, providerCfg); retryErr == nil {
			return fn()
		}
	}
	return err
}

// retryAfterUnauthorized attempts to refresh credentials after receiving a 401
// and returns nil if retry should be attempted.
func (c *coordinator) retryAfterUnauthorized(ctx context.Context, providerCfg config.ProviderConfig) error {
	switch {
	case strings.Contains(providerCfg.APIKeyTemplate, "$"):
		slog.Debug("Received 401. Refreshing API Key template and retrying", "provider", providerCfg.ID)
		return c.refreshApiKeyTemplate(ctx, providerCfg)
	default:
		return nil
	}
}

func (c *coordinator) isUnauthorized(err error) bool {
	var providerErr *fantasy.ProviderError
	return errors.As(err, &providerErr) && providerErr.StatusCode == http.StatusUnauthorized
}

func (c *coordinator) refreshApiKeyTemplate(ctx context.Context, providerCfg config.ProviderConfig) error {
	newAPIKey, err := c.cfg.Resolve(providerCfg.APIKeyTemplate)
	if err != nil {
		slog.Error("Failed to re-resolve API key after 401 error", "provider", providerCfg.ID, "error", err)
		return err
	}

	// Serialize the read-modify-write against the shared provider map and
	// re-read the live entry under the lock so a concurrent refresh (or
	// other mutation) is not clobbered by this stale copy: only the
	// freshly-resolved APIKey is written back.
	c.apiKeyRefreshMu.Lock()
	providers := c.cfg.Config().Providers
	current, ok := providers.Get(providerCfg.ID)
	if !ok {
		current = providerCfg
	}
	current.APIKey = newAPIKey
	providers.Set(providerCfg.ID, current)
	c.apiKeyRefreshMu.Unlock()

	if err := c.UpdateModels(ctx); err != nil {
		return err
	}
	return nil
}

// subAgentParams holds the parameters for running a sub-agent.
type subAgentParams struct {
	Agent          SessionAgent
	SessionID      string
	AgentMessageID string
	ToolCallID     string
	Prompt         string
	SessionTitle   string
	// SessionSetup is an optional callback invoked after session creation
	// but before agent execution, for custom session configuration.
	SessionSetup func(sessionID string)
}

// runSubAgent runs a sub-agent and handles session management and cost accumulation.
// It creates a sub-session, runs the agent with the given prompt, and propagates
// the cost to the parent session.
func (c *coordinator) runSubAgent(ctx context.Context, params subAgentParams) (fantasy.ToolResponse, error) {
	// Create sub-session
	agentToolSessionID := c.sessions.CreateAgentToolSessionID(params.AgentMessageID, params.ToolCallID)
	session, err := c.sessions.CreateTaskSession(ctx, agentToolSessionID, params.SessionID, params.SessionTitle)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("create session: %w", err)
	}

	// Call session setup function if provided
	if params.SessionSetup != nil {
		params.SessionSetup(session.ID)
	}

	// Get model configuration
	model := params.Agent.Model()
	maxTokens := effectiveMaxTokens(model.ModelInfo, c.cfg.Config().Options.MaxSummarizeTokens)

	providerCfg, ok := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	if !ok {
		return fantasy.ToolResponse{}, errModelProviderNotConfigured
	}

	// Run the agent. The parent run's RunID (if any) is propagated onto
	// the sub-agent call so the sub-agent's terminal RunComplete echoes
	// the same correlator instead of an empty RunID that clients cannot
	// associate with the originating request.
	run := func() (*fantasy.AgentResult, error) {
		return params.Agent.Run(ctx, SessionAgentCall{
			SessionID:        session.ID,
			RunID:            RunIDFromContext(ctx),
			Prompt:           params.Prompt,
			MaxOutputTokens:  maxTokens,
			ProviderOptions:  getProviderOptions(model, providerCfg),
			Temperature:      model.ModelCfg.Temperature,
			TopP:             model.ModelCfg.TopP,
			TopK:             model.ModelCfg.TopK,
			FrequencyPenalty: model.ModelCfg.FrequencyPenalty,
			PresencePenalty:  model.ModelCfg.PresencePenalty,
			NonInteractive:   true,
		})
	}
	var result *fantasy.AgentResult
	err = c.runWithUnauthorizedRetry(ctx, providerCfg, func() error {
		var runErr error
		result, runErr = run()
		return runErr
	})
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to generate response: %s", err)), nil
	}

	// Update parent session cost on a best-effort basis. A failure here must
	// not discard the sub-agent output that was already produced.
	if err := c.updateParentSessionCost(ctx, session.ID, params.SessionID); err != nil {
		slog.Warn(
			"Failed to update parent session cost",
			"child_session", session.ID,
			"parent_session", params.SessionID,
			"error", err,
		)
	}

	output := subAgentOutput(result)
	if output == "" {
		return fantasy.NewTextErrorResponse("Sub-agent completed but produced no text output."), nil
	}
	return fantasy.NewTextResponse(output), nil
}

func subAgentOutput(result *fantasy.AgentResult) string {
	if result == nil {
		return ""
	}
	return result.Response.Content.Text()
}

// updateParentSessionCost accumulates the cost from a child session to its parent session.
func (c *coordinator) updateParentSessionCost(ctx context.Context, childSessionID, parentSessionID string) error {
	childSession, err := c.sessions.Get(ctx, childSessionID)
	if err != nil {
		return fmt.Errorf("get child session: %w", err)
	}

	parentSession, err := c.sessions.Get(ctx, parentSessionID)
	if err != nil {
		return fmt.Errorf("get parent session: %w", err)
	}

	parentSession.Cost += childSession.Cost

	if _, err := c.sessions.Save(ctx, parentSession); err != nil {
		return fmt.Errorf("save parent session: %w", err)
	}

	return nil
}

// discoverSkills is a thin fallback wrapper used only when no
// skills.Manager has been threaded through to the coordinator. All
// production call sites (backend.CreateWorkspace, setupLocalWorkspace)
// run discovery in advance and pass the results via the manager;
// reaching this path means a caller bypassed both. It deliberately does
// NOT publish to the package-level broker — there are no subscribers in
// that case, so doing so would be misleading without delivering the
// snapshot anywhere useful.
func discoverSkills(cfg *config.ConfigStore) (allSkills, activeSkills []*skills.Skill) {
	opts := cfg.Config().Options
	var paths, disabled []string
	if opts != nil {
		paths = opts.SkillsPaths
		disabled = opts.DisabledSkills
	}
	var resolver func(string) (string, error)
	if r := cfg.Resolver(); r != nil {
		resolver = r.ResolveValue
	}
	allSkills, activeSkills, states := skills.DiscoverFromConfig(skills.DiscoveryConfig{
		SkillsPaths:    paths,
		DisabledSkills: disabled,
		Resolver:       resolver,
	})
	logDiscoveryStats(states, paths, allSkills, activeSkills, disabled)
	return allSkills, activeSkills
}

// logTurnSkillUsage emits a per-turn diagnostic line showing which skills
// (if any) were loaded during this turn and which looked relevant based on
// a cheap keyword match against the user prompt. The goal is to surface
// "should-have-loaded but didn't" situations for later analysis.
//
// Logged at Info level under component=skills; heavy fields are elided when
// there is nothing interesting to report.
func logTurnSkillUsage(
	sessionID string,
	prompt string,
	activeSkills []*skills.Skill,
	tracker *skills.Tracker,
	before []string,
) {
	if tracker == nil || len(activeSkills) == 0 {
		return
	}

	after := tracker.LoadedNames()

	beforeSet := make(map[string]bool, len(before))
	for _, n := range before {
		beforeSet[n] = true
	}
	var loadedThisTurn []string
	for _, n := range after {
		if !beforeSet[n] {
			loadedThisTurn = append(loadedThisTurn, n)
		}
	}

	slog.Info(
		"Skill turn summary",
		"component", "skills",
		"session_id", sessionID,
		"prompt_len", len(prompt),
		"active_total", len(activeSkills),
		"loaded_total", len(after),
		"loaded_this_turn", loadedThisTurn,
	)
}

// logDiscoveryStats emits a single structured log line summarising skill
// discovery for the current session. It is intentionally low-volume: one
// line per session start. Builtin vs user counts are derived from the
// SkillState.Path — builtin states use the "builtin/" embed prefix.
func logDiscoveryStats(
	states []*skills.SkillState,
	userPaths []string,
	allSkills, activeSkills []*skills.Skill,
	disabled []string,
) {
	var builtinOK, builtinErr, userOK, userErr int
	for _, s := range states {
		isBuiltin := strings.HasPrefix(s.Path, "builtin/")
		switch {
		case isBuiltin && s.State == skills.StateNormal:
			builtinOK++
		case isBuiltin && s.State == skills.StateError:
			builtinErr++
		case !isBuiltin && s.State == skills.StateNormal:
			userOK++
		case !isBuiltin && s.State == skills.StateError:
			userErr++
		}
	}

	activeNames := make([]string, 0, len(activeSkills))
	for _, s := range activeSkills {
		activeNames = append(activeNames, s.Name)
	}

	xml := skills.ToPromptXML(activeSkills)

	slog.Info(
		"Skill discovery complete",
		"component", "skills",
		"builtin_ok", builtinOK,
		"builtin_errors", builtinErr,
		"user_ok", userOK,
		"user_errors", userErr,
		"user_paths", len(userPaths),
		"deduped_total", len(allSkills),
		"active", len(activeSkills),
		"disabled", len(disabled),
		"prompt_bytes", len(xml),
		"prompt_tok_est", skills.ApproxTokenCount(xml),
		"active_names", activeNames,
	)
}
