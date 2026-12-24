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

var (
	errCoderAgentNotConfigured          = errors.New("coder agent not configured")
	errModelProviderNotConfigured       = errors.New("model provider not configured")
	errActiveModelNotSelected           = errors.New("active model not selected")
	errActiveModelProviderNotConfigured = errors.New("active model provider not configured")
	errActiveModelNotFound              = errors.New("active model not found in provider config")
	errActiveModelUnavailable           = errors.New("active model is temporarily unavailable (no backend available)")
)

type Coordinator interface {
	Run(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error)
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
	parentCostMu    sync.Mutex

	apiKeyRefreshMu sync.Mutex

	readyWg errgroup.Group
}

type CoordinatorOption func(*coordinator)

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

	undoDir := filepath.Join(cfg.Config().Options.DataDirectory, "undo")
	c.snapshotter = undo.NewSnapshotter(cfg.WorkingDir(), undoDir, messages, cfg.Config().Options.UndoCheckpoints)

	c.contextHashes = injectedContextHashes(cfg)

	agentCfg, ok := cfg.Config().Agents[config.AgentCoder]
	if !ok {
		return nil, errCoderAgentNotConfigured
	}

	prompt, err := coderPrompt(
		prompt.WithWorkingDir(c.cfg.WorkingDir()),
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

func (c *coordinator) Run(ctx context.Context, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.run(ctx, nil, sessionID, prompt, attachments...)
}

func (c *coordinator) RunAccepted(ctx context.Context, accept *AcceptedRun, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.run(ctx, accept, sessionID, prompt, attachments...)
}

func (c *coordinator) run(ctx context.Context, accept *AcceptedRun, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	ctx = shell.WithOwner(ctx, c.shellOwnerID)
	tReady := time.Now()
	if err := c.readyWg.Wait(); err != nil {
		return nil, err
	}
	slog.Info("coordinator.run: readyWg.Wait done", "elapsed", time.Since(tReady))

	if err := c.UpdateModels(ctx); err != nil {
		return nil, fmt.Errorf("failed to update models: %w", err)
	}

	model := c.currentAgent.Model()

	var attachHint string
	var inlineFiles []fantasy.FilePart
	if len(attachments) > 0 {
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

	maxTokens := effectiveMaxTokens(model.ModelInfo, c.cfg.Config().Options.MaxSummarizeTokens)

	mergedOptions, temp, topP, topK, freqPenalty, presPenalty := mergeCallOptions(model, providerCfg)

	var (
		completeMu sync.Mutex
		latest     notify.RunComplete
		hasLatest  bool
	)
	onComplete := func(rc notify.RunComplete) {
		completeMu.Lock()
		latest = rc
		hasLatest = true
		completeMu.Unlock()
	}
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
			Decision:         decisionSpecFromContext(ctx),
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
		MarkRunCompletePublished(ctx)
	}
	return result, originalErr
}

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
	if isDeepSeekModel(model) && effort == "high" {
		return "max"
	}
	return effort
}

func isDeepSeekModel(model Model) bool {
	s := strings.ToLower(model.ModelCfg.Provider + " " + model.ModelInfo.ID)
	return strings.Contains(s, "deepseek")
}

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
	var readFiles func(ctx context.Context, sessionID string) ([]string, error)
	if opts.FactBlockRead && c.filetracker != nil {
		readFiles = c.filetracker.ListReadFiles
	}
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
		Expander:                  railctx.NewLLMExpander(newExpanderCompletion(model.Client, model.ModelInfo.ID, effectiveThinking(model))),
		IsYolo:                    c.permissions.SkipRequests(),
		Sessions:                  c.sessions,
		Messages:                  c.messages,
		Tools:                     nil,
		Notify:                    c.notify,
		RunComplete:               c.runComplete,
	})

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

func supportsImageViewing(cfg *config.ConfigStore) bool {
	if cfg == nil {
		return false
	}
	info := cfg.Config().ActiveModelInfo()
	return info != nil && info.SupportsImages
}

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

	modelID := ""
	if modelInfo := c.cfg.Config().ActiveModelInfo(); modelInfo != nil {
		modelID = modelInfo.ID
	}

	logFile := config.GlobalLogPath()

	var hookRunner *hooks.Runner
	if preToolHooks := c.cfg.Config().Hooks[hooks.EventPreToolUse]; len(preToolHooks) > 0 {
		hookRunner = hooks.NewRunner(preToolHooks, c.cfg.WorkingDir(), c.cfg.WorkingDir())
	}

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
			filteredTools = append(filteredTools, tool)
			continue
		}
		if len(agent.AllowedMCP) == 0 {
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

	filteredTools = wrapToolsWithHooks(filteredTools, hookRunner, isSubAgent, c.snapshotter)

	return filteredTools, nil
}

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
	if modelInfo.Disabled {
		return Model{}, errActiveModelUnavailable
	}

	modelID := activeCfg.Model
	if activeCfg.Provider == "openrouter" && isExactoSupported(modelID) {
		modelID += ":exacto"
	}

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

func (c *coordinator) newLLMClient(providerCfg config.ProviderConfig, modelCfg config.SelectedModel) (*llm.Client, error) {
	apiKey, _ := c.cfg.Resolve(providerCfg.APIKey)
	baseURL, _ := c.cfg.Resolve(providerCfg.BaseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("provider %q has no base_url configured", providerCfg.ID)
	}
	_ = modelCfg
	return llm.New(baseURL, apiKey, c.llmClientOpts(providerCfg)...), nil
}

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

func (c *coordinator) BeginAccepted(sessionID string) *AcceptedRun {
	return c.currentAgent.BeginAccepted(sessionID)
}

func (c *coordinator) Cancel(sessionID string) {
	c.currentAgent.Cancel(sessionID)
}

func (c *coordinator) CancelAll() {
	c.currentAgent.CancelAll()
}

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
			return nil
		}
		return err
	}

	return c.runWithUnauthorizedRetry(ctx, providerCfg, summarize)
}

func (c *coordinator) Undo(ctx context.Context, sessionID, anchor string) error {
	if c.snapshotter == nil {
		return ErrUndoUnavailable
	}
	var active []string
	if c.currentAgent != nil {
		active = c.currentAgent.ActiveSessionIDs()
	}
	if len(active) > 0 {
		slog.Warn("Undo refused: agent run in progress", "session", sessionID, "active_sessions", active)
		return ErrUndoConcurrentSession
	}

	rec, err := c.undoRecord(ctx, sessionID, anchor)
	if err != nil {
		return err
	}
	if rec.Tree != "" {
		if err := c.snapshotter.Restore(ctx, sessionID, rec.Anchor); err != nil {
			return err
		}
	}
	if err := c.cleanupAfterUndo(ctx, sessionID, rec); err != nil {
		return err
	}
	c.snapshotter.RemoveFrom(sessionID, rec.Anchor)
	slog.Info("Undo complete",
		"session", sessionID, "anchor", rec.Anchor, "file_restore", rec.Tree != "")
	return nil
}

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
		latest := users[0]
		return &undo.Record{Anchor: latest.ID, AnchorCreatedAt: latest.CreatedAt}, nil
	}

	rec, err := c.snapshotter.Lookup(sessionID, anchor)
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
	for _, u := range users {
		if u.ID == anchor {
			return &undo.Record{Anchor: u.ID, AnchorCreatedAt: u.CreatedAt}, nil
		}
	}
	return nil, ErrNothingToUndo
}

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

	turnMsgs := msgs
	if anchorIdx != -1 {
		turnMsgs = msgs[anchorIdx:]
	}
	for _, m := range turnMsgs {
		for _, tc := range m.ToolCalls() {
			nestedID := c.sessions.CreateAgentToolSessionID(m.ID, tc.ID)
			if err := c.sessions.Delete(ctx, nestedID); err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("undo: delete nested session %s: %w", nestedID, err)
				}
			}
		}
	}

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

func (c *coordinator) runWithUnauthorizedRetry(ctx context.Context, providerCfg config.ProviderConfig, fn func() error) error {
	err := fn()
	if err != nil && c.isUnauthorized(err) {
		if retryErr := c.retryAfterUnauthorized(ctx, providerCfg); retryErr == nil {
			return fn()
		}
	}
	return err
}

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
	var llmErr *llm.Error
	return errors.As(err, &llmErr) && llmErr.StatusCode == http.StatusUnauthorized
}

func (c *coordinator) refreshApiKeyTemplate(ctx context.Context, providerCfg config.ProviderConfig) error {
	newAPIKey, err := c.cfg.Resolve(providerCfg.APIKeyTemplate)
	if err != nil {
		slog.Error("Failed to re-resolve API key after 401 error", "provider", providerCfg.ID, "error", err)
		return err
	}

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

type subAgentParams struct {
	Agent          SessionAgent
	SessionID      string
	AgentMessageID string
	ToolCallID     string
	Prompt         string
	SessionTitle   string
	SessionSetup   func(sessionID string)
}

func (c *coordinator) runSubAgent(ctx context.Context, params subAgentParams) (fantasy.ToolResponse, error) {
	agentToolSessionID := c.sessions.CreateAgentToolSessionID(params.AgentMessageID, params.ToolCallID)
	session, err := c.sessions.CreateTaskSession(ctx, agentToolSessionID, params.SessionID, params.SessionTitle)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("create session: %w", err)
	}

	if params.SessionSetup != nil {
		params.SessionSetup(session.ID)
	}

	model := params.Agent.Model()
	maxTokens := effectiveMaxTokens(model.ModelInfo, c.cfg.Config().Options.MaxSummarizeTokens)

	providerCfg, ok := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	if !ok {
		return fantasy.ToolResponse{}, errModelProviderNotConfigured
	}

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

func (c *coordinator) updateParentSessionCost(ctx context.Context, childSessionID, parentSessionID string) error {
	childSession, err := c.sessions.Get(ctx, childSessionID)
	if err != nil {
		return fmt.Errorf("get child session: %w", err)
	}

	c.parentCostMu.Lock()
	defer c.parentCostMu.Unlock()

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
