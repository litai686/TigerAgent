package config

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/invopop/jsonschema"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/tigerAgent/tigerAgent/internal/csync"
	"github.com/tigerAgent/tigerAgent/internal/httpproxy"
)

const (
	appName              = "tigerAgent"
	defaultDataDirectory = ".tigerAgent"
	defaultInitializeAs  = "AGENTS.md"
)

var defaultContextPaths = []string{
	".cursorrules",
	".cursor/rules/",
	"CLAUDE.md",
	"CLAUDE.local.md",
	"GEMINI.md",
	"gemini.md",
	"tigerAgent.md",
	"tigerAgent.local.md",
	"TIGERAGENT.md",
	"TIGERAGENT.local.md",
	"AGENTS.md",
	"agents.md",
	"Agents.md",
}

const (
	AgentCoder string = "coder"
	AgentTask  string = "task"
)

type ThinkingType string

const (
	ThinkingEnabled  ThinkingType = "enabled"
	ThinkingDisabled ThinkingType = "disabled"
)

type ThinkingConfig struct {
	Type ThinkingType `json:"type" jsonschema:"required,enum=enabled,enum=disabled"`
}

type SelectedModel struct {
	Model    string `json:"model" jsonschema:"required,description=The model ID as used by the provider API,example=gpt-4o"`
	Provider string `json:"provider" jsonschema:"required,description=The model provider ID that matches a key in the providers config,example=openai"`

	ReasoningEffort string `json:"reasoning_effort,omitempty" jsonschema:"description=Reasoning effort level for OpenAI models that support it; none and off disable thinking when supported,enum=none,enum=low,enum=medium,enum=high,enum=off"`

	Think    bool            `json:"think,omitempty" jsonschema:"description=Enable thinking mode for Anthropic models that support reasoning"`
	Thinking *ThinkingConfig `json:"thinking,omitempty" jsonschema:"description=OpenAI-compatible thinking mode configuration"`

	Temperature      *float64 `json:"temperature,omitempty" jsonschema:"description=Sampling temperature,minimum=0,maximum=1,example=0.7"`
	TopP             *float64 `json:"top_p,omitempty" jsonschema:"description=Top-p (nucleus) sampling parameter,minimum=0,maximum=1,example=0.9"`
	TopK             *int64   `json:"top_k,omitempty" jsonschema:"description=Top-k sampling parameter"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty" jsonschema:"description=Frequency penalty to reduce repetition"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty" jsonschema:"description=Presence penalty to increase topic diversity"`

	// Override provider specific options.
	ProviderOptions map[string]any `json:"provider_options,omitempty" jsonschema:"description=Additional provider-specific options for the model"`
}

type ProviderConfig struct {
	// The provider's id.
	ID string `json:"id,omitempty" jsonschema:"description=Unique identifier for the provider,example=openai"`
	// The provider's name, used for display purposes.
	Name string `json:"name,omitempty" jsonschema:"description=Human-readable name for the provider,example=OpenAI"`
	// The provider's API endpoint.
	BaseURL string `json:"base_url,omitempty" jsonschema:"description=Base URL for the provider's API,format=uri,example=https://api.openai.com/v1"`
	// The provider type, e.g. "openai", "anthropic", etc. if empty it defaults to openai-compat.
	Protocol Protocol `json:"type,omitempty" jsonschema:"description=Provider protocol that determines the API format,default=openai-compat"`
	// The provider's API key.
	APIKey string `json:"api_key,omitempty" jsonschema:"description=API key for authentication with the provider,example=$OPENAI_API_KEY"`
	// The original API key template before resolution (for re-resolution on auth errors).
	APIKeyTemplate string `json:"-"`
	// Marks the provider as disabled.
	Disable bool `json:"disable,omitempty" jsonschema:"description=Whether this provider is disabled,default=false"`

	// Custom system prompt prefix.
	SystemPromptPrefix string `json:"system_prompt_prefix,omitempty" jsonschema:"description=Custom prefix to add to system prompts for this provider"`

	// Extra headers to send with each request to the provider. Values
	// run through shell expansion at config-load time, so $VAR and
	// $(cmd) work the same way they do in MCP headers. A header whose
	// value resolves to the empty string (unset bare $VAR under
	// lenient nounset, $(echo), or literal "") is omitted from the
	// outgoing request rather than sent as "Header:".
	ExtraHeaders map[string]string `json:"extra_headers,omitempty" jsonschema:"description=Additional HTTP headers to send with requests"`
	// ExtraBody is merged verbatim into OpenAI-compatible request
	// bodies. String values are NOT shell-expanded: this is a plain
	// JSON passthrough so that arbitrary provider-extension fields
	// (numbers, nested objects, booleans) round-trip without a
	// recursive walker guessing at intent. If you need an env-var-
	// driven value at request time, put it in extra_headers, or in
	// the provider's top-level api_key / base_url, all of which do
	// expand.
	ExtraBody map[string]any `json:"extra_body,omitempty" jsonschema:"description=Additional fields to include in request bodies\\, only works with openai-compatible providers"`

	ProviderOptions map[string]any `json:"provider_options,omitempty" jsonschema:"description=Additional provider-specific options for this provider"`

	// Used to pass extra parameters to the provider.
	ExtraParams map[string]string `json:"-"`

	// Skip cost accumulation for this provider when using subscription or flat rate billing.
	FlatRate bool `json:"flat_rate,omitempty" jsonschema:"description=Flat-rate mode for this provider"`

	// IdleTimeoutSeconds bounds how long a streaming response may go without a
	// new chunk before it is aborted. Local models loading a large context can
	// stay silent for several minutes before the first token; 0 uses the
	// package default (10 minutes), a negative value disables the idle timeout.
	IdleTimeoutSeconds *int `json:"idle_timeout_seconds,omitempty" jsonschema:"description=Max seconds between stream chunks before aborting; 0 uses default (600s), negative disables,default=600,example=900,example=-1"`

	// AutoDiscoverModels controls model discovery via /v1/models endpoint.
	// When Models is empty and this is nil or true, tigerAgent auto-discovers
	// models. When true and Models is non-empty, discovered models are
	// merged in (user-specified models take precedence). When false,
	// only explicitly listed models are used.
	AutoDiscoverModels *bool `json:"discover_models,omitempty" jsonschema:"description=Auto-discover models from /v1/models endpoint. When true with existing models they are merged (yours win),default=true"`

	// The provider models
	Models []ModelInfo `json:"models,omitempty" jsonschema:"description=List of models available from this provider"`

	// DefaultSmallModelID / DefaultLargeModelID are optional per-provider
	// defaults used when the user selects one model but has not pinned the
	// other. They replace the vendor-catalog defaults that previously lived
	// in catwalk.
	DefaultSmallModelID string `json:"default_small_model,omitempty" jsonschema:"description=Model ID to use as the small model when the user has not pinned one"`
	DefaultLargeModelID string `json:"default_large_model,omitempty" jsonschema:"description=Model ID to use as the large model when the user has not pinned one"`
}

// BrowserToolName is the built-in browser tool name. It lives here so both
// setupAgents and the tools package can use one contract string without an
// import cycle.
const BrowserToolName = "browser"

type MCPType string

const (
	MCPStdio MCPType = "stdio"
	MCPSSE   MCPType = "sse"
	MCPHttp  MCPType = "http"
)

type BrowserConfig struct {
	Enabled           bool     `json:"enabled,omitempty" jsonschema:"description=Enable the built-in browser tool. Off by default because the tool catalogue costs context on every request"`
	Executable        string   `json:"executable,omitempty" jsonschema:"description=Path to a Chrome/Chromium executable. Empty auto-detects"`
	AllowedHosts      []string `json:"allowed_hosts,omitempty" jsonschema:"description=Hosts the browser may navigate to. Empty means localhost/127.0.0.1/::1; [\"*\"] allows all"`
	AllowFile         bool     `json:"allow_file,omitempty" jsonschema:"description=Allow file:// URLs"`
	IdleTimeoutSec    int      `json:"idle_timeout_sec,omitempty" jsonschema:"description=Seconds before an idle browser session is closed. 0 uses 300"`
	MaxSessions       int      `json:"max_sessions,omitempty" jsonschema:"description=Maximum concurrent browser sessions. 0 uses 3; values above 10 clamp"`
	NoSandbox         bool     `json:"no_sandbox,omitempty" jsonschema:"description=Pass --no-sandbox. Only for trusted Linux containers/root environments"`
	MaxConsoleEntries int      `json:"max_console_entries,omitempty" jsonschema:"description=Console ring buffer size. 0 uses 200"`
	MaxNetworkEntries int      `json:"max_network_entries,omitempty" jsonschema:"description=Network ring buffer size. 0 uses 200"`
	ProfileDir        string   `json:"profile_dir,omitempty" jsonschema:"description=Persistent browser profile root; each session gets a subdirectory. Empty uses a temporary profile"`
	ManagedDownload   string   `json:"managed_download,omitempty" jsonschema:"description=Chrome for Testing download policy: ask, auto, or off,enum=ask,enum=auto,enum=off,default=ask"`
	ManagedDeps       string   `json:"managed_deps,omitempty" jsonschema:"description=Linux missing-library policy: ask, auto, or off,enum=ask,enum=auto,enum=off,default=ask"`
}

// CloneWithDefaults returns a copy of the browser config with optional
// settings normalized. A nil receiver yields the default (disabled) config.
func (b *BrowserConfig) CloneWithDefaults() *BrowserConfig {
	out := BrowserConfig{}
	if b != nil {
		out = *b
	}
	out.AllowedHosts = slices.Clone(out.AllowedHosts)
	out.applyDefaults()
	return &out
}

// Validate checks the explicit browser settings before they are persisted.
func (b *BrowserConfig) Validate() error {
	for _, policy := range []struct{ field, value string }{
		{"managed_download", b.ManagedDownload},
		{"managed_deps", b.ManagedDeps},
	} {
		switch policy.value {
		case "", "ask", "auto", "off":
		default:
			return fmt.Errorf("browser.%s must be ask, auto, or off", policy.field)
		}
	}
	if b.MaxSessions < 0 || b.MaxSessions > 10 {
		return fmt.Errorf("browser.max_sessions must be between 0 and 10")
	}
	return nil
}

// applyDefaults normalizes optional browser settings. Explicit enum values are
// validated by the settings API so a bad config is reported instead of
// silently rewritten.
func (b *BrowserConfig) applyDefaults() {
	if b.IdleTimeoutSec <= 0 {
		b.IdleTimeoutSec = 300
	}
	if b.MaxSessions <= 0 {
		b.MaxSessions = 3
	}
	if b.MaxSessions > 10 {
		b.MaxSessions = 10
	}
	if b.MaxConsoleEntries <= 0 {
		b.MaxConsoleEntries = 200
	}
	if b.MaxNetworkEntries <= 0 {
		b.MaxNetworkEntries = 200
	}
	if b.ManagedDownload == "" {
		b.ManagedDownload = "ask"
	}
	if b.ManagedDeps == "" {
		b.ManagedDeps = "ask"
	}
	if len(b.AllowedHosts) == 0 {
		b.AllowedHosts = []string{"localhost", "127.0.0.1", "::1"}
	}
}

// BrowserToolsEnabled is the single gate for both SetupAgents and buildTools.
func (c *Config) BrowserToolsEnabled() bool {
	return c != nil && c.Browser != nil && c.Browser.Enabled
}

type MCPConfig struct {
	Command       string            `json:"command,omitempty" jsonschema:"description=Command to execute for stdio MCP servers,example=npx"`
	Env           map[string]string `json:"env,omitempty" jsonschema:"description=Environment variables to set for the MCP server"`
	Args          []string          `json:"args,omitempty" jsonschema:"description=Arguments to pass to the MCP server command"`
	Type          MCPType           `json:"type" jsonschema:"required,description=Type of MCP connection,enum=stdio,enum=sse,enum=http,default=stdio"`
	URL           string            `json:"url,omitempty" jsonschema:"description=URL for HTTP or SSE MCP servers,format=uri,example=http://localhost:3000/mcp"`
	Disabled      bool              `json:"disabled,omitempty" jsonschema:"description=Whether this MCP server is disabled,default=false"`
	DisabledTools []string          `json:"disabled_tools,omitempty" jsonschema:"description=List of tools from this MCP server to disable,example=get-library-doc"`
	EnabledTools  []string          `json:"enabled_tools,omitempty" jsonschema:"description=Allow list of tools from this MCP server,example=get-library-doc"`
	Timeout       int               `json:"timeout,omitempty" jsonschema:"description=Timeout in seconds for MCP server connections,default=10,example=30,example=60,example=120"`

	Headers map[string]string `json:"headers,omitempty" jsonschema:"description=HTTP headers for HTTP/SSE MCP servers"`
}

type TUIOptions struct {
	CompactMode bool   `json:"compact_mode,omitempty" jsonschema:"description=Enable compact mode for the TUI interface,default=false"`
	DiffMode    string `json:"diff_mode,omitempty" jsonschema:"description=Diff mode for the TUI interface,enum=unified,enum=split"`

	Language    string      `json:"language,omitempty" jsonschema:"description=UI display language,enum=en,enum=zh-CN,default=zh-CN"`
	Completions Completions `json:"completions,omitzero" jsonschema:"description=Completions UI options"`
	Transparent *bool       `json:"transparent,omitempty" jsonschema:"description=Enable transparent background for the TUI interface,default=false"`
	Scrollbar   string      `json:"scrollbar,omitempty" jsonschema:"description=Chat scrollbar visibility,enum=default,enum=always,enum=never,default=default"`
}

type Completions struct {
	MaxDepth *int `json:"max_depth,omitempty" jsonschema:"description=Maximum depth for the ls tool,default=0,example=10"`
	MaxItems *int `json:"max_items,omitempty" jsonschema:"description=Maximum number of items to return for the ls tool,default=1000,example=100"`
}

func (c Completions) Limits() (depth, items int) {
	return ptrValOr(c.MaxDepth, 0), ptrValOr(c.MaxItems, 0)
}

const (
	ScrollbarDefault = "default"
	ScrollbarAlways  = "always"
	ScrollbarNever   = "never"
)

type Permissions struct {
	AllowedTools []string `json:"allowed_tools,omitempty" jsonschema:"description=List of tools that don't require permission prompts,example=bash,example=view"`
}

type TrailerStyle string

const (
	TrailerStyleNone         TrailerStyle = "none"
	TrailerStyleCoAuthoredBy TrailerStyle = "co-authored-by"
	TrailerStyleAssistedBy   TrailerStyle = "assisted-by"
)

type Attribution struct {
	TrailerStyle  TrailerStyle `json:"trailer_style,omitempty" jsonschema:"description=Style of attribution trailer to add to commits,enum=none,enum=co-authored-by,enum=assisted-by,default=assisted-by"`
	CoAuthoredBy  *bool        `json:"co_authored_by,omitempty" jsonschema:"description=Deprecated: use trailer_style instead"`
	GeneratedWith bool         `json:"generated_with,omitempty" jsonschema:"description=Add Generated with tigerAgent line to commit messages and issues and PRs,default=true"`
}

// JSONSchemaExtend marks the co_authored_by field as deprecated in the schema.
func (Attribution) JSONSchemaExtend(schema *jsonschema.Schema) {
	if schema.Properties != nil {
		if prop, ok := schema.Properties.Get("co_authored_by"); ok {
			prop.Deprecated = true
		}
	}
}

// 注：原先的 WorkDirectory / Options.WorkDirectories 已移除。
// 工作目录的唯一数据源是 ADM 桌面端自己的 config.json 中的 agent_workdirs
// （Rust 侧 load_workdirs / save_workdirs_internal 读写），前端通过
// get_workdirs / add_workdir / remove_workdir / set_default_workdir 访问。
// tigerAgent.json 里的 options.work_directories 是历史遗留的重复副本，
// 没有任何读取方，保留只会造成两份数据不一致。

type Options struct {
	ContextPaths       []string    `json:"context_paths,omitempty" jsonschema:"description=Paths to files containing context information for the AI,example=.cursorrules,example=TIGERAGENT.md"`
	GlobalContextPaths []string    `json:"global_context_paths,omitempty" jsonschema:"description=Paths to files containing global context information for the AI,default=~/.config/tigerAgent/TIGERAGENT.md,default=~/.config/AGENTS.md"`
	SkillsPaths        []string    `json:"skills_paths,omitempty" jsonschema:"description=Paths to directories containing Agent Skills (folders with SKILL.md files),example=~/.config/tigerAgent/skills,example=./skills"`
	TUI                *TUIOptions `json:"tui,omitempty" jsonschema:"description=Terminal user interface options"`
	Debug              bool        `json:"debug,omitempty" jsonschema:"description=Enable debug logging,default=false"`
	// Anti "narrate-and-stop" resilience for small/local models: if the model
	// returns a non-empty finish_reason="stop" with no tool calls and never used
	// any tool this run, retry with a nudge that forces it to act.
	DisableNarrativeStopRetry bool `json:"disable_narrative_stop_retry,omitempty" jsonschema:"description=Disable the narrative-stop retry that re-prompts small/local models which stop with text but no tool calls. Default false (enabled),default=false"`
	MaxNarrativeStopRetries   int  `json:"max_narrative_stop_retries,omitempty" jsonschema:"description=Max times to retry a narrative stop before accepting it. Default 2,default=2"`
	// DataDirectory is where tigerAgent keeps per-project state such as
	// the SQLite database and workspace overrides. Relative paths are
	// resolved against the working directory; absolute paths are used
	// verbatim. After defaulting the stored value is always absolute.
	DataDirectory           string       `json:"data_directory,omitempty" jsonschema:"description=Directory for storing application data. Relative paths are resolved against the working directory; absolute paths are used as-is.,default=.tigerAgent,example=.tigerAgent"`
	DisabledTools           []string     `json:"disabled_tools,omitempty" jsonschema:"description=List of built-in tools to disable and hide from the agent,example=bash,example=sourcegraph"`
	DisableDefaultProviders bool         `json:"disable_default_providers,omitempty" jsonschema:"description=Ignore all default/embedded providers. When enabled\\, providers must be fully specified in the config file with base_url\\, models\\, and api_key - no merging with defaults occurs,default=false"`
	Attribution             *Attribution `json:"attribution,omitempty" jsonschema:"description=Attribution settings for generated content"`
	DisableMetrics          bool         `json:"disable_metrics,omitempty" jsonschema:"description=Disable sending metrics,default=false"`
	InitializeAs            string       `json:"initialize_as,omitempty" jsonschema:"description=Name of the context file to create/update during project initialization,default=AGENTS.md,example=AGENTS.md,example=TIGERAGENT.md,example=CLAUDE.md,example=docs/LLMs.md"`
	Progress                *bool        `json:"progress,omitempty" jsonschema:"description=Show indeterminate progress updates during long operations,default=true"`
	DisableNotifications    bool         `json:"disable_notifications,omitempty" jsonschema:"description=Deprecated: Use notification_style instead. Disable desktop notifications,default=false"`
	NotificationStyle       string       `json:"notification_style,omitempty" jsonschema:"description=Notification style to use. Options: auto (default), native, osc, bell, disabled. Auto selects based on environment: native for local sessions, osc for SSH (with automatic OSC 99/777 detection).,enum=auto,enum=native,enum=osc,enum=bell,enum=disabled,default=auto"`
	DisabledSkills          []string     `json:"disabled_skills,omitempty" jsonschema:"description=List of skill names to disable and hide from the agent,example=tigerAgent-config"`
	// BashAllowAll disables the bash command deny-list (sudo, apt, systemctl,
	// curl, ...), so the agent can run privileged and package-manager commands.
	// Off by default: the deny-list is the last guard rail against a model
	// running privileged or destructive commands unattended.
	BashAllowAll bool `json:"bash_allow_all,omitempty" jsonschema:"description=Disable the bash command deny-list so privileged and package-manager commands (sudo\\, apt\\, systemctl\\, curl\\, ...) can be executed. Only enable this on machines and projects you trust.,default=false"`
	// FactBlock pins a deterministic [Session Facts] block onto each summary:
	// files modified/created, commits, and the archived-entry range (#N) that
	// recall can fetch. Code-extracted, never model-written, so a path or
	// commit hash can no longer come back paraphrased. Default true.
	FactBlock *bool `json:"fact_block,omitempty" jsonschema:"description=Pin a deterministic [Session Facts] block onto summaries (files touched\\, commits\\, archived entry refs). Extracted from the message stream\\, never written by the model. Default true,default=true"`
	// FactBlockRead also lists the files the session read. Off by default:
	// lowest-signal category and the longest list.
	FactBlockRead bool `json:"fact_block_read,omitempty" jsonschema:"description=Include the Read category in the [Session Facts] block. Off by default: lowest signal and the longest list,default=false"`
	// ProjectMemorySync controls whether each compaction syncs its durable
	// anchors (constraints/decisions) into the cross-session project memory.
	// On by default: surviving session boundaries is the whole point of that
	// tier. Turning it off keeps existing entries injected into every turn
	// but stops a compaction from adding new ones.
	ProjectMemorySync *bool `json:"project_memory_sync,omitempty" jsonschema:"description=Sync durable constraints and decisions into the cross-session project memory during compaction. Existing entries stay injected when disabled. Default true,default=true"`
	// MaxSummarizeTokens is the compaction threshold, counted in committed
	// tokens (system prompt + tool schemas + history + recall): the agent
	// compacts first, then sends. Zero derives it from the model's window the
	// way it always did (62% at or below 64k, 70% above). A value above the
	// window's own derived guard is clamped to it, so it can only make
	// compaction earlier.
	MaxSummarizeTokens int64 `json:"max_summarize_tokens,omitempty" jsonschema:"description=Compaction threshold in tokens (system prompt + tool schemas + history). 0 derives it from the context window (62% at or below 64k, 70% above),default=0"`
	// ProjectTreeDepth bounds the directory depth of the <project_structure>
	// file-tree snapshot injected into every system prompt. It is a fixed
	// per-request cost that grows with the repository, so the snapshot stays
	// shallow by default (2 levels): the ls / glob / grep tools cover
	// anything deeper. 0 uses the default; values are clamped to 1-8.
	ProjectTreeDepth int `json:"project_tree_depth,omitempty" jsonschema:"description=Directory depth of the <project_structure> file-tree snapshot injected into the system prompt (fixed per-request cost). 0 uses the default of 2; values are clamped to 1-8,default=2"`
	// UndoCheckpoints is how many per-turn undo snapshots a session keeps.
	// Cross-turn undo restores the checkpoint of the turn being rolled back, so
	// this window is the file-level undo reach: turns older than it can only be
	// rolled back at the conversation level (messages deleted, files kept).
	// Each checkpoint is one full-working-tree commit, so a larger window grows
	// .git faster. 0 uses the built-in default (10); values above 100 clamp.
	UndoCheckpoints int `json:"undo_checkpoints,omitempty" jsonschema:"description=Number of per-turn undo snapshots kept per session (file-level undo reach). 0 uses the default of 10; values above 100 are clamped. Each snapshot is a full working-tree git commit, so larger values grow .git faster.,default=10"`
	// NoWriteNudgeAfter / NoWriteNudge2After / NoWriteHardStopAfter bound a run
	// that already changed the workspace and then keeps reading/verifying
	// without changing anything else. The first sends a soft reminder, the
	// second a last-call reminder, and the hard stop asks for one final summary
	// before ending the turn. A pure read-only task never trips them. 0 keeps
	// the defaults (10 / 15 / 30 steps).
	NoWriteNudgeAfter    int `json:"no_write_nudge_after,omitempty" jsonschema:"description=Steps without a workspace change after which the agent is reminded to act or summarize. 0 keeps the default of 10.,default=10"`
	NoWriteNudge2After   int `json:"no_write_nudge2_after,omitempty" jsonschema:"description=Steps without a workspace change after which the agent gets a last-call reminder before the hard stop. 0 keeps the default of 15.,default=15"`
	NoWriteHardStopAfter int `json:"no_write_hard_stop_after,omitempty" jsonschema:"description=Steps without a workspace change after which the agent is asked for a final summary and the turn ends. 0 keeps the default of 30.,default=30"`
	// NoWriteTimeBudgetMS is the wall-clock counterpart: a run that has not
	// changed the workspace for this long is treated like the step limit. Only
	// idle time counts: tool execution and model generation are excluded, so a
	// slow reasoning model is not penalised for thinking and long builds/tests
	// do not consume the budget. This keeps a slow model from being stopped
	// after a handful of very slow steps, while a fast one that spins through
	// many cheap steps is still bounded by the step limits above. A negative
	// value disables the wall-clock limit (the step cap still applies).
	NoWriteTimeBudgetMS int64 `json:"no_write_time_budget_ms,omitempty" jsonschema:"description=Milliseconds of idle time without a workspace change after which the no-write guard asks for a final summary and ends the turn. Idle excludes tool execution and model generation. 0 keeps the default of 300000 (5 minutes); a negative value disables the wall-clock limit (the step cap still applies).,default=300000"`
	// JobWaitTimeBudgetMS bounds how long one turn may wait on a still-running
	// background job before job_wait_guard pauses it. 0 keeps the default of
	// 3600000 (60 minutes); a negative value disables the wall-clock limit
	// (the quick-poll cap and the global step cap still apply).
	JobWaitTimeBudgetMS int64 `json:"job_wait_time_budget_ms,omitempty" jsonschema:"description=Milliseconds a turn may wait on a still-running background job before pausing. 0 keeps the default of 3600000 (60 minutes); a negative value disables the wall-clock limit (quick-poll and step caps still apply).,default=3600000"`
}

type MCPs map[string]MCPConfig

type MCP struct {
	Name string    `json:"name"`
	MCP  MCPConfig `json:"mcp"`
}

func (m MCPs) Sorted() []MCP {
	sorted := make([]MCP, 0, len(m))
	for k, v := range m {
		sorted = append(sorted, MCP{
			Name: k,
			MCP:  v,
		})
	}
	slices.SortFunc(sorted, func(a, b MCP) int {
		return strings.Compare(a.Name, b.Name)
	})
	return sorted
}

func (c *Config) EnabledMCPNames() []string {
	names := make([]string, 0, len(c.MCP))
	for name, m := range c.MCP {
		if !m.Disabled {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// ResolvedEnv returns m.Env with every value expanded through the
// given resolver. The returned slice is of the form "KEY=value" sorted
// by key so callers get deterministic output; the receiver's Env map is
// not mutated. On the first resolution failure it returns nil and an
// error that identifies the offending key; the inner resolver error is
// already sanitized by ResolveValue and is wrapped with %w so
// errors.Is/As continues to work. Callers are expected to surface it
// (for MCP, via StateError on the status card) rather than silently
// spawn the server with an empty credential.
//
// The resolver choice matters: in server mode pass the shell resolver
// so $VAR / $(cmd) expand; in client mode pass IdentityResolver so the
// template is forwarded verbatim and expansion happens on the server.
func (m MCPConfig) ResolvedEnv(r VariableResolver) ([]string, error) {
	return resolveEnvs(m.Env, r)
}

// ResolvedArgs returns m.Args with every element expanded through the
// given resolver. A fresh slice is allocated; m.Args is never mutated.
// On the first resolution failure it returns nil and an error
// identifying the offending positional index; the inner resolver error
// is already sanitized by ResolveValue and is wrapped with %w so
// errors.Is/As continues to work.
//
// See ResolvedEnv for guidance on picking a resolver.
func (m MCPConfig) ResolvedArgs(r VariableResolver) ([]string, error) {
	if len(m.Args) == 0 {
		return nil, nil
	}
	out := make([]string, len(m.Args))
	for i, a := range m.Args {
		v, err := r.ResolveValue(a)
		if err != nil {
			return nil, fmt.Errorf("arg %d: %w", i, err)
		}
		out[i] = v
	}
	return out, nil
}

func (m MCPConfig) ResolvedURL(r VariableResolver) (string, error) {
	if m.URL == "" {
		return "", nil
	}
	v, err := r.ResolveValue(m.URL)
	if err != nil {
		return "", fmt.Errorf("url: %w", err)
	}
	return v, nil
}

func (m MCPConfig) ResolvedHeaders(r VariableResolver) (map[string]string, error) {
	if len(m.Headers) == 0 {
		return map[string]string{}, nil
	}
	out := make(map[string]string, len(m.Headers))
	keys := make([]string, 0, len(m.Headers))
	for k := range m.Headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v, err := r.ResolveValue(m.Headers[k])
		if err != nil {
			return nil, fmt.Errorf("header %s: %w", k, err)
		}
		if v == "" {
			continue
		}
		out[k] = v
	}
	return out, nil
}

type Agent struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Disabled    bool   `json:"disabled,omitempty"`

	AllowedTools []string `json:"allowed_tools,omitempty"`

	AllowedMCP map[string][]string `json:"allowed_mcp,omitempty"`

	ContextPaths []string `json:"context_paths,omitempty"`
}

type Tools struct {
	Ls   ToolLs   `json:"ls,omitzero"`
	Grep ToolGrep `json:"grep,omitzero"`
	Glob ToolGlob `json:"glob,omitzero"`
}

type ToolLs struct {
	MaxDepth *int `json:"max_depth,omitempty" jsonschema:"description=Maximum depth for the ls tool,default=0,example=10"`
	MaxItems *int `json:"max_items,omitempty" jsonschema:"description=Maximum number of items to return for the ls tool,default=1000,example=100"`
}

func (t ToolLs) Limits() (depth, items int) {
	return ptrValOr(t.MaxDepth, 0), ptrValOr(t.MaxItems, 0)
}

const defaultToolMaxResults = 100

type ToolGrep struct {
	Timeout    *time.Duration `json:"timeout,omitempty" jsonschema:"description=Timeout for the grep tool call,default=5s,example=10s"`
	MaxResults *int           `json:"max_results,omitempty" jsonschema:"description=Maximum number of matches returned by the grep tool,default=100,example=50"`
}

func (t ToolGrep) GetTimeout() time.Duration {
	return ptrValOr(t.Timeout, 5*time.Second)
}

func (t ToolGrep) GetMaxResults() int {
	if t.MaxResults == nil || *t.MaxResults <= 0 {
		return defaultToolMaxResults
	}
	return *t.MaxResults
}

type ToolGlob struct {
	Timeout    *time.Duration `json:"timeout,omitempty" jsonschema:"description=Timeout for the glob tool call,default=30s,example=10s"`
	MaxResults *int           `json:"max_results,omitempty" jsonschema:"description=Maximum number of files returned by the glob tool,default=100,example=200"`
}

func (t ToolGlob) GetTimeout() time.Duration {
	return ptrValOr(t.Timeout, 30*time.Second)
}

func (t ToolGlob) GetMaxResults() int {
	if t.MaxResults == nil || *t.MaxResults <= 0 {
		return defaultToolMaxResults
	}
	return *t.MaxResults
}

type HookConfig struct {
	Name    string `json:"name,omitempty" jsonschema:"description=Friendly display name shown in the TUI for this hook"`
	Matcher string `json:"matcher,omitempty" jsonschema:"description=Regex pattern tested against the tool name. Empty means match all tools."`
	Command string `json:"command" jsonschema:"required,description=Shell command to execute when the hook fires"`
	Timeout int    `json:"timeout,omitempty" jsonschema:"description=Timeout in seconds for the hook command,default=30"`
}

func (h *HookConfig) DisplayName() string {
	if h.Name != "" {
		return h.Name
	}
	return h.Command
}

func (h *HookConfig) TimeoutDuration() time.Duration {
	if h.Timeout <= 0 {
		return 30 * time.Second
	}
	return time.Duration(h.Timeout) * time.Second
}

// Config holds the configuration for tigerAgent.
type Config struct {
	Schema string `json:"$schema,omitempty"`

	// ActiveModel is the single model used for all agent work. When unset,
	// the config defaults to the local provider (see resolveActiveModel).
	ActiveModel SelectedModel `json:"model,omitempty" jsonschema:"description=The active model used for all agent work,example={\"model\":\"gpt-4o\",\"provider\":\"openai\"}"`

	// AgentVisionModel selects the multimodal model used to describe images
	// for text-only main models (the vision bridge). Format matches
	// SelectedModel: {provider, model}. Unset defaults to the built-in
	// tigerAgent/adm-models.
	AgentVisionModel *SelectedModel `json:"agent_vision_model,omitempty" jsonschema:"description=The multimodal model used to recognize images for text-only main models,example={\"model\":\"adm-models\",\"provider\":\"tigerAgent\"}"`

	// RecentModels is the list of recently used models, stored in the data
	// directory config.
	RecentModels []SelectedModel `json:"recent_models,omitempty" jsonschema:"-"`

	// The providers that are configured
	Providers *csync.Map[string, ProviderConfig] `json:"providers,omitempty" jsonschema:"description=AI provider configurations"`

	MCP MCPs `json:"mcp,omitempty" jsonschema:"description=Model Context Protocol server configurations"`

	Options *Options `json:"options,omitempty" jsonschema:"description=General application options"`

	Permissions *Permissions `json:"permissions,omitempty" jsonschema:"description=Permission settings for tool usage"`

	Tools Tools `json:"tools,omitzero" jsonschema:"description=Tool configurations"`

	Hooks map[string][]HookConfig `json:"hooks,omitempty" jsonschema:"description=User-defined shell commands that fire on hook events (e.g. PreToolUse)"`

	// AgentProxy is the HTTP proxy configuration for tigerAgent's outbound
	// LLM requests and agent HTTP tools. Written by the desktop settings
	// page into tigerAgent.json's top-level agent_proxy field.
	AgentProxy *AgentProxyConfig `json:"agent_proxy,omitempty"`

	// Desktop holds desktop-client settings (working directories, local
	// model launch params, UI preferences) shared by ADM and ADM-Go. It
	// lives only in the global admAgent.json and is managed through the
	// /v1/settings API; workspace configs cannot override it.
	Desktop *DesktopSettings `json:"desktop,omitempty" jsonschema:"description=Desktop client settings shared by ADM and ADM-Go (managed through /v1/settings)"`

	// WorkDirectories is the server-side work directory list. The desktop
	// picker reads it through GET /v1/settings; every path is interpreted on
	// the server host (a remote desktop cannot open its own folders).
	WorkDirectories []WorkDirEntry `json:"work_directories,omitempty"`

	// Browser configures the built-in headless browser tool. It is off by
	// default so the tool catalogue does not grow for users who never debug
	// web pages.
	Browser *BrowserConfig `json:"browser,omitempty" jsonschema:"description=Built-in browser debugging tool configuration"`

	Agents map[string]Agent `json:"-"`
}

// AgentProxyConfig holds HTTP proxy settings for tigerAgent.
type AgentProxyConfig struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
}

// DesktopSettings is the top-level "desktop" section of the global
// admAgent.json. See doc/plans/config-server-centralization-plan.md.
type DesktopSettings struct {
	Workdirs        []DesktopWorkdir     `json:"workdirs,omitempty" jsonschema:"description=Desktop working directories. The default entry is unique and cannot be removed directly"`
	LaunchParams    *DesktopLaunchParams `json:"launch_params,omitempty" jsonschema:"description=Local model launch parameters shared by desktop clients"`
	UI              *DesktopUISettings   `json:"ui,omitempty" jsonschema:"description=Desktop UI preferences shared by desktop clients"`
	DebugLogging    bool                 `json:"debug_logging,omitempty" jsonschema:"description=Enable desktop debug logging (adm-desktop.jsonl). Default false"`
	MigratedSources []string             `json:"migrated_sources,omitempty" jsonschema:"description=Legacy desktop config sources already imported (adm / adm-go)"`
}

// DesktopWorkdir is one entry of desktop.workdirs.
type DesktopWorkdir struct {
	Path      string `json:"path" jsonschema:"required,description=Working directory path"`
	IsDefault bool   `json:"is_default,omitempty" jsonschema:"description=Whether this entry is the default working directory"`
}

// DesktopLaunchParams is desktop.launch_params: the local llama.cpp launch
// parameters edited in the desktop settings page.
type DesktopLaunchParams struct {
	CtxSize           int      `json:"ctx_size,omitempty" jsonschema:"description=Context size for the local model,default=25600"`
	Port              int      `json:"port,omitempty" jsonschema:"description=Local model server port (legacy compatibility field),default=5678"`
	Host              string   `json:"host,omitempty" jsonschema:"description=Local model bind address,default=127.0.0.1"`
	MultiGPU          bool     `json:"multi_gpu,omitempty" jsonschema:"description=Enable multi-GPU splitting,default=false"`
	SplitMode         string   `json:"split_mode,omitempty" jsonschema:"description=llama.cpp --split-mode (none/layer/row/tensor),default=layer"`
	TensorSplit       string   `json:"tensor_split,omitempty" jsonschema:"description=Comma separated GPU split ratios (llama.cpp --tensor-split)"`
	MainGPU           int      `json:"main_gpu,omitempty" jsonschema:"description=Main GPU index (llama.cpp --main-gpu),default=0"`
	Device            string   `json:"device,omitempty" jsonschema:"description=Device list for offload (llama.cpp --device)"`
	ExcludeIntegrated bool     `json:"exclude_integrated,omitempty" jsonschema:"description=Exclude integrated GPUs when selecting devices,default=false"`
	Reasoning         string   `json:"reasoning,omitempty" jsonschema:"description=Reasoning mode passed to llama.cpp (auto/on/off),default=auto"`
	Temperature       *float64 `json:"temperature,omitempty" jsonschema:"description=Sampling temperature (llama.cpp --temp); null uses the server default"`
}

// DesktopSkillMeta records where a desktop-installed skill came from.
type DesktopSkillMeta struct {
	Sources   []string `json:"sources,omitempty" jsonschema:"description=Skill source scopes (global/project)"`
	StoreName string   `json:"store_name,omitempty" jsonschema:"description=Original skill directory/store name"`
}

// DesktopUISettings is desktop.ui: UI preferences shared by desktop clients.
type DesktopUISettings struct {
	Theme         string                      `json:"theme,omitempty" jsonschema:"description=Desktop theme name,default=vscode"`
	Language      string                      `json:"language,omitempty" jsonschema:"description=UI language (zh/en),default=zh"`
	LiveReasoning bool                        `json:"live_reasoning,omitempty" jsonschema:"description=Render reasoning tokens live instead of on expand,default=false"`
	StatsSort     string                      `json:"stats_sort,omitempty" jsonschema:"description=Stats page sort key,default=tokens"`
	DecisionModes map[string]string           `json:"decision_modes,omitempty" jsonschema:"description=Per-session decision output modes"`
	Skills        map[string]DesktopSkillMeta `json:"skills,omitempty" jsonschema:"description=Desktop skill bookkeeping keyed by skill real name"`
}

// WorkDirEntry is one entry of the server-side work directory list
// (top-level work_directories). It replaces the desktop-local agent_workdirs
// list so that every path is resolved on the server host.
type WorkDirEntry struct {
	Path      string `json:"path"`
	IsDefault bool   `json:"is_default,omitempty"`
}

// UnmarshalJSON decodes a Config, tolerating a malformed "recent_models"
// field. Historically recent_models is a JSON array of SelectedModel. If a
// config file stores it as a JSON object (or any other non-array type) the
// standard unmarshal would fail the entire load. To stay resilient we drop a
// non-array recent_models instead of aborting startup.
func (c *Config) UnmarshalJSON(data []byte) error {
	// If recent_models is present but not a JSON array, strip it before
	// decoding so the standard unmarshaler never sees the malformed value.
	if raw := gjson.GetBytes(data, "recent_models"); raw.Exists() && !raw.IsArray() {
		stripped, err := sjson.Delete(string(data), "recent_models")
		if err == nil {
			data = []byte(stripped)
		}
	}

	type plain Config
	aux := plain{}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*c = Config(aux)
	return nil
}

func (c *Config) cloneForWrite() *Config {
	nc := *c
	nc.RecentModels = slices.Clone(c.RecentModels)
	nc.MCP = maps.Clone(c.MCP)
	if c.Options != nil {
		opts := *c.Options
		if c.Options.TUI != nil {
			tui := *c.Options.TUI
			opts.TUI = &tui
		}
		nc.Options = &opts
	}
	if c.Desktop != nil {
		nc.Desktop = cloneDesktopSettings(c.Desktop)
	}
	return &nc
}

func (c *Config) ensureTUI() *TUIOptions {
	if c.Options == nil {
		c.Options = &Options{}
	}
	if c.Options.TUI == nil {
		c.Options.TUI = &TUIOptions{}
	}
	return c.Options.TUI
}

func (c *Config) EnabledProviders() []ProviderConfig {
	var enabled []ProviderConfig
	for p := range c.Providers.Seq() {
		if !p.Disable {
			enabled = append(enabled, p)
		}
	}
	return enabled
}

func (c *Config) IsConfigured() bool {
	return len(c.EnabledProviders()) > 0
}

func (c *Config) GetModel(provider, model string) *ModelInfo {
	if providerConfig, ok := c.Providers.Get(provider); ok {
		for _, m := range providerConfig.Models {
			if m.ID == model {
				return &m
			}
		}
	}
	return nil
}

func (c *Config) GetActiveProvider() *ProviderConfig {
	if c.ActiveModel.Provider == "" {
		return nil
	}
	if providerConfig, ok := c.Providers.Get(c.ActiveModel.Provider); ok {
		return &providerConfig
	}
	return nil
}

func (c *Config) ActiveModelInfo() *ModelInfo {
	if c.ActiveModel.Provider == "" || c.ActiveModel.Model == "" {
		return nil
	}
	return c.GetModel(c.ActiveModel.Provider, c.ActiveModel.Model)
}

const maxRecentModelsPerType = 5

func allToolNames() []string {
	return []string{
		"agent",
		"bash",
		"tigerAgent_info",
		"tigerAgent_logs",
		"job_output",
		"job_kill",
		"download",
		"edit",
		"multiedit",
		"fetch",
		"web_search",
		"agentic_fetch",
		"glob",
		"grep",
		"ls",
		"sourcegraph",
		"todos",
		"view",
		"write",
		"list_mcp_resources",
		"read_mcp_resource",
	}
}

func resolveAllowedTools(allTools []string, disabledTools []string) []string {
	if disabledTools == nil {
		return allTools
	}
	// filter out disabled tools (exclude mode)
	return filterSlice(allTools, disabledTools, false)
}

func resolveReadOnlyTools(tools []string) []string {
	readOnlyTools := []string{"glob", "grep", "ls", "sourcegraph", "view"}
	// filter to only include tools that are in allowedtools (include mode)
	return filterSlice(tools, readOnlyTools, true)
}

func filterSlice(data []string, mask []string, include bool) []string {
	var filtered []string
	for _, s := range data {
		// if include is true, we include items that ARE in the mask
		// if include is false, we include items that are NOT in the mask
		if include == slices.Contains(mask, s) {
			filtered = append(filtered, s)
		}
	}
	return filtered
}

func (c *Config) SetupAgents() {
	names := allToolNames()
	if c.BrowserToolsEnabled() {
		names = append(names, BrowserToolName)
	}
	allowedTools := resolveAllowedTools(names, c.Options.DisabledTools)

	agents := map[string]Agent{
		AgentCoder: {
			ID:           AgentCoder,
			Name:         "Coder",
			ContextPaths: c.Options.ContextPaths,
			AllowedTools: allowedTools,
		},

		AgentTask: {
			ID:           AgentTask,
			Name:         "Task",
			Description:  "An agent that helps with searching for context and finding implementation details.",
			ContextPaths: c.Options.ContextPaths,
			AllowedTools: resolveReadOnlyTools(allowedTools),
			// NO MCPs by default
			AllowedMCP: map[string][]string{},
		},
	}
	c.Agents = agents
}

func (c *ProviderConfig) TestConnection(resolver VariableResolver) error {
	var (
		providerID = c.ID
		testURL    = ""
		headers    = make(map[string]string)
		apiKey, _  = resolver.ResolveValue(c.APIKey)
	)

	switch providerID {
	case "minimax", "minimax-china":
		return nil
	case "alibaba-singapore":
		if !strings.HasPrefix(apiKey, "sk-") {
			return fmt.Errorf("invalid API key format for provider %s", c.ID)
		}
		return nil
	}

	switch c.Protocol {
	case ProtocolOpenAI, ProtocolOpenAICompat, ProtocolOpenRouter:
		baseURL, _ := resolver.ResolveValue(c.BaseURL)
		baseURL = cmp.Or(baseURL, "https://api.openai.com/v1")

		switch providerID {
		case "openrouter":
			testURL = baseURL + "/credits"
		case "opencode-go":
			testURL = strings.Replace(baseURL, "/go", "", 1) + "/models"
		default:
			testURL = baseURL + "/models"
		}

		headers["Authorization"] = "Bearer " + apiKey
	case ProtocolAnthropic:
		baseURL, _ := resolver.ResolveValue(c.BaseURL)
		baseURL = cmp.Or(baseURL, "https://api.anthropic.com/v1")

		switch providerID {
		case "kimi-coding":
			testURL = baseURL + "/v1/models"
		default:
			testURL = baseURL + "/models"
		}

		headers["x-api-key"] = apiKey
		headers["anthropic-version"] = "2023-06-01"
	case ProtocolGoogle:
		baseURL, _ := resolver.ResolveValue(c.BaseURL)
		baseURL = cmp.Or(baseURL, "https://generativelanguage.googleapis.com")
		testURL = baseURL + "/v1beta/models?key=" + url.QueryEscape(apiKey)
	case ProtocolBedrock:
		if strings.HasPrefix(apiKey, "ABSK") {
			return nil
		}
		return errors.New("not a valid bedrock api key")
	case ProtocolVercel:
		if strings.HasPrefix(apiKey, "vck_") {
			return nil
		}
		return errors.New("not a valid vercel api key")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := func() *http.Client {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = httpproxy.ProxyFunc()
		return &http.Client{Transport: t}
	}()
	req, err := http.NewRequestWithContext(ctx, "GET", testURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create request for provider %s: %w", c.ID, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for k, v := range c.ExtraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to create request for provider %s: %w", c.ID, err)
	}
	defer resp.Body.Close()

	switch providerID {
	case "zai":
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("failed to connect to provider %s: %s", c.ID, resp.Status)
		}
	default:
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("failed to connect to provider %s: %s", c.ID, resp.Status)
		}
	}
	return nil
}

func resolveEnvs(envs map[string]string, r VariableResolver) ([]string, error) {
	if len(envs) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(envs))
	for k := range envs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	res := make([]string, 0, len(envs))
	for _, k := range keys {
		v, err := r.ResolveValue(envs[k])
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		res = append(res, fmt.Sprintf("%s=%s", k, v))
	}
	return res, nil
}

func ptrValOr[T any](t *T, el T) T {
	if t == nil {
		return el
	}
	return *t
}
