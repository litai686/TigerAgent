package proto

// GitCommandParam describes one structured parameter of a built-in Git
// command. Values submitted by clients are always strings; the server
// converts and validates them against this schema.
type GitCommandParam struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Required bool     `json:"required"`
	Default  string   `json:"default,omitempty"`
	Min      int      `json:"min,omitempty"`
	Max      int      `json:"max,omitempty"`
	MaxLen   int      `json:"max_len,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// GitCommand is one entry of the built-in Git command catalog.
type GitCommand struct {
	ID         string            `json:"id"`
	Group      string            `json:"group"`
	Risk       string            `json:"risk"`
	Confirm    string            `json:"confirm"`
	Network    bool              `json:"network"`
	Mutates    bool              `json:"mutates"`
	TimeoutSec int               `json:"timeout_sec"`
	Preview    string            `json:"preview"`
	Params     []GitCommandParam `json:"params"`
}

// GitCommandList is the payload of GET /v1/workspaces/{id}/git/commands.
type GitCommandList struct {
	Commands []GitCommand `json:"commands"`
}

// GitExecRequest is the body of POST /v1/workspaces/{id}/git/exec.
type GitExecRequest struct {
	// ID is a catalog command id; commands are never sent as command lines.
	ID string `json:"id"`
	// Params are string-typed values; the server converts them per schema.
	Params map[string]string `json:"params"`
	// Ack must equal the command's confirm level ("normal" / "strong") when
	// the catalog requires confirmation. It is a UX gate, not authorization.
	Ack string `json:"ack"`
}

// GitExecResult is the response of POST /v1/workspaces/{id}/git/exec.
// A non-zero git exit is a successful response, not an HTTP error.
type GitExecResult struct {
	ID         string `json:"id"`
	Display    string `json:"display"`
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMS int64  `json:"duration_ms"`
	TimedOut   bool   `json:"timed_out"`
	Truncated  bool   `json:"truncated"`
}
