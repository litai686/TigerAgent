package proto

// VersionInfo represents version information about the server.
type VersionInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildID   string `json:"build_id"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
	// Pid is the OS process ID of the running server. It lets a
	// client/upgrader locate and terminate the exact process so it
	// releases its lock on the executable before a binary replacement.
	Pid int `json:"pid"`
	// Capabilities lists the optional server features a client may rely on.
	Capabilities []string `json:"capabilities,omitempty"`
}
