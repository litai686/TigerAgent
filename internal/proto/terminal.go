package proto

// TerminalInfo is one terminal session as returned by the terminal endpoints.
// Kind is "pty": SSH to a configured target or a shell on the server host.
// States are open/exited/disconnected.
type TerminalInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	TargetID    string `json:"target_id,omitempty"`
	TargetLabel string `json:"target_label,omitempty"`
	State       string `json:"state"`
	// LastExitCode is nil until the PTY shell exits.
	LastExitCode *int   `json:"last_exit_code"`
	Cols         int    `json:"cols,omitempty"`
	Rows         int    `json:"rows,omitempty"`
	ControllerID string `json:"controller_client_id,omitempty"`
	ConnectedAt  string `json:"connected_at,omitempty"`
	CreatedAt    string `json:"created_at"`
	LastActiveAt string `json:"last_active_at"`
	OutputBytes  int    `json:"output_bytes"`
}

// TerminalLimits mirrors the server-side quotas so the UI can explain why a
// create was rejected.
type TerminalLimits struct {
	MaxSessions        int `json:"max_sessions"`
	ScrollbackBytes    int `json:"scrollback_bytes"`
	IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
}

// TerminalList is the payload of GET /v1/workspaces/{id}/terminals.
type TerminalList struct {
	Terminals []TerminalInfo `json:"terminals"`
	Limits    TerminalLimits `json:"limits"`
}

// TerminalCreateRequest is the body of POST /v1/workspaces/{id}/terminals.
type TerminalCreateRequest struct {
	Name string `json:"name,omitempty"`
	// Kind must be "pty" ("ssh" is accepted as a legacy alias).
	Kind string `json:"kind,omitempty"`
	// TargetID is required; it must reference a configured terminal target
	// (the built-in "local" target or an SSH target from
	// terminal-targets.json).
	TargetID string `json:"target_id"`
	Cols     int    `json:"cols,omitempty"`
	Rows     int    `json:"rows,omitempty"`
	// ClientID makes the creator the initial controller.
	ClientID string `json:"client_id,omitempty"`
}

// TerminalCreateResponse is returned with 201 Created.
type TerminalCreateResponse struct {
	Terminal TerminalInfo `json:"terminal"`
}

// TerminalChunk is one ordered piece of output. Encoding is "base64" for PTY
// byte streams and empty for server-generated system chunks.
type TerminalChunk struct {
	Seq      int64  `json:"seq"`
	Stream   string `json:"stream"`
	Encoding string `json:"encoding,omitempty"`
	Data     string `json:"data"`
}

// TerminalOutput is the payload of GET .../terminals/{tid}/output.
type TerminalOutput struct {
	TerminalID  string          `json:"terminal_id"`
	Kind        string          `json:"kind,omitempty"`
	State       string          `json:"state"`
	ExitCode    *int            `json:"exit_code"`
	Chunks      []TerminalChunk `json:"chunks"`
	NextAfter   int64           `json:"next_after"`
	FirstSeq    int64           `json:"first_seq"`
	OutputBytes int             `json:"output_bytes"`
	Truncated   bool            `json:"truncated"`
}

// TerminalInputRequest is the body of POST .../terminals/{tid}/input.
type TerminalInputRequest struct {
	ClientID string `json:"client_id"`
	Encoding string `json:"encoding,omitempty"`
	Data     string `json:"data"`
}

// TerminalInputResponse is returned with 202 Accepted.
type TerminalInputResponse struct {
	Accepted bool `json:"accepted"`
}

// TerminalResizeRequest is the body of POST .../terminals/{tid}/resize.
type TerminalResizeRequest struct {
	ClientID string `json:"client_id"`
	Cols     int    `json:"cols"`
	Rows     int    `json:"rows"`
}

// TerminalResizeResponse is returned with 202 Accepted.
type TerminalResizeResponse struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// TerminalAttachRequest acquires or renews the PTY controller lease.
type TerminalAttachRequest struct {
	ClientID string `json:"client_id"`
	Force    bool   `json:"force,omitempty"`
}

// TerminalAttachResponse is returned with 200 OK.
type TerminalAttachResponse struct {
	TerminalID   string `json:"terminal_id"`
	ControllerID string `json:"controller_client_id"`
	ExpiresAt    string `json:"expires_at"`
}

// TerminalTargetInfo is one redacted interactive target. Transport is "ssh"
// for targets from terminal-targets.json and "local" for the built-in target
// that runs on the server host itself.
type TerminalTargetInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Transport string `json:"transport,omitempty"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	User      string `json:"user"`
	Auth      string `json:"auth"`
	HostKey   string `json:"host_key"`
	Disabled  bool   `json:"disabled"`
}

// TerminalTargetList is the payload of GET /v1/terminal-targets.
type TerminalTargetList struct {
	Targets []TerminalTargetInfo `json:"targets"`
	Limits  TerminalTargetLimits `json:"limits"`
}

// TerminalTargetLimits explains the target file quota.
type TerminalTargetLimits struct {
	MaxTargets int `json:"max_targets"`
}

// TerminalEvent is published on the workspace SSE stream as terminal_event.
type TerminalEvent struct {
	TerminalID string         `json:"terminal_id"`
	Event      string         `json:"event"`
	Chunk      *TerminalChunk `json:"chunk,omitempty"`
	State      string         `json:"state,omitempty"`
	ExitCode   *int           `json:"exit_code,omitempty"`
	Message    string         `json:"message,omitempty"`
}

// ShellJobInfo is one agent background job (see shell.BackgroundShell).
type ShellJobInfo struct {
	ID          string `json:"id"`
	Command     string `json:"command"`
	Description string `json:"description"`
	WorkingDir  string `json:"working_dir"`
	State       string `json:"state"`
	ExitCode    *int   `json:"exit_code"`
	OutputBytes int    `json:"output_bytes"`
}

// ShellJobList is the payload of GET /v1/workspaces/{id}/shell-jobs.
type ShellJobList struct {
	Jobs []ShellJobInfo `json:"jobs"`
}

// ShellJobOutput is the payload of GET .../shell-jobs/{jid}. Only the tail of
// stdout/stderr is returned; Truncated reports that earlier bytes exist.
type ShellJobOutput struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	ExitCode  *int   `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}
