package managed

import "time"

// RuntimeInfo is the runtime selected for a server or reported by doctor.
type RuntimeInfo struct {
	Kind       string `json:"kind"`
	Version    string `json:"version,omitempty"`
	Source     string `json:"source,omitempty"`
	Path       string `json:"path,omitempty"`
	Compatible bool   `json:"compatible"`
}

// Fix describes a suggested repair action. It intentionally carries only
// server-derived data; clients must not infer fixes from local tables.
type Fix struct {
	Kind            string `json:"kind"`
	Runtime         string `json:"runtime,omitempty"`
	Server          string `json:"server,omitempty"`
	Version         string `json:"version,omitempty"`
	Source          string `json:"source,omitempty"`
	License         string `json:"license,omitempty"`
	RequiresConfirm bool   `json:"requires_confirm,omitempty"`
	EstimatedBytes  int64  `json:"estimated_bytes,omitempty"`
}

// Status is the managed-server view merged into LSPClientInfo.
type Status struct {
	Name            string       `json:"name"`
	DisplayName     string       `json:"display_name,omitempty"`
	Installed       bool         `json:"installed"`
	Managed         bool         `json:"managed"`
	Version         string       `json:"server_version,omitempty"`
	PreviousVersion string       `json:"previous_version,omitempty"`
	Command         string       `json:"command,omitempty"`
	Args            []string     `json:"args,omitempty"`
	Runtime         *RuntimeInfo `json:"runtime,omitempty"`
	Reason          string       `json:"reason,omitempty"`
	Fix             *Fix         `json:"fix,omitempty"`
	Guide           *Guide       `json:"guide,omitempty"`
	License         string       `json:"license,omitempty"`
	Source          string       `json:"source,omitempty"`
	Experimental    bool         `json:"experimental,omitempty"`
	Large           bool         `json:"large,omitempty"`
}

// CatalogEntry is the public catalog view.
type CatalogEntry struct {
	Name            string      `json:"name"`
	DisplayName     string      `json:"display_name"`
	Runtime         RuntimeInfo `json:"runtime"`
	Version         string      `json:"version"`
	License         string      `json:"license"`
	Source          string      `json:"source"`
	Platforms       []string    `json:"platforms,omitempty"`
	AutoInstall     bool        `json:"auto_install"`
	Large           bool        `json:"large"`
	Experimental    bool        `json:"experimental"`
	ActiveVersion   string      `json:"active_version,omitempty"`
	PreviousVersion string      `json:"previous_version,omitempty"`
	AvailableOnHost bool        `json:"available_on_host"`
	Fix             *Fix        `json:"fix,omitempty"`
	Guide           *Guide      `json:"guide,omitempty"`
}

// Plan is returned by confirm=false.
type Plan struct {
	PlanID          string      `json:"plan_id"`
	Name            string      `json:"name"`
	Action          string      `json:"action"`
	Runtime         RuntimeSpec `json:"runtime"`
	Version         string      `json:"version"`
	Source          string      `json:"source"`
	License         string      `json:"license"`
	SHA256          string      `json:"sha256,omitempty"`
	Steps           []string    `json:"steps"`
	RequiresConfirm bool        `json:"requires_confirm"`
	ExpiresAt       time.Time   `json:"expires_at"`
}

// InstallRequest is the POST /v1/lsp/install body.
type InstallRequest struct {
	WorkspaceID    string `json:"workspace_id,omitempty"`
	Target         string `json:"target,omitempty"` // server or runtime
	Name           string `json:"name,omitempty"`
	Runtime        string `json:"runtime,omitempty"`
	Version        string `json:"version,omitempty"`
	InstallRuntime bool   `json:"install_runtime,omitempty"`
	Confirm        bool   `json:"confirm"`
	PlanID         string `json:"plan_id,omitempty"`
}

// FixRequest is the POST /v1/lsp/fix body.
type FixRequest struct {
	WorkspaceID string `json:"workspace_id,omitempty"`
	Name        string `json:"name"`
	Action      string `json:"action"`
	Version     string `json:"version,omitempty"`
	Confirm     bool   `json:"confirm"`
	PlanID      string `json:"plan_id,omitempty"`
}

// UninstallRequest is the POST /v1/lsp/uninstall body.
type UninstallRequest struct {
	WorkspaceID string `json:"workspace_id,omitempty"`
	Name        string `json:"name"`
	Version     string `json:"version,omitempty"`
	Confirm     bool   `json:"confirm"`
	PlanID      string `json:"plan_id,omitempty"`
}

// DoctorReport is the POST /v1/lsp/doctor response.
type DoctorReport struct {
	Runtime    []RuntimeInfo `json:"runtime"`
	Path       []string      `json:"path"`
	InstallDir InstallDir    `json:"install_dir"`
	Proxy      ProxyInfo     `json:"proxy"`
	Problems   []Problem     `json:"problems,omitempty"`
}

// InstallDir describes the managed install root.
type InstallDir struct {
	Path      string `json:"path"`
	Writable  bool   `json:"writable"`
	FreeBytes int64  `json:"free_bytes,omitempty"`
}

// ProxyInfo is the effective proxy, with credentials redacted.
type ProxyInfo struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url,omitempty"`
}

// Problem is a doctor finding.
type Problem struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Fix     *Fix   `json:"fix,omitempty"`
}

// JobInfo is the public job view.
type JobInfo struct {
	JobID        string    `json:"job_id"`
	Name         string    `json:"name,omitempty"`
	Target       string    `json:"target,omitempty"`
	Action       string    `json:"action,omitempty"`
	Status       JobStatus `json:"status"`
	Phase        string    `json:"phase,omitempty"`
	Percent      int       `json:"percent,omitempty"`
	Message      string    `json:"message,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at,omitempty"`
	Error        string    `json:"error,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	Fix          *Fix      `json:"fix,omitempty"`
	LogTail      string    `json:"log_tail,omitempty"`
	Deduplicated bool      `json:"deduplicated,omitempty"`
}

// JobStatus is the lifecycle state of an install/repair job.
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobSucceeded JobStatus = "succeeded"
	JobFailed    JobStatus = "failed"
	JobCanceled  JobStatus = "canceled"
)
