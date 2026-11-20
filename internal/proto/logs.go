package proto

// LogFileInfo describes one log file exposed by GET /v1/logs.
//
// Size/Modified let a client show "grew since last refresh" without
// downloading the whole file, and come from the server filesystem so a
// remote client can see logs it has no direct access to.
type LogFileInfo struct {
	// Name is the file name only (no directory); usable as the {name}
	// path parameter of GET /v1/logs/{name}.
	Name string `json:"name"`
	// Size is the file size in bytes at list time.
	Size int64 `json:"size"`
	// Modified is the modification time in RFC3339 (server local tz).
	Modified string `json:"modified"`
}

// LogFileList is the response body of GET /v1/logs.
type LogFileList struct {
	// Dir is the server-side directory holding these files (diagnostic
	// only: clients must not assume it is reachable from their host).
	Dir   string        `json:"dir"`
	Files []LogFileInfo `json:"files"`
}

// LogClearResult is the response body of DELETE /v1/logs.
type LogClearResult struct {
	// Dir is the server-side directory whose logs were cleared.
	Dir string `json:"dir"`
	// Truncated lists files emptied in place. The active log is truncated
	// rather than removed because the server keeps it open for writing.
	Truncated []string `json:"truncated"`
	// Removed lists files deleted from disk (panic dumps, rotated logs).
	Removed []string `json:"removed"`
}
