package proto

import (
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/decision"
)

// Workspace represents a running app.App workspace with its associated
// resources and state.
type Workspace struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	// Exists reports whether Path still resolves to a directory on the
	// server host. It is computed on every response (live stat): a
	// workspace whose directory was deleted stays alive until its last SSE
	// stream detaches, and clients use this flag to hide it instead of
	// surfacing a project that can no longer be opened.
	Exists   bool           `json:"exists"`
	Debug    bool           `json:"debug,omitempty"`
	DataDir  string         `json:"data_dir,omitempty"`
	Version  string         `json:"version,omitempty"`
	ClientID string         `json:"client_id,omitempty"`
	Config   *config.Config `json:"config,omitempty"`
	Env      []string       `json:"env,omitempty"`
	Skills   []SkillState   `json:"skills,omitempty"`
}

type Error struct {
	Message string `json:"message"`
}

type ConfigChanged struct {
	WorkspaceID string `json:"workspace_id"`
}

type CurrentSession struct {
	SessionID string `json:"session_id"`
}

type RunComplete struct {
	SessionID       string `json:"session_id"`
	RunID           string `json:"run_id,omitempty"`
	MessageID       string `json:"message_id"`
	Text            string `json:"text,omitempty"`
	Error           string `json:"error,omitempty"`
	Cancelled       bool   `json:"cancelled,omitempty"`
	EmptyOutput     bool   `json:"empty_output,omitempty"`
	IncompleteTodos int    `json:"incomplete_todos,omitempty"`
}

type SkillInfo struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Label         string `json:"label"`
	Source        string `json:"source"`
	UserInvocable bool   `json:"user_invocable"`
}

type ReadSkillRequest struct {
	SkillID string `json:"skill_id"`
}

type ReadSkillResponse struct {
	Content []byte          `json:"content"`
	Result  SkillReadResult `json:"result"`
}

type SkillReadResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
	Builtin     bool   `json:"builtin"`
}

type AgentInfo struct {
	IsBusy   bool                 `json:"is_busy"`
	IsReady  bool                 `json:"is_ready"`
	Model    config.ModelInfo     `json:"model"`
	ModelCfg config.SelectedModel `json:"model_cfg"`
}

func (a AgentInfo) IsZero() bool {
	return !a.IsBusy && !a.IsReady && a.Model.ID == ""
}

type AgentMessage struct {
	SessionID   string        `json:"session_id"`
	RunID       string        `json:"run_id,omitempty"`
	Prompt      string        `json:"prompt"`
	Attachments []Attachment  `json:"attachments,omitempty"`
	Decision    *DecisionSpec `json:"decision,omitempty"`
}

type DecisionSpec struct {
	Mode             string `json:"mode"`
	ToolPolicy       string `json:"tool_policy,omitempty"`
	StructuredOutput string `json:"structured_output,omitempty"`
}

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

type ShellCommandRequest struct {
	SessionID string `json:"session_id"`
	Command   string `json:"command"`
	TermWidth int    `json:"term_width,omitempty"`
}

type ShellCommandResponse struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

type AgentSession struct {
	Session
	IsBusy bool `json:"is_busy"`
}

func (a AgentSession) IsZero() bool {
	return a.ID == "" && !a.IsBusy
}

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
