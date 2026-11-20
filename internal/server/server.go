package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	httpswagger "github.com/swaggo/http-swagger/v2"
	"github.com/tigerAgent/tigerAgent/internal/backend"
	"github.com/tigerAgent/tigerAgent/internal/config"
	_ "github.com/tigerAgent/tigerAgent/internal/swagger"
)

// maxUnixSocketPathLen is the maximum length of a Unix domain socket
// path. The macOS sun_path field is 104 bytes; Linux allows 108. We
// use 104 so the resulting path is portable across both platforms.
const maxUnixSocketPathLen = 104

// socketDir returns the directory used for the tigerAgent Unix socket.
// It prefers $XDG_RUNTIME_DIR when set (systemd's per-user runtime
// directory on Linux), and otherwise falls back to [os.TempDir],
// which resolves to the per-user private $TMPDIR on macOS and to
// /tmp on Linux.
func socketDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return dir
	}
	return os.TempDir()
}

// ErrServerClosed is returned when the server is closed.
var ErrServerClosed = http.ErrServerClosed

// ParseHostURL parses a host URL into a [url.URL].
func ParseHostURL(host string) (*url.URL, error) {
	proto, addr, ok := strings.Cut(host, "://")
	if !ok {
		return nil, fmt.Errorf("invalid host format: %s", host)
	}

	var basePath string
	if proto == "tcp" {
		parsed, err := url.Parse("tcp://" + addr)
		if err != nil {
			return nil, fmt.Errorf("invalid tcp address: %v", err)
		}
		addr = parsed.Host
		basePath = parsed.Path
	}
	return &url.URL{
		Scheme: proto,
		Host:   addr,
		Path:   basePath,
	}, nil
}

// DefaultHost returns the default server host.
//
// On Windows the address is a named pipe under \\.\pipe\. On Unix
// platforms the socket lives in the per-user runtime directory
// returned by [socketDir] and is named tigerAgent-<uid>.sock, falling
// back to tigerAgent.sock when the current uid cannot be determined. If
// the composed path would exceed [maxUnixSocketPathLen] bytes (the
// macOS sun_path limit), we fall back to /tmp/tigerAgent-<uid>.sock so
// the socket remains bindable.
func DefaultHost() string {
	sock := "tigerAgent.sock"
	usr, err := user.Current()
	if err == nil && usr.Uid != "" {
		sock = fmt.Sprintf("tigerAgent-%s.sock", usr.Uid)
	}
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("npipe:////./pipe/%s", sock)
	}
	path := filepath.Join(socketDir(), sock)
	if len(path) > maxUnixSocketPathLen {
		path = filepath.Join("/tmp", sock)
	}
	return "unix://" + path
}

// Server represents a tigerAgent server bound to a specific address.
type Server struct {
	// Addr can be a TCP address, a Unix socket path, or a Windows named pipe.
	Addr    string
	network string

	h   *http.Server
	lns []net.Listener

	// lnMu guards lns, which is written by ListenAndServe and cleared by
	// Close/Shutdown.
	lnMu sync.Mutex

	backend *backend.Backend
	logger  *slog.Logger

	// TLS state. Nil tlsCfg means plaintext (unix/npipe, or an explicit
	// --tls=off deployment).
	tlsCfg *tls.Config
	tlsPin string

	// authStore holds the bearer token. Nil means requests are anonymous,
	// which is only acceptable for unix sockets and named pipes.
	authStore *AuthStore

	// startedAt feeds the uptime shown by the admin UI.
	startedAt time.Time

	// adminMu guards the admin UI session table and the per-IP login
	// failure log. It is independent from authStore's lock.
	adminMu       sync.Mutex
	adminSessions map[string]adminSession
	adminFails    map[string][]time.Time
}

// SetLogger sets the logger for the server.
func (s *Server) SetLogger(logger *slog.Logger) {
	s.logger = logger
}

// Backend returns the server's backend. Intended for integration tests
// that drive lifecycle transitions (detach, grace tuning) against a live
// HTTP surface.
func (s *Server) Backend() *backend.Backend {
	return s.backend
}

// DefaultServer returns a new [Server] with the default address.
func DefaultServer(cfg *config.ConfigStore) *Server {
	hostURL, err := ParseHostURL(DefaultHost())
	if err != nil {
		panic("invalid default host")
	}
	return NewServer(cfg, hostURL.Scheme, hostURL.Host)
}

// NewServer creates a new [Server] with the given network and address.
func NewServer(cfg *config.ConfigStore, network, address string) *Server {
	s := new(Server)
	s.Addr = address
	s.network = network
	s.startedAt = time.Now()

	// The backend is created with a shutdown callback that triggers
	// a graceful server shutdown (e.g. when the last workspace is
	// removed).
	s.backend = backend.New(context.Background(), cfg, func() {
		go func() {
			slog.Info("Shutting down server...")
			if err := s.Shutdown(context.Background()); err != nil {
				slog.Error("Failed to shutdown server", "error", err)
			}
		}()
	})
	s.installHandler()
	if network == "tcp" {
		s.h.Addr = address
	}
	return s
}

// installHandler builds the protocol/router around s.backend and
// assigns the resulting http.Server to s.h. Extracted from
// [NewServer] so test harnesses can wire a Server around a
// pre-constructed backend.
// TLSSetup carries everything the server needs to serve TLS.
type TLSSetup struct {
	// Config is the ready-to-use server TLS configuration.
	Config *tls.Config
	// Fingerprint is the server SPKI pin, printed at startup and served
	// by /v1/tls/info. Clients pin it; it is not a secret.
	Fingerprint string
}

// EnableTLS makes ListenAndServe serve TLS with the given setup. It must be
// called before ListenAndServe.
func (s *Server) EnableTLS(setup TLSSetup) {
	s.tlsCfg = setup.Config
	s.tlsPin = setup.Fingerprint
}

// TLSEnabled reports whether the server will serve TLS.
func (s *Server) TLSEnabled() bool { return s.tlsCfg != nil }

// TLSFingerprint returns the server SPKI pin ("" when TLS is disabled).
func (s *Server) TLSFingerprint() string { return s.tlsPin }

func (s *Server) installHandler() {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	p.SetUnencryptedHTTP2(true)
	c := &controllerV1{backend: s.backend, server: s}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", c.handleGetHealth)
	mux.HandleFunc("GET /v1/version", c.handleGetVersion)
	mux.HandleFunc("GET /v1/tls/info", c.handleGetTLSInfo)
	mux.HandleFunc("GET /v1/config", c.handleGetConfig)
	mux.HandleFunc("GET /v1/settings", c.handleGetSettings)
	mux.HandleFunc("POST /v1/settings", c.handlePostSettings)
	mux.HandleFunc("POST /v1/settings/proxy/test", c.handlePostSettingsProxyTest)
	mux.HandleFunc("GET /v1/system/info", c.handleGetSystemInfo)
	mux.HandleFunc("GET /v1/logs", c.handleGetLogs)
	mux.HandleFunc("GET /v1/logs/{name}", c.handleGetLogFile)
	mux.HandleFunc("DELETE /v1/logs", c.handleDeleteLogs)
	mux.HandleFunc("GET /v1/lsp/fix-targets", c.handleGetLSPFixTargets)
	mux.HandleFunc("GET /v1/fs/list", c.handleGetFSList)
	mux.HandleFunc("POST /v1/fs/validate", c.handlePostFSValidate)
	mux.HandleFunc("GET /v1/skills/installed", c.handleGetSkillsInstalled)
	mux.HandleFunc("POST /v1/skills/install", c.handlePostSkillsInstall)
	mux.HandleFunc("POST /v1/skills/install-zip", c.handlePostSkillsInstallZip)
	mux.HandleFunc("POST /v1/skills/uninstall", c.handlePostSkillsUninstall)
	mux.HandleFunc("POST /v1/control", c.handlePostControl)
	mux.HandleFunc("DELETE /v1/clients/{client_id}", c.handleDeleteClient)
	mux.HandleFunc("GET /v1/workspaces", c.handleGetWorkspaces)
	mux.HandleFunc("POST /v1/workspaces", c.handlePostWorkspaces)
	mux.HandleFunc("DELETE /v1/workspaces/{id}", c.handleDeleteWorkspaces)
	mux.HandleFunc("POST /v1/workspaces/{id}/current-session", c.handlePostWorkspaceCurrentSession)
	mux.HandleFunc("GET /v1/workspaces/{id}", c.handleGetWorkspace)
	mux.HandleFunc("GET /v1/workspaces/{id}/config", c.handleGetWorkspaceConfig)
	mux.HandleFunc("GET /v1/workspaces/{id}/events", c.handleGetWorkspaceEvents)
	mux.HandleFunc("GET /v1/workspaces/{id}/providers", c.handleGetWorkspaceProviders)
	mux.HandleFunc("GET /v1/workspaces/{id}/sessions", c.handleGetWorkspaceSessions)
	mux.HandleFunc("POST /v1/workspaces/{id}/sessions", c.handlePostWorkspaceSessions)
	mux.HandleFunc("GET /v1/workspaces/{id}/sessions/{sid}", c.handleGetWorkspaceSession)
	mux.HandleFunc("PUT /v1/workspaces/{id}/sessions/{sid}", c.handlePutWorkspaceSession)
	mux.HandleFunc("DELETE /v1/workspaces/{id}/sessions/{sid}", c.handleDeleteWorkspaceSession)
	mux.HandleFunc("GET /v1/workspaces/{id}/sessions/{sid}/history", c.handleGetWorkspaceSessionHistory)
	mux.HandleFunc("GET /v1/workspaces/{id}/sessions/{sid}/messages", c.handleGetWorkspaceSessionMessages)
	mux.HandleFunc("GET /v1/workspaces/{id}/sessions/{sid}/messages/user", c.handleGetWorkspaceSessionUserMessages)
	mux.HandleFunc("GET /v1/workspaces/{id}/messages/user", c.handleGetWorkspaceAllUserMessages)
	mux.HandleFunc("GET /v1/workspaces/{id}/sessions/{sid}/filetracker/files", c.handleGetWorkspaceSessionFileTrackerFiles)
	mux.HandleFunc("POST /v1/workspaces/{id}/filetracker/read", c.handlePostWorkspaceFileTrackerRead)
	mux.HandleFunc("GET /v1/workspaces/{id}/filetracker/lastread", c.handleGetWorkspaceFileTrackerLastRead)
	mux.HandleFunc("GET /v1/workspaces/{id}/lsps", c.handleGetWorkspaceLSPs)
	mux.HandleFunc("GET /v1/workspaces/{id}/lsps/{lsp}/diagnostics", c.handleGetWorkspaceLSPDiagnostics)
	mux.HandleFunc("POST /v1/workspaces/{id}/lsps/{lsp}/fix", c.handlePostWorkspaceLSPFix)
	mux.HandleFunc("GET /v1/workspaces/{id}/lsps/{lsp}/fix", c.handleGetWorkspaceLSPFix)
	mux.HandleFunc("POST /v1/workspaces/{id}/lsps/start", c.handlePostWorkspaceLSPStart)
	mux.HandleFunc("POST /v1/workspaces/{id}/lsps/stop", c.handlePostWorkspaceLSPStopAll)
	mux.HandleFunc("POST /v1/workspaces/{id}/lsps/{lsp}/start", c.handlePostWorkspaceLSPStartByName)
	mux.HandleFunc("POST /v1/workspaces/{id}/lsps/{lsp}/restart", c.handlePostWorkspaceLSPRestartByName)
	mux.HandleFunc("GET /v1/lsp/catalog", c.handleGetLSPCatalog)
	mux.HandleFunc("POST /v1/lsp/doctor", c.handlePostLSPDoctor)
	mux.HandleFunc("POST /v1/lsp/install", c.handlePostLSPInstall)
	mux.HandleFunc("POST /v1/lsp/fix", c.handlePostLSPFix)
	mux.HandleFunc("POST /v1/lsp/uninstall", c.handlePostLSPUninstall)
	mux.HandleFunc("GET /v1/lsp/jobs", c.handleGetLSPJobs)
	mux.HandleFunc("GET /v1/lsp/jobs/{job_id}", c.handleGetLSPJob)
	mux.HandleFunc("POST /v1/lsp/jobs/{job_id}/cancel", c.handlePostLSPJobCancel)
	mux.HandleFunc("GET /v1/workspaces/{id}/permissions/skip", c.handleGetWorkspacePermissionsSkip)
	mux.HandleFunc("POST /v1/workspaces/{id}/permissions/skip", c.handlePostWorkspacePermissionsSkip)
	mux.HandleFunc("POST /v1/workspaces/{id}/permissions/grant", c.handlePostWorkspacePermissionsGrant)
	mux.HandleFunc("GET /v1/workspaces/{id}/agent", c.handleGetWorkspaceAgent)
	mux.HandleFunc("POST /v1/workspaces/{id}/agent", c.handlePostWorkspaceAgent)
	mux.HandleFunc("POST /v1/workspaces/{id}/agent/init", c.handlePostWorkspaceAgentInit)
	mux.HandleFunc("POST /v1/workspaces/{id}/agent/update", c.handlePostWorkspaceAgentUpdate)
	mux.HandleFunc("GET /v1/workspaces/{id}/agent/sessions/{sid}", c.handleGetWorkspaceAgentSession)
	mux.HandleFunc("POST /v1/workspaces/{id}/agent/sessions/{sid}/cancel", c.handlePostWorkspaceAgentSessionCancel)
	mux.HandleFunc("GET /v1/workspaces/{id}/agent/sessions/{sid}/prompts/queued", c.handleGetWorkspaceAgentSessionPromptQueued)
	mux.HandleFunc("GET /v1/workspaces/{id}/agent/sessions/{sid}/prompts/list", c.handleGetWorkspaceAgentSessionPromptList)
	mux.HandleFunc("POST /v1/workspaces/{id}/agent/sessions/{sid}/prompts/clear", c.handlePostWorkspaceAgentSessionPromptClear)
	mux.HandleFunc("POST /v1/workspaces/{id}/agent/sessions/{sid}/summarize", c.handlePostWorkspaceAgentSessionSummarize)
	mux.HandleFunc("POST /v1/workspaces/{id}/agent/sessions/{sid}/undo", c.handlePostWorkspaceAgentSessionUndo)
	mux.HandleFunc("POST /v1/workspaces/{id}/agent/sessions/{sid}/shell", c.handlePostWorkspaceAgentSessionShell)
	mux.HandleFunc("POST /v1/workspaces/{id}/config/set", c.handlePostWorkspaceConfigSet)
	mux.HandleFunc("POST /v1/workspaces/{id}/config/remove", c.handlePostWorkspaceConfigRemove)
	mux.HandleFunc("POST /v1/workspaces/{id}/config/model", c.handlePostWorkspaceConfigModel)
	mux.HandleFunc("POST /v1/workspaces/{id}/config/compact", c.handlePostWorkspaceConfigCompact)
	mux.HandleFunc("POST /v1/workspaces/{id}/config/provider-key", c.handlePostWorkspaceConfigProviderKey)
	mux.HandleFunc("GET /v1/workspaces/{id}/project/needs-init", c.handleGetWorkspaceProjectNeedsInit)
	mux.HandleFunc("POST /v1/workspaces/{id}/project/init", c.handlePostWorkspaceProjectInit)
	mux.HandleFunc("GET /v1/workspaces/{id}/project/init-prompt", c.handleGetWorkspaceProjectInitPrompt)
	mux.HandleFunc("GET /v1/workspaces/{id}/project-memory", c.handleGetWorkspaceProjectMemory)
	mux.HandleFunc("POST /v1/workspaces/{id}/project-memory", c.handlePostWorkspaceProjectMemory)
	mux.HandleFunc("GET /v1/workspaces/{id}/git-info", c.handleGetWorkspaceGitInfo)
	mux.HandleFunc("GET /v1/workspaces/{id}/files", c.handleGetWorkspaceFiles)
	mux.HandleFunc("GET /v1/workspaces/{id}/files/content", c.handleGetWorkspaceFileContent)
	mux.HandleFunc("GET /v1/workspaces/{id}/files/raw", c.handleGetWorkspaceFileRaw)
	mux.HandleFunc("GET /v1/workspaces/{id}/git/status", c.handleGetWorkspaceGitStatus)
	mux.HandleFunc("GET /v1/workspaces/{id}/git/diff", c.handleGetWorkspaceGitDiff)
	mux.HandleFunc("GET /v1/workspaces/{id}/git/commands", c.handleGetWorkspaceGitCommands)
	mux.HandleFunc("POST /v1/workspaces/{id}/git/exec", c.handlePostWorkspaceGitExec)
	mux.HandleFunc("GET /v1/workspaces/{id}/terminals", c.handleGetWorkspaceTerminals)
	mux.HandleFunc("POST /v1/workspaces/{id}/terminals", c.handlePostWorkspaceTerminals)
	mux.HandleFunc("POST /v1/workspaces/{id}/terminals/{tid}/input", c.handlePostWorkspaceTerminalInput)
	mux.HandleFunc("POST /v1/workspaces/{id}/terminals/{tid}/resize", c.handlePostWorkspaceTerminalResize)
	mux.HandleFunc("POST /v1/workspaces/{id}/terminals/{tid}/attach", c.handlePostWorkspaceTerminalAttach)
	mux.HandleFunc("DELETE /v1/workspaces/{id}/terminals/{tid}/attach", c.handleDeleteWorkspaceTerminalAttach)
	mux.HandleFunc("GET /v1/workspaces/{id}/terminals/{tid}/output", c.handleGetWorkspaceTerminalOutput)
	mux.HandleFunc("DELETE /v1/workspaces/{id}/terminals/{tid}", c.handleDeleteWorkspaceTerminal)
	mux.HandleFunc("GET /v1/terminal-targets", c.handleGetTerminalTargets)
	mux.HandleFunc("GET /v1/workspaces/{id}/shell-jobs", c.handleGetWorkspaceShellJobs)
	mux.HandleFunc("GET /v1/workspaces/{id}/shell-jobs/{jid}", c.handleGetWorkspaceShellJobOutput)
	mux.HandleFunc("DELETE /v1/workspaces/{id}/shell-jobs/{jid}", c.handleDeleteWorkspaceShellJob)
	mux.HandleFunc("GET /v1/workspaces/{id}/skills", c.handleGetWorkspaceSkills)
	mux.HandleFunc("POST /v1/workspaces/{id}/skills/reload", c.handlePostWorkspaceSkillsReload)
	mux.HandleFunc("POST /v1/workspaces/{id}/skills/read", c.handlePostWorkspaceSkillRead)
	mux.HandleFunc("POST /v1/workspaces/{id}/mcp/refresh-tools", c.handlePostWorkspaceMCPRefreshTools)
	mux.HandleFunc("POST /v1/workspaces/{id}/mcp/read-resource", c.handlePostWorkspaceMCPReadResource)
	mux.HandleFunc("POST /v1/workspaces/{id}/mcp/get-prompt", c.handlePostWorkspaceMCPGetPrompt)
	mux.HandleFunc("GET /v1/workspaces/{id}/mcp/states", c.handleGetWorkspaceMCPStates)
	mux.HandleFunc("POST /v1/workspaces/{id}/mcp/refresh-prompts", c.handlePostWorkspaceMCPRefreshPrompts)
	mux.HandleFunc("POST /v1/workspaces/{id}/mcp/refresh-resources", c.handlePostWorkspaceMCPRefreshResources)
	mux.HandleFunc("POST /v1/workspaces/{id}/mcp/docker/enable", c.handlePostWorkspaceMCPEnableDocker)
	mux.HandleFunc("POST /v1/workspaces/{id}/mcp/docker/disable", c.handlePostWorkspaceMCPDisableDocker)
	mux.Handle("/v1/docs/", httpswagger.WrapHandler)
	// Admin UI: static assets are public, /admin/api/* authenticates with a
	// cookie session (see admin.go).
	mux.HandleFunc("GET /admin", s.handleAdminIndex)
	mux.Handle("GET /admin/", http.StripPrefix("/admin/", s.adminAssets()))
	mux.HandleFunc("POST /admin/api/login", s.handleAdminLogin)
	mux.HandleFunc("POST /admin/api/logout", s.handleAdminLogout)
	mux.HandleFunc("GET /admin/api/state", s.handleAdminState)
	mux.HandleFunc("POST /admin/api/tokens", s.handleAdminCreateToken)
	mux.HandleFunc("DELETE /admin/api/tokens/{id}", s.handleAdminDeleteToken)
	s.h = &http.Server{
		Protocols:   &p,
		Handler:     s.recoverHandler(s.loggingHandler(s.authHandler(bodyLimitHandler(mux)))),
		ConnContext: s.connContext,
		ConnState:   s.connState,
	}
}

// maxRequestBodyBytes caps every request body. Handlers decode JSON straight
// from r.Body, and a base64 attachment is trivial to inflate, so without a cap
// a single POST can buffer an unbounded amount of memory. 128 MiB leaves room
// for one message carrying several max-size (20 MB) images, which base64
// inflates by a third.
const maxRequestBodyBytes = 128 << 20

// bodyLimitHandler wraps r.Body in http.MaxBytesReader so oversized payloads
// fail the decode instead of being read whole.
func bodyLimitHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// Handler returns the server's HTTP handler. Exposed so test harnesses
// can wrap it in an httptest.Server without going through the
// production listener setup.
func (s *Server) Handler() http.Handler {
	return s.h.Handler
}

// Serve accepts incoming connections on the listener.
func (s *Server) Serve(ln net.Listener) error {
	return s.h.Serve(ln)
}

// ListenAndServe starts the server and begins accepting connections.
//
// A wildcard TCP address (empty host, e.g. ":18471") is bound once per
// address family so IPv4 and IPv6 are separate listeners; everything else
// yields a single listener. IPv4 is required: its bind failure aborts
// startup. IPv6 is optional: when it cannot bind (IPv6 disabled, say) the
// server keeps serving IPv4 and logs a warning.
func (s *Server) ListenAndServe() error {
	s.lnMu.Lock()
	if len(s.lns) != 0 {
		s.lnMu.Unlock()
		return fmt.Errorf("server already started")
	}
	lns, removedStale, warnings, err := s.bindListener()
	if err != nil {
		s.lnMu.Unlock()
		return fmt.Errorf("failed to listen on %s: %w", s.Addr, err)
	}
	// Own the listeners so the "already started" guard can fire and
	// Close/Shutdown actually close them.
	s.lns = lns
	s.lnMu.Unlock()

	if removedStale && s.logger != nil {
		s.logger.Warn("Removed stale socket before binding", "address", s.Addr)
	}
	for _, w := range warnings {
		if s.logger != nil {
			s.logger.Warn(w, "address", s.Addr)
		}
	}
	if s.tlsCfg != nil {
		s.h.TLSConfig = s.tlsCfg
	}

	serve := s.Serve
	if s.tlsCfg != nil {
		// ServeTLS with empty file arguments uses TLSConfig.Certificates, and
		// keeps net/http's ALPN/h2 plumbing intact (a manual tls.NewListener
		// would bypass it).
		serve = func(ln net.Listener) error { return s.h.ServeTLS(ln, "", "") }
	}
	if len(lns) == 1 {
		return serve(lns[0])
	}
	errCh := make(chan error, len(lns))
	for _, ln := range lns {
		ln := ln
		go func() { errCh <- serve(ln) }()
	}
	// Every listener shares one http.Server: the first failure takes the
	// whole listener down instead of leaving a half-serving process behind.
	err = <-errCh
	s.closeListeners()
	return err
}

func (s *Server) closeListeners() {
	s.lnMu.Lock()
	lns := s.lns
	s.lns = nil
	s.lnMu.Unlock()
	for _, ln := range lns {
		ln.Close()
	}
}

// Close force closes all listeners and connections.
func (s *Server) Close() error {
	defer func() { s.closeListeners() }()
	return s.h.Close()
}

// Shutdown gracefully shuts down the server without interrupting active
// connections.
func (s *Server) Shutdown(ctx context.Context) error {
	defer func() { s.closeListeners() }()
	return s.h.Shutdown(ctx)
}

func (s *Server) logDebug(r *http.Request, msg string, args ...any) {
	if s.logger != nil {
		s.logger.With(
			slog.String("method", r.Method),
			slog.String("url", r.URL.String()),
			slog.String("remote_addr", r.RemoteAddr),
		).Debug(msg, args...)
	}
}

func (s *Server) logError(r *http.Request, msg string, args ...any) {
	if s.logger != nil {
		s.logger.With(
			slog.String("method", r.Method),
			slog.String("url", r.URL.String()),
			slog.String("remote_addr", r.RemoteAddr),
		).Error(msg, args...)
	}
}
