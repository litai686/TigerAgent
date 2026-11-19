package proto

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/decision"
	"github.com/tigerAgent/tigerAgent/internal/lsp"
	"github.com/tigerAgent/tigerAgent/internal/lsp/managed"
)

// Workspace represents a running app.App workspace with its associated
// resources and state.
type Workspace struct {
	ID       string         `json:"id"`
	Path     string         `json:"path"`
	YOLO     bool           `json:"yolo,omitempty"`
	Debug    bool           `json:"debug,omitempty"`
	DataDir  string         `json:"data_dir,omitempty"`
	Version  string         `json:"version,omitempty"`
	ClientID string         `json:"client_id,omitempty"`
	Config   *config.Config `json:"config,omitempty"`
	Env      []string       `json:"env,omitempty"`
	// Skills carries the snapshot of skill discovery state at workspace
	// creation time. Subsequent updates flow through the SSE event
	// stream.
	Skills []SkillState `json:"skills,omitempty"`
}

// Error represents an error response.
type Error struct {
	Message string `json:"message"`
}

// ConfigChanged is published whenever the workspace's configuration is
// mutated by a backend operation. Clients react by re-fetching the
// workspace snapshot so cached config stays in sync across subscribers.
type ConfigChanged struct {
	WorkspaceID string `json:"workspace_id"`
}

// CurrentSession is the request body for the per-client
// current-session endpoint. An empty SessionID clears the entry.
type CurrentSession struct {
	SessionID string `json:"session_id"`
}

// RunComplete is the authoritative end-of-run signal for a session,
// emitted exactly once per top-level agent turn after all message
// updates for the turn have flushed. Clients that need a reliable
// completion contract (notably non-interactive clients in client/server mode)
// should listen for this event filtered by RunID (preferred) — or
// by SessionID when no RunID was supplied — and use Text and
// MessageID to reconcile any output they have already streamed from
// earlier message events. Error is non-empty when the run terminated
// with an error; Cancelled is true when terminated due to context
// cancellation.
//
// RunID echoes the value the caller set on AgentMessage.RunID. It is
// the only safe correlator when the caller's prompt was queued
// behind a busy session: another turn's RunComplete for the same
// SessionID may arrive first, and filtering by SessionID alone
// would terminate the caller before its own turn ran.
type RunComplete struct {
	SessionID string `json:"session_id"`
	RunID     string `json:"run_id,omitempty"`
	MessageID string `json:"message_id"`
	Text      string `json:"text,omitempty"`
	Error     string `json:"error,omitempty"`
	Cancelled bool   `json:"cancelled,omitempty"`
	// EmptyOutput is true when the run ended normally but produced no
	// usable output (no text, no tool call). Clients surface it instead
	// of treating the turn as a silent success.
	EmptyOutput bool `json:"empty_output,omitempty"`
	// IncompleteTodos is the number of todo items still pending/in_progress
	// when the run ended normally. Clients warn the user that the task list
	// was not finished even though the turn produced a final answer.
	IncompleteTodos int `json:"incomplete_todos,omitempty"`
}

// SkillInfo describes a visible skill exposed to a frontend.
type SkillInfo struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Label         string `json:"label"`
	Source        string `json:"source"`
	UserInvocable bool   `json:"user_invocable"`
}

// ReadSkillRequest is the request body for reading a skill's content.
type ReadSkillRequest struct {
	SkillID string `json:"skill_id"`
}

// ReadSkillResponse is the response for reading a skill's content.
type ReadSkillResponse struct {
	Content []byte          `json:"content"`
	Result  SkillReadResult `json:"result"`
}

// SkillReadResult holds metadata about a skill returned alongside its
// content.
type SkillReadResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
	Builtin     bool   `json:"builtin"`
}

// AgentInfo represents information about the agent.
type AgentInfo struct {
	IsBusy   bool                 `json:"is_busy"`
	IsReady  bool                 `json:"is_ready"`
	Model    config.ModelInfo     `json:"model"`
	ModelCfg config.SelectedModel `json:"model_cfg"`
}

// IsZero checks if the AgentInfo is zero-valued.
func (a AgentInfo) IsZero() bool {
	return !a.IsBusy && !a.IsReady && a.Model.ID == ""
}

// AgentMessage represents a message sent to the agent.
//
// RunID, when non-empty, is echoed back on the [RunComplete] event
// emitted for the resulting turn. Callers that need to correlate a
// specific SendMessage with its terminal event (notably
// non-interactive clients, which may attach to a busy session whose currently
// running turn finishes first) should set it to a fresh unique
// value before the request. Server-side propagation flows through
// agent.WithRunID on the request context into the
// SessionAgentCall; it is preserved across the busy-session queue.
// When empty the resulting RunComplete carries an empty RunID and
// callers must fall back to SessionID-only filtering, which
// remains correct only when no other turns are in flight for the
// same session.
type AgentMessage struct {
	SessionID   string        `json:"session_id"`
	RunID       string        `json:"run_id,omitempty"`
	Prompt      string        `json:"prompt"`
	Attachments []Attachment  `json:"attachments,omitempty"`
	Decision    *DecisionSpec `json:"decision,omitempty"`
}

// DecisionSpec opts a single run into the server-side decision mode: the turn
// runs as a dedicated single-shot decision turn (no tools, no nudges, one
// structured result required) instead of the normal agentic loop.
//
// Omitting it keeps the request byte-for-byte identical to the previous
// behaviour, so clients that never send it (e.g. the TUI) are unaffected.
type DecisionSpec struct {
	// Mode is one of auto, choice, bool, score.
	Mode string `json:"mode"`
	// ToolPolicy is currently limited to "none" (a decision turn is an
	// answer, not an execution).
	ToolPolicy string `json:"tool_policy,omitempty"`
	// StructuredOutput is "auto" (default) or "off".
	StructuredOutput string `json:"structured_output,omitempty"`
}

// ToSpec converts the wire-level decision spec into the agent-side domain type.
// A nil receiver maps to nil, i.e. an ordinary turn.
func (d *DecisionSpec) ToSpec() *decision.Spec {
	if d == nil {
		return nil
	}
	return &decision.Spec{
		Mode:             d.Mode,
		ToolPolicy:       d.ToolPolicy,
		StructuredOutput: d.StructuredOutput,
	}
}

// ShellCommandRequest represents a request to run a shell command directly.
type ShellCommandRequest struct {
	SessionID string `json:"session_id"`
	Command   string `json:"command"`
	TermWidth int    `json:"term_width,omitempty"`
}

// ShellCommandResponse represents the result of a direct shell command.
type ShellCommandResponse struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

// AgentSession represents a session with its busy status.
type AgentSession struct {
	Session
	IsBusy bool `json:"is_busy"`
}

// IsZero checks if the AgentSession is zero-valued.
func (a AgentSession) IsZero() bool {
	return a.ID == "" && !a.IsBusy
}

// PermissionAction represents an action taken on a permission request.
type PermissionAction string

const (
	PermissionAllow           PermissionAction = "allow"
	PermissionAllowForSession PermissionAction = "allow_session"
	PermissionDeny            PermissionAction = "deny"
)

// MarshalText implements the [encoding.TextMarshaler] interface.
func (p PermissionAction) MarshalText() ([]byte, error) {
	return []byte(p), nil
}

// UnmarshalText implements the [encoding.TextUnmarshaler] interface.
func (p *PermissionAction) UnmarshalText(text []byte) error {
	*p = PermissionAction(text)
	return nil
}

// PermissionGrant represents a permission grant request.
type PermissionGrant struct {
	Permission PermissionRequest `json:"permission"`
	Action     PermissionAction  `json:"action"`
}

// PermissionGrantResponse is the server's response to a permission
// grant call. Resolved is true when this call resolved the pending
// request, and false when the request had already been resolved by a
// previous caller (e.g., another client in a multi-subscriber UI). A
// false value is not an error.
type PermissionGrantResponse struct {
	Resolved bool `json:"resolved"`
}

// PermissionSkipRequest represents a request to skip permission prompts.
type PermissionSkipRequest struct {
	Skip bool `json:"skip"`
}

// LSPEventType represents the type of LSP event.
type LSPEventType string

const (
	LSPEventStateChanged       LSPEventType = "state_changed"
	LSPEventDiagnosticsChanged LSPEventType = "diagnostics_changed"
	LSPEventInstallProgress    LSPEventType = "install_progress"
	LSPEventJobFinished        LSPEventType = "job_finished"
)

// MarshalText implements the [encoding.TextMarshaler] interface.
func (e LSPEventType) MarshalText() ([]byte, error) {
	return []byte(e), nil
}

// UnmarshalText implements the [encoding.TextUnmarshaler] interface.
func (e *LSPEventType) UnmarshalText(data []byte) error {
	*e = LSPEventType(data)
	return nil
}

// LSPEvent represents an event in the LSP system.
type LSPEvent struct {
	Type            LSPEventType         `json:"type"`
	Name            string               `json:"name"`
	State           lsp.ServerState      `json:"state"`
	Error           error                `json:"error,omitempty"`
	ErrorType       string               `json:"error_type,omitempty"`
	Reason          string               `json:"reason,omitempty"`
	Fix             *managed.Fix         `json:"fix,omitempty"`
	Guide           *managed.Guide       `json:"guide,omitempty"`
	Runtime         *managed.RuntimeInfo `json:"runtime,omitempty"`
	ServerVersion   string               `json:"server_version,omitempty"`
	Managed         bool                 `json:"managed,omitempty"`
	Job             *managed.JobInfo     `json:"job,omitempty"`
	DiagnosticCount int                  `json:"diagnostic_count,omitempty"`
}

// MarshalJSON implements the [json.Marshaler] interface.
func (e LSPEvent) MarshalJSON() ([]byte, error) {
	type Alias LSPEvent
	return json.Marshal(&struct {
		Error string `json:"error,omitempty"`
		Alias
	}{
		Error: func() string {
			if e.Error != nil {
				return e.Error.Error()
			}
			return ""
		}(),
		Alias: Alias(e),
	})
}

// UnmarshalJSON implements the [json.Unmarshaler] interface.
func (e *LSPEvent) UnmarshalJSON(data []byte) error {
	type Alias LSPEvent
	aux := &struct {
		Error string `json:"error,omitempty"`
		Alias
	}{
		Alias: Alias(*e),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*e = LSPEvent(aux.Alias)
	if aux.Error != "" {
		e.Error = errors.New(aux.Error)
	}
	return nil
}

// LSPClientInfo holds information about an LSP client's state.
type LSPClientInfo struct {
	Name            string               `json:"name"`
	State           lsp.ServerState      `json:"state"`
	Error           error                `json:"error,omitempty"`
	ErrorType       string               `json:"error_type,omitempty"`
	Reason          string               `json:"reason,omitempty"`
	Fix             *managed.Fix         `json:"fix,omitempty"`
	Guide           *managed.Guide       `json:"guide,omitempty"`
	Runtime         *managed.RuntimeInfo `json:"runtime,omitempty"`
	ServerVersion   string               `json:"server_version,omitempty"`
	Managed         bool                 `json:"managed,omitempty"`
	DiagnosticCount int                  `json:"diagnostic_count,omitempty"`
	ConnectedAt     time.Time            `json:"connected_at"`
}

// MarshalJSON implements the [json.Marshaler] interface.
func (i LSPClientInfo) MarshalJSON() ([]byte, error) {
	type Alias LSPClientInfo
	return json.Marshal(&struct {
		Error string `json:"error,omitempty"`
		Alias
	}{
		Error: func() string {
			if i.Error != nil {
				return i.Error.Error()
			}
			return ""
		}(),
		Alias: Alias(i),
	})
}

// UnmarshalJSON implements the [json.Unmarshaler] interface.
func (i *LSPClientInfo) UnmarshalJSON(data []byte) error {
	type Alias LSPClientInfo
	aux := &struct {
		Error string `json:"error,omitempty"`
		Alias
	}{
		Alias: Alias(*i),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*i = LSPClientInfo(aux.Alias)
	if aux.Error != "" {
		i.Error = errors.New(aux.Error)
	}
	return nil
}

// LSPFixTarget describes one language server known to the LSP fix panel:
// Command/Requires when the server can install it itself, otherwise a manual
// install Hint plus a documentation URL.
type LSPFixTarget struct {
	Name     string `json:"name"`
	Command  string `json:"command,omitempty"`
	Requires string `json:"requires,omitempty"`
	Hint     string `json:"hint,omitempty"`
	URL      string `json:"url,omitempty"`
}

// LSPFixResult reports the state of an install-and-start repair. Installs run
// asynchronously on the server (they can take minutes), so Running=true means
// the caller should poll again; a finished job reports State (and Error when
// the install or the start failed).
type LSPFixResult struct {
	Name    string          `json:"name"`
	Running bool            `json:"running"`
	State   lsp.ServerState `json:"state"`
	Output  string          `json:"output,omitempty"`
	Error   string          `json:"error,omitempty"`
}

// ProjectAnchor is one cross-session project-memory entry: a durable
// constraint or decision that outlives a single session.
type ProjectAnchor struct {
	Kind      string  `json:"kind"` // "constraint" | "decision"
	Key       string  `json:"key"`
	Value     string  `json:"value"`
	Why       string  `json:"why,omitempty"`
	Source    string  `json:"source,omitempty"`
	Salience  float64 `json:"salience,omitempty"`
	UpdatedAt int64   `json:"updated_at,omitempty"`
}

// ProjectMemoryRequest carries the complete edited anchor list; the server
// replaces its project memory with it.
type ProjectMemoryRequest struct {
	Anchors []ProjectAnchor `json:"anchors"`
}

// GitInfo reports whether a workspace directory exists and is a git work tree,
// as seen from the server host (the desktop may be on another machine).
type GitInfo struct {
	Path         string `json:"path"`
	Exists       bool   `json:"exists"`
	GitInstalled bool   `json:"git_installed"`
	IsRepo       bool   `json:"is_repo"`
}
