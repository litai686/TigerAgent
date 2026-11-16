package terminal

import (
	"strconv"
	"strings"
	"time"
)

// Kind identifies the execution backend of a terminal session.
type Kind string

const (
	// KindPTY is an interactive PTY shell. Its transport is either SSH to a
	// configured target or a pseudo-terminal on the server host itself.
	KindPTY Kind = "pty"
)

// Target transports. The built-in target that represents the server host
// uses TransportLocal; everything from terminal-targets.json is SSH.
const (
	TransportSSH   = "ssh"
	TransportLocal = "local"
)

// Target is one resolved terminal target. Secrets are already expanded by the
// backend; this package never reads configuration files.
type Target struct {
	ID   string
	Name string

	// Transport is TransportSSH for a remote target and TransportLocal for
	// the built-in target that runs a shell on the server host.
	Transport string

	Host string
	Port int
	User string

	// Auth is "key" or "password".
	Auth          string
	KeyPath       string
	KeyPassphrase string
	Password      string

	// HostKey is "known_hosts", "pin" or "insecure".
	HostKey            string
	KnownHostsPath     string
	HostKeyFingerprint string

	ConnectTimeout time.Duration
	Keepalive      time.Duration

	// Disabled hides the target from new sessions.
	Disabled bool
}

// IsLocal reports whether the target runs on the server host itself.
func (t Target) IsLocal() bool { return t.Transport == TransportLocal }

// TargetInfo is the redacted target shape returned to clients.
type TargetInfo struct {
	ID        string
	Name      string
	Transport string
	Host      string
	Port      int
	User      string
	Auth      string
	HostKey   string
	Disabled  bool
}

// Info returns the redacted view of a target.
func (t Target) Info() TargetInfo {
	return TargetInfo{
		ID:        t.ID,
		Name:      t.Name,
		Transport: t.Transport,
		Host:      t.Host,
		Port:      t.Port,
		User:      t.User,
		Auth:      t.Auth,
		HostKey:   t.HostKey,
		Disabled:  t.Disabled,
	}
}

// Label is the redacted user-facing target label.
func (t Target) Label() string {
	host := t.Host
	// Bracket IPv6 literals for display.
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	if t.Port > 0 {
		return t.User + "@" + host + ":" + strconv.Itoa(t.Port)
	}
	return t.User + "@" + host
}
