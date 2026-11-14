// Package lsp provides a manager for Language Server Protocol (LSP) clients.
package lsp

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	powernapconfig "github.com/charmbracelet/x/powernap/pkg/config"
	powernap "github.com/charmbracelet/x/powernap/pkg/lsp"
	"github.com/sourcegraph/jsonrpc2"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/csync"
	"github.com/tigerAgent/tigerAgent/internal/fsext"
)

const unavailableRetryDelay = 30 * time.Second

// Error type classification reported alongside a failed LSP start, so the
// UI can tell "binary missing" (install it) from "started but broken"
// (config/runtime problem) without parsing error strings.
const (
	// ErrorTypeNotInstalled means the server command was not found in PATH.
	ErrorTypeNotInstalled = "not_installed"
	// ErrorTypeStartupFailed means the command exists but initialization failed.
	ErrorTypeStartupFailed = "startup_failed"
)

// unavailableState remembers why a server was skipped, until the retry
// cooldown expires.
type unavailableState struct {
	reason   string // ErrorTypeNotInstalled or ErrorTypeStartupFailed
	markedAt time.Time
}

// Manager handles lazy initialization of LSP clients based on file types.
type Manager struct {
	clients     *csync.Map[string, *Client]
	unavailable *csync.Map[string, unavailableState]
	cfg         *config.ConfigStore
	manager     *powernapconfig.Manager
	callback    func(name string, client *Client, err error, errType string)
	now         func() time.Time
	lookPath    func(string) (string, error)
}

// defaultLSPBlacklist lists bundled LSP servers that cannot run out of the
// box: they need sign-in or a companion service (Copilot, Snyk, Tabby, model
// and vector backends), or user-provided configuration (Contextive glossaries,
// Kakehashi's tree-sitter toolchain, Termux). They are dropped right after the
// bundled defaults load so they are never probed or shown as failing in the
// LSP panel; an explicit lsp.<name> entry in the config file brings any of
// them back.
var defaultLSPBlacklist = []string{
	"copilot",
	"snyk_ls",
	"tabby_ml",
	"lsp_ai",
	"vectorcode_server",
	"contextive",
	"kakehashi",
	"custom_elements_ls",
	"termux_language_server",
}

// NewManager creates a new LSP manager service.
func NewManager(cfg *config.ConfigStore) *Manager {
	manager := powernapconfig.NewManager()
	manager.LoadDefaults()
	for _, name := range defaultLSPBlacklist {
		manager.RemoveServer(name)
	}

	// Merge user-configured LSPs into the manager.
	for name, clientConfig := range cfg.Config().LSP {
		if clientConfig.Disabled {
			slog.Debug("LSP disabled by user config", "name", name)
			manager.RemoveServer(name)
			continue
		}

		// HACK: the user might have the command name in their config instead
		// of the actual name. Find and use the correct name.
		actualName := resolveServerName(manager, name)
		manager.AddServer(actualName, &powernapconfig.ServerConfig{
			Command:     clientConfig.Command,
			Args:        clientConfig.Args,
			Environment: clientConfig.Env,
			FileTypes:   clientConfig.FileTypes,
			RootMarkers: clientConfig.RootMarkers,
			InitOptions: clientConfig.InitOptions,
			Settings:    clientConfig.Options,
		})
	}

	return &Manager{
		clients:     csync.NewMap[string, *Client](),
		unavailable: csync.NewMap[string, unavailableState](),
		cfg:         cfg,
		manager:     manager,
		callback:    func(string, *Client, error, string) {}, // default no-op callback
		now:         time.Now,
		lookPath:    exec.LookPath,
	}
}

// Clients returns the map of LSP clients.
func (s *Manager) Clients() *csync.Map[string, *Client] {
	return s.clients
}

// SetCallback sets a callback that is invoked when a new LSP
// client is successfully started. This allows the coordinator to add LSP tools.
// The error is non-nil when the client could not be started; errType then
// carries the ErrorType* classification of that failure.
func (s *Manager) SetCallback(cb func(name string, client *Client, err error, errType string)) {
	s.callback = cb
}

// TrackConfigured will callback the user-configured LSPs, but will not create
// any clients.
func (s *Manager) TrackConfigured() {
	var wg sync.WaitGroup
	for name := range s.manager.GetServers() {
		if !s.isUserConfigured(name) {
			continue
		}
		wg.Go(func() {
			s.callback(name, nil, nil, "")
		})
	}
	wg.Wait()
}

// Start starts an LSP server that can handle the given file path.
// If an appropriate LSP is already running, this is a no-op.
func (s *Manager) Start(ctx context.Context, path string) {
	if !fsext.HasPrefix(path, s.cfg.WorkingDir()) {
		return
	}

	var wg sync.WaitGroup
	for name, server := range s.manager.GetServers() {
		wg.Go(func() {
			s.startServer(ctx, name, path, server, false)
		})
	}
	wg.Wait()
}

// StartNamed starts the named LSP server right away, bypassing the file-type
// matching, the auto-start allowlist and the Options.AutoLSP switch. It backs
// user-initiated flows (repair: install the binary, then start it) where the
// caller already knows which server to start, so the file-triggered path
// cannot express the intent. Reports false for unknown servers.
func (s *Manager) StartNamed(ctx context.Context, name string) bool {
	server, ok := s.manager.GetServer(name)
	if !ok {
		return false
	}
	// The server was just installed: drop the cooldown recorded by the failed
	// attempt that triggered the repair, otherwise the start is skipped.
	s.clearUnavailable(name)
	s.startServer(ctx, name, "", server, true)
	return true
}

// autoStartAllowlist contains the bundled LSP servers common enough to
// auto-start for a matching file without an explicit user configuration. It
// mirrors the servers the fix panel can install (see fixTable in fix.go).
// Every other bundled server only starts after the user opts in with an "lsp"
// entry in tigerAgent.json, so niche or not-installed servers are no longer
// probed - and reported on the LSP panel - on every file event.
var autoStartAllowlist = map[string]bool{
	"rust_analyzer": true,
	"gopls":         true,
	"vtsls":         true,
	"pyright":       true,
	"basedpyright":  true,
	"pylsp":         true,
	"bashls":        true,
	"svelte":        true,
	"vue_ls":        true,
	"intelephense":  true,
	"dockerls":      true,
	"sqlls":         true,
	"emmet_ls":      true,
	"taplo":         true,
	"texlab":        true,
	"sqls":          true,
	"cmake":         true,
	"solargraph":    true,
}

// skipAutoStartCommands contains commands that are too generic or ambiguous to
// auto-start without explicit user configuration.
var skipAutoStartCommands = map[string]bool{
	"buck2":   true,
	"buf":     true,
	"cue":     true,
	"dart":    true,
	"deno":    true,
	"dotnet":  true,
	"dprint":  true,
	"gleam":   true,
	"java":    true,
	"julia":   true,
	"koka":    true,
	"node":    true,
	"npx":     true,
	"perl":    true,
	"plz":     true,
	"python":  true,
	"python3": true,
	"R":       true,
	"racket":  true,
	"rome":    true,
	"rubocop": true,
	"ruff":    true,
	"scarb":   true,
	"solc":    true,
	"stylua":  true,
	"swipl":   true,
	"tflint":  true,
}

func (s *Manager) startServer(ctx context.Context, name, filepath string, server *powernapconfig.ServerConfig, force bool) {
	var (
		isUserConfigured = s.isUserConfigured(name)
		autoLSP          = s.cfg.Config().Options.AutoLSP
	)
	if !force && !isUserConfigured && autoLSP != nil && !*autoLSP {
		slog.Debug("Auto-start LSP disabled", "name", name)
		return
	}

	cfg := s.buildConfig(name, server)
	if cfg.Disabled {
		return
	}

	if client, ok := s.clients.Get(name); ok {
		switch client.GetServerState() {
		case StateReady, StateStarting, StateDisabled:
			s.callback(name, client, nil, "")
			// already done, return
			return
		}
	}

	if !force {
		// A forced start comes from an explicit user action (repair) and has no
		// file path, so the file-type and allowlist gates do not apply.
		if isUserConfigured {
			if !handles(server, filepath, s.cfg.WorkingDir()) {
				return
			}
		} else if !s.canAutoStart(name, filepath, s.cfg.WorkingDir(), server) {
			return
		}
	}

	// Check again in case another goroutine started it in the meantime.
	if client, ok := s.clients.Get(name); ok {
		switch client.GetServerState() {
		case StateReady, StateStarting, StateDisabled:
			s.callback(name, client, nil, "")
			return
		}
	}

	client, err := New(
		ctx,
		name,
		cfg,
		s.cfg.Resolver(),
		s.cfg.WorkingDir(),
		s.cfg.Config().Options.DebugLSP,
	)
	if err != nil {
		slog.Error("Failed to create LSP client", "name", name, "error", err)
		errType := startupFailureType(s.lookPath, cfg.Command)
		s.markUnavailable(name, errType)
		s.callback(name, nil, err, errType)
		return
	}
	// Only store non-nil clients. If another goroutine raced us,
	// prefer the already-stored client.
	if existing, ok := s.clients.Get(name); ok {
		switch existing.GetServerState() {
		case StateReady, StateStarting, StateDisabled:
			_ = client.Close(ctx)
			s.callback(name, existing, nil, "")
			return
		}
	}
	s.clients.Set(name, client)

	switch client.GetServerState() {
	case StateReady, StateStarting, StateDisabled:
		// already done, return
		s.callback(name, client, nil, "")
		return
	}

	client.serverState.Store(StateStarting)

	initCtx, cancel := context.WithTimeout(ctx, time.Duration(cmp.Or(cfg.Timeout, 30))*time.Second)
	defer cancel()

	if _, err := client.Initialize(initCtx, s.cfg.WorkingDir()); err != nil {
		reason := probeServerFailure(ctx, s.cfg.WorkingDir(), cfg, err)
		slog.Error("LSP client initialization failed", "name", name, "error", reason)
		// 二进制缺失（rustup 代理未装组件、PATH 变更等）时归类为 not_installed，
		// 让面板隐藏条目而不是当故障报错；其余 init 失败归 startup_failed。
		errType := startupFailureType(s.lookPath, cfg.Command)
		s.markUnavailable(name, errType)
		_ = client.Close(ctx)
		s.clients.Del(name)
		s.callback(name, nil, errors.New(reason), errType)
		return
	}

	if err := client.WaitForServerReady(initCtx); err != nil {
		slog.Warn("LSP server not fully ready, continuing anyway", "name", name, "error", err)
		client.SetServerState(StateError)
		s.callback(name, client, err, ErrorTypeStartupFailed)
		return
	}
	client.SetServerState(StateReady)
	slog.Debug("LSP client started", "name", name)
	s.callback(name, client, nil, "")
}

// startupFailureType classifies a failed start: when the command cannot be
// resolved through PATH the root cause is the missing binary, not the LSP
// itself, and the UI should offer to install it instead of showing a fault.
func startupFailureType(lookPath func(string) (string, error), command string) string {
	if _, err := lookPath(command); err != nil {
		return ErrorTypeNotInstalled
	}
	return ErrorTypeStartupFailed
}

func (s *Manager) canAutoStart(
	name, filePath, workDir string,
	server *powernapconfig.ServerConfig,
) bool {
	if !autoStartAllowlist[name] {
		slog.Debug("LSP not in auto-start allowlist, skipping", "name", name)
		return false
	}

	if skipAutoStartCommands[server.Command] {
		slog.Debug("LSP command too generic for auto-start, skipping", "name", name, "command", server.Command)
		return false
	}

	// Filtering by file type is cheap and usually rejects a server before the
	// root marker check. Do both before searching PATH, which can require a stat
	// for every directory in PATH for every bundled server.
	if !handles(server, filePath, workDir) {
		return false
	}

	if s.recentlyUnavailable(name) {
		return false
	}
	if _, err := s.lookPath(server.Command); err != nil {
		slog.Debug("LSP server not installed, skipping", "name", name, "command", server.Command)
		s.markUnavailable(name, ErrorTypeNotInstalled)
		if s.callback != nil {
			s.callback(name, nil, errors.New("LSP server not installed: "+server.Command), ErrorTypeNotInstalled)
		}
		return false
	}
	s.clearUnavailable(name)
	return true
}

func (s *Manager) isUserConfigured(name string) bool {
	cfg, ok := s.cfg.Config().LSP[name]
	return ok && !cfg.Disabled
}

func (s *Manager) recentlyUnavailable(name string) bool {
	state, exists := s.unavailable.Get(name)
	if !exists {
		return false
	}
	if s.now().Sub(state.markedAt) < unavailableRetryDelay {
		return true
	}
	s.unavailable.Del(name)
	return false
}

func (s *Manager) markUnavailable(name, errType string) {
	s.unavailable.Set(name, unavailableState{reason: errType, markedAt: s.now()})
}

func (s *Manager) clearUnavailable(name string) {
	s.unavailable.Del(name)
}

// UnavailableReason returns the ErrorType* classification recorded when the
// named server was last skipped as unavailable, or "" when it is not in the
// cooldown window. Callers pair it with the error returned by the callback.
func (s *Manager) UnavailableReason(name string) string {
	state, ok := s.unavailable.Get(name)
	if !ok {
		return ""
	}
	return state.reason
}

func (s *Manager) buildConfig(name string, server *powernapconfig.ServerConfig) config.LSPConfig {
	cfg := config.LSPConfig{
		Command:     server.Command,
		Args:        server.Args,
		Env:         server.Environment,
		FileTypes:   server.FileTypes,
		RootMarkers: server.RootMarkers,
		InitOptions: server.InitOptions,
		Options:     server.Settings,
	}
	if userCfg, ok := s.cfg.Config().LSP[name]; ok {
		cfg.Timeout = userCfg.Timeout
	}
	return cfg
}

func resolveServerName(manager *powernapconfig.Manager, name string) string {
	if _, ok := manager.GetServer(name); ok {
		return name
	}
	for sname, server := range manager.GetServers() {
		if server.Command == name {
			return sname
		}
	}
	return name
}

func handlesFiletype(sname string, fileTypes []string, filePath string) bool {
	if len(fileTypes) == 0 {
		return true
	}

	kind := powernap.DetectLanguage(filePath)
	name := strings.ToLower(filepath.Base(filePath))
	for _, filetype := range fileTypes {
		suffix := strings.ToLower(filetype)
		if !strings.HasPrefix(suffix, ".") {
			suffix = "." + suffix
		}
		if strings.HasSuffix(name, suffix) || filetype == string(kind) {
			slog.Debug("Handles file", "name", sname, "file", name, "filetype", filetype, "kind", kind)
			return true
		}
	}

	slog.Debug("Doesn't handle file", "name", sname, "file", name)
	return false
}

func hasRootMarkers(dir string, markers []string) bool {
	if len(markers) == 0 {
		return true
	}
	for _, pattern := range markers {
		// Use filepath.Glob for a non-recursive check in the root
		// directory. This avoids walking the entire tree (which is
		// catastrophic in large monorepos with node_modules, etc.).
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err == nil && len(matches) > 0 {
			return true
		}
	}
	return false
}

func handles(server *powernapconfig.ServerConfig, filePath, workDir string) bool {
	return handlesFiletype(server.Command, server.FileTypes, filePath) &&
		hasRootMarkers(workDir, server.RootMarkers)
}

// probeServerFailure surfaces an actionable reason for a failed start by
// running `<command> --version` and returning its combined output. Some
// launchers (e.g. rustup proxies) exit immediately with an explanatory
// message that is not part of the JSON-RPC error.
func probeServerFailure(ctx context.Context, dir string, cfg config.LSPConfig, initErr error) string {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, cfg.Command, "--version")
	cmd.Dir = dir
	if len(cfg.Env) > 0 {
		env := os.Environ()
		for k, v := range cfg.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	msg := strings.Join(strings.Fields(string(out)), " ")
	if msg == "" {
		if err != nil {
			msg = err.Error()
		} else if initErr != nil {
			msg = initErr.Error()
		}
	}
	const maxLen = 400
	if len(msg) > maxLen {
		msg = msg[:maxLen] + "..."
	}
	return msg
}

// KillAll force-kills all the LSP clients.
//
// This is generally faster than [Manager.StopAll] because it doesn't wait for
// the server to exit gracefully, but it can lead to data loss if the server is
// in the middle of writing something.
// Generally it doesn't matter when shutting down tigerAgent, though.
func (s *Manager) KillAll(context.Context) {
	var wg sync.WaitGroup
	for name, client := range s.clients.Seq2() {
		wg.Go(func() {
			defer func() { s.callback(name, client, nil, "") }()
			client.Kill()
			client.SetServerState(StateStopped)
			s.clients.Del(name)
			slog.Debug("Killed LSP client", "name", name)
		})
	}
	wg.Wait()
}

// StopAll stops all running LSP clients and clears the client map.
func (s *Manager) StopAll(ctx context.Context) {
	var wg sync.WaitGroup
	for name, client := range s.clients.Seq2() {
		wg.Go(func() {
			defer func() { s.callback(name, client, nil, "") }()
			if err := client.Close(ctx); err != nil &&
				!errors.Is(err, io.EOF) &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, jsonrpc2.ErrClosed) &&
				err.Error() != "signal: killed" {
				slog.Warn("Failed to stop LSP client", "name", name, "error", err)
			}
			client.SetServerState(StateStopped)
			s.clients.Del(name)
			slog.Debug("Stopped LSP client", "name", name)
		})
	}
	wg.Wait()
}
