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
	// TLSRequired reports that this server serves TLS on its transport and
	// rejects plaintext. False for unix/npipe servers and for explicit
	// --tls=off deployments.
	TLSRequired bool `json:"tls_required"`
	// Auth is "token" (Authorization: Bearer required) or "none".
	Auth string `json:"auth"`
	// Capabilities lists the optional server features a client may rely on.
	// Desktops gate the "settings are stored on the server" UI on these so an
	// old server degrades to a clear message instead of a silent 404.
	Capabilities []string `json:"capabilities,omitempty"`
}

// TLSInfo is the payload of GET /v1/tls/info. It only carries public
// information: the server's SPKI pin is not a secret (clients pin it), and
// the endpoint exists so a client can verify what it is talking to.
type TLSInfo struct {
	TLSRequired bool   `json:"tls_required"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Auth        string `json:"auth"`
	ServerName  string `json:"server_name,omitempty"`
	Protocol    string `json:"protocol"`
}
