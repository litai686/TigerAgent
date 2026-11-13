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
	// ClientAuth is "mtls" (Ed25519 client certificate required) or "none".
	ClientAuth string `json:"client_auth"`
}

// TLSInfo is the payload of GET /v1/tls/info. It only carries public
// information: the server's SPKI pin is not a secret (clients pin it), and
// the endpoint exists so a paired client can verify what it is talking to.
type TLSInfo struct {
	TLSRequired bool   `json:"tls_required"`
	Fingerprint string `json:"fingerprint,omitempty"`
	ClientAuth  string `json:"client_auth"`
	ServerName  string `json:"server_name,omitempty"`
	Protocol    string `json:"protocol"`
}
