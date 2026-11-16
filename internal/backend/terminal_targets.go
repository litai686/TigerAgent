package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/terminal"
)

const (
	terminalTargetsFile     = "terminal-targets.json"
	terminalTargetsMaxBytes = 256 * 1024
	terminalTargetsMaxCount = 64

	// LocalTerminalTargetID is the reserved id of the built-in target that
	// always runs a shell on the server host itself.
	LocalTerminalTargetID = "local"
)

var terminalTargetIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

type terminalTargetFile struct {
	Version int                    `json:"version"`
	Targets []terminalTargetConfig `json:"targets"`
}

type terminalTargetConfig struct {
	ID   string `json:"id"`
	Name string `json:"name"`

	Host string `json:"host"`
	Port int    `json:"port"`
	User string `json:"user"`

	Auth          string `json:"auth"`
	KeyPath       string `json:"key_path"`
	KeyPassphrase string `json:"key_passphrase"`
	Password      string `json:"password"`

	HostKey            string `json:"host_key"`
	KnownHostsPath     string `json:"known_hosts_path"`
	HostKeyFingerprint string `json:"host_key_fingerprint"`

	ConnectTimeoutSeconds int  `json:"connect_timeout_seconds"`
	KeepaliveSeconds      *int `json:"keepalive_seconds"`
	Disabled              bool `json:"disabled"`
}

// terminalTargetsPath returns the per-server target file. It lives next to
// the global config so it is never read from a workspace config that might be
// committed to a repository.
func terminalTargetsPath() string {
	return filepath.Join(filepath.Dir(config.GlobalConfigData()), terminalTargetsFile)
}

// loadTerminalTargets reads and validates the target file. A missing file is
// an empty list, not an error.
func (b *Backend) loadTerminalTargets() ([]terminalTargetConfig, error) {
	path := terminalTargetsPath()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: read %s: %v", terminal.ErrTargetsInvalid, path, err)
	}
	if len(raw) > terminalTargetsMaxBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", terminal.ErrTargetsInvalid, path, terminalTargetsMaxBytes)
	}

	var file terminalTargetFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("%w: decode %s: %v", terminal.ErrTargetsInvalid, path, err)
	}
	if file.Version != 0 && file.Version != 1 {
		return nil, fmt.Errorf("%w: unsupported version %d", terminal.ErrTargetsInvalid, file.Version)
	}
	if len(file.Targets) > terminalTargetsMaxCount {
		return nil, fmt.Errorf("%w: too many targets (%d > %d)", terminal.ErrTargetsInvalid, len(file.Targets), terminalTargetsMaxCount)
	}

	seen := make(map[string]struct{}, len(file.Targets))
	for i := range file.Targets {
		cfg := &file.Targets[i]
		if err := b.validateTerminalTarget(cfg, seen); err != nil {
			return nil, err
		}
	}
	return file.Targets, nil
}

func (b *Backend) validateTerminalTarget(cfg *terminalTargetConfig, seen map[string]struct{}) error {
	label := "target"
	if strings.TrimSpace(cfg.ID) != "" {
		label = "target " + cfg.ID
	} else {
		label = "target #" + strconv.Itoa(len(seen)+1)
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s: %s", terminal.ErrTargetsInvalid, label, fmt.Sprintf(format, args...))
	}

	cfg.ID = strings.TrimSpace(cfg.ID)
	if !terminalTargetIDRe.MatchString(cfg.ID) {
		return fail("id must match [a-z0-9][a-z0-9_-]{0,63}")
	}
	if cfg.ID == LocalTerminalTargetID {
		return fail("id %q is reserved for the built-in local target", cfg.ID)
	}
	if _, ok := seen[cfg.ID]; ok {
		return fail("duplicate id")
	}
	seen[cfg.ID] = struct{}{}

	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Name == "" {
		cfg.Name = cfg.ID
	}
	if hasControlChars(cfg.Name) {
		return fail("name contains control characters")
	}

	cfg.Host = strings.TrimSpace(cfg.Host)
	if cfg.Host == "" {
		return fail("host is required")
	}
	if strings.Contains(cfg.Host, "://") || strings.ContainsAny(cfg.Host, "@/\\") || hasSpaceOrControl(cfg.Host) {
		return fail("host must be a bare hostname or IP address")
	}
	if strings.HasPrefix(cfg.Host, "[") && strings.HasSuffix(cfg.Host, "]") {
		cfg.Host = strings.TrimSuffix(strings.TrimPrefix(cfg.Host, "["), "]")
	}
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return fail("port must be between 1 and 65535")
	}

	cfg.User = strings.TrimSpace(cfg.User)
	if cfg.User == "" {
		return fail("user is required")
	}
	if hasSpaceOrControl(cfg.User) {
		return fail("user contains whitespace or control characters")
	}

	cfg.Auth = strings.ToLower(strings.TrimSpace(cfg.Auth))
	if cfg.Auth == "" {
		cfg.Auth = "key"
	}
	switch cfg.Auth {
	case "key":
		cfg.KeyPath = strings.TrimSpace(cfg.KeyPath)
		if cfg.KeyPath == "" {
			return fail("key_path is required for auth=key")
		}
	case "password":
		if strings.TrimSpace(cfg.Password) == "" {
			return fail("password is required for auth=password")
		}
	default:
		return fail("auth must be key or password")
	}

	cfg.HostKey = strings.ToLower(strings.TrimSpace(cfg.HostKey))
	if cfg.HostKey == "" {
		cfg.HostKey = "known_hosts"
	}
	switch cfg.HostKey {
	case "known_hosts":
		cfg.KnownHostsPath = strings.TrimSpace(cfg.KnownHostsPath)
		if cfg.KnownHostsPath == "" {
			cfg.KnownHostsPath = "~/.ssh/known_hosts"
		}
	case "pin":
		cfg.HostKeyFingerprint = strings.TrimSpace(cfg.HostKeyFingerprint)
		if !strings.HasPrefix(cfg.HostKeyFingerprint, "SHA256:") {
			return fail("host_key_fingerprint must start with SHA256:")
		}
	case "insecure":
		// Explicit opt-in; logged at connection time.
	default:
		return fail("host_key must be known_hosts, pin or insecure")
	}

	if cfg.ConnectTimeoutSeconds == 0 {
		cfg.ConnectTimeoutSeconds = 10
	}
	if cfg.ConnectTimeoutSeconds < 1 || cfg.ConnectTimeoutSeconds > 60 {
		return fail("connect_timeout_seconds must be between 1 and 60")
	}
	if cfg.KeepaliveSeconds == nil {
		value := 30
		cfg.KeepaliveSeconds = &value
	}
	if *cfg.KeepaliveSeconds != 0 && (*cfg.KeepaliveSeconds < 10 || *cfg.KeepaliveSeconds > 300) {
		return fail("keepalive_seconds must be 0 or between 10 and 300")
	}
	return nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func hasSpaceOrControl(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// resolveTerminalTarget expands secrets and path shortcuts. It never returns
// or logs the secret values.
func (b *Backend) resolveTerminalTarget(cfg terminalTargetConfig) (terminal.Target, error) {
	keyPath, err := expandTerminalPath(cfg.KeyPath)
	if err != nil {
		return terminal.Target{}, fmt.Errorf("%w: target %s: key_path: %v", terminal.ErrTargetsInvalid, cfg.ID, err)
	}
	knownHosts, err := expandTerminalPath(cfg.KnownHostsPath)
	if err != nil {
		return terminal.Target{}, fmt.Errorf("%w: target %s: known_hosts_path: %v", terminal.ErrTargetsInvalid, cfg.ID, err)
	}

	passphrase, err := b.resolveTerminalSecret(cfg.KeyPassphrase, false, "key_passphrase")
	if err != nil {
		return terminal.Target{}, fmt.Errorf("%w: target %s: %v", terminal.ErrTargetsInvalid, cfg.ID, err)
	}
	password, err := b.resolveTerminalSecret(cfg.Password, cfg.Auth == "password", "password")
	if err != nil {
		return terminal.Target{}, fmt.Errorf("%w: target %s: %v", terminal.ErrTargetsInvalid, cfg.ID, err)
	}

	return terminal.Target{
		ID:                 cfg.ID,
		Name:               cfg.Name,
		Transport:          terminal.TransportSSH,
		Host:               cfg.Host,
		Port:               cfg.Port,
		User:               cfg.User,
		Auth:               cfg.Auth,
		KeyPath:            keyPath,
		KeyPassphrase:      passphrase,
		Password:           password,
		HostKey:            cfg.HostKey,
		KnownHostsPath:     knownHosts,
		HostKeyFingerprint: cfg.HostKeyFingerprint,
		ConnectTimeout:     time.Duration(cfg.ConnectTimeoutSeconds) * time.Second,
		Keepalive:          time.Duration(*cfg.KeepaliveSeconds) * time.Second,
		Disabled:           cfg.Disabled,
	}, nil
}

func (b *Backend) resolveTerminalSecret(raw string, required bool, field string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		if required {
			return "", fmt.Errorf("%s is required", field)
		}
		return "", nil
	}
	value := raw
	if store := b.Config(); store != nil {
		if resolver := store.Resolver(); resolver != nil {
			resolved, err := resolver.ResolveValue(raw)
			if err != nil {
				return "", fmt.Errorf("%s: %v", field, err)
			}
			value = resolved
		} else {
			value = os.ExpandEnv(raw)
		}
	} else {
		value = os.ExpandEnv(raw)
	}
	if required && strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%s expands to an empty value", field)
	}
	return value, nil
}

func expandTerminalPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

// terminalTargetInfos returns the redacted targets. The built-in local target
// (the server host itself) is always first and cannot be removed by the file.
func (b *Backend) terminalTargetInfos() ([]terminal.TargetInfo, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return nil, err
	}
	cfgs, err := b.loadTerminalTargets()
	if err != nil {
		return nil, err
	}
	infos := make([]terminal.TargetInfo, 0, len(cfgs)+1)
	infos = append(infos, b.localTerminalTarget().Info())
	for _, cfg := range cfgs {
		target, err := b.resolveTerminalTarget(cfg)
		if err != nil {
			return nil, err
		}
		infos = append(infos, target.Info())
	}
	return infos, nil
}

// localTerminalTarget describes the interactive shell that runs on the server
// host. It needs no credentials: the PTY is started as the server process
// user.
func (b *Backend) localTerminalTarget() terminal.Target {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "localhost"
	}
	userName := ""
	if current, err := user.Current(); err == nil {
		userName = strings.TrimSpace(current.Username)
	}
	if userName == "" {
		userName = os.Getenv("USER")
	}
	if userName == "" {
		userName = os.Getenv("USERNAME")
	}
	if userName == "" {
		userName = "local"
	}
	return terminal.Target{
		ID:        LocalTerminalTargetID,
		Name:      host,
		Transport: terminal.TransportLocal,
		Host:      host,
		User:      userName,
	}
}

// terminalTarget resolves one target by id and refuses disabled targets.
func (b *Backend) terminalTarget(id string) (terminal.Target, error) {
	if id == LocalTerminalTargetID {
		return b.localTerminalTarget(), nil
	}
	cfgs, err := b.loadTerminalTargets()
	if err != nil {
		return terminal.Target{}, err
	}
	for _, cfg := range cfgs {
		if cfg.ID != id {
			continue
		}
		target, err := b.resolveTerminalTarget(cfg)
		if err != nil {
			return terminal.Target{}, err
		}
		if target.Disabled {
			return terminal.Target{}, fmt.Errorf("%w: %s", terminal.ErrTargetDisabled, id)
		}
		return target, nil
	}
	return terminal.Target{}, fmt.Errorf("%w: %s", terminal.ErrTargetNotFound, id)
}

// logTerminalTargetsInvalid logs validation failures without secrets. The
// caller still returns the sentinel to the client.
func logTerminalTargetsInvalid(err error) {
	slog.Warn("terminal targets invalid", "error", err)
}
