package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/backend"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/stats"
)

// ErrServerClosed is returned when the server is closed.
var ErrServerClosed = http.ErrServerClosed

// ParseHostURL parses a host flag value into a [url.URL]. Both host:port and
// tcp://host:port are accepted; the server only listens on TCP.
func ParseHostURL(host string) (*url.URL, error) {
	if host == "" {
		return nil, fmt.Errorf("invalid host: empty")
	}
	proto, addr, ok := strings.Cut(host, "://")
	if !ok {
		proto, addr = "tcp", host
	}
	if proto != "tcp" {
		return nil, fmt.Errorf("unsupported host scheme %q: only host:port or tcp://host:port is supported", proto)
	}
	parsed, err := url.Parse("tcp://" + addr)
	if err != nil {
		return nil, fmt.Errorf("invalid tcp address: %v", err)
	}
	if parsed.Port() == "" {
		return nil, fmt.Errorf("invalid tcp address %q: missing port", addr)
	}
	return &url.URL{Scheme: "tcp", Host: parsed.Host, Path: parsed.Path}, nil
}

// DefaultHost returns the default server host. The server only listens on
// TCP; the default binds loopback so a bare `tigerAgent` does not expose the
// API to the network.
func DefaultHost() string {
	return "tcp://127.0.0.1:6464"
}

// Server represents a tigerAgent server bound to a specific address.
type Server struct {
	// Addr is the TCP address the server binds.
	Addr    string
	network string

	h   *http.Server
	lns []net.Listener

	// lnMu guards lns, which is written by ListenAndServe and cleared by
	// Close/Shutdown.
	lnMu sync.Mutex

	backend  *backend.Backend
	statsSvc *stats.Service
	logger   *slog.Logger

	// authStore holds the web login token. Nil means authentication is disabled.
	authStore *AuthStore

	// webMu guards the browser session table and the per-IP login failure
	// log. It is independent from authStore's lock.
	webMu       sync.Mutex
	webSessions map[string]webSession
	webFails    map[string][]time.Time

	// Browser UI served at /app/. Assets are loaded once by EnableWebUI.
	webAssets map[string]webAsset
}

// SetLogger sets the logger for the server.
func (s *Server) PrewarmStats(ctx context.Context) {
	if s == nil || s.statsSvc == nil || s.backend == nil || s.backend.Config() == nil {
		return
	}
	view, err := s.backend.Config().ReadDesktopSettingsView()
	if err != nil {
		return
	}
	_, _ = s.statsSvc.Overview(ctx, view.Workdirs, stats.Options{})
}

func (s *Server) SetLogger(logger *slog.Logger) {
	s.logger = logger
}

// SetAutoExitOnIdle controls whether the server shuts itself down once its
// last workspace is removed. Call it before ListenAndServe; the explicit
// /v1/control shutdown path works regardless of this setting.
func (s *Server) SetAutoExitOnIdle(enabled bool) {
	s.backend.SetAutoExitOnIdle(enabled)
}

// Backend returns the server's backend. Intended for integration tests
// that drive lifecycle transitions (detach, grace tuning) against a live
// HTTP surface.
func (s *Server) Backend() *backend.Backend {
	return s.backend
}

// NewServer creates a new [Server] with the given network and address.
func NewServer(cfg *config.ConfigStore, network, address string) *Server {
	s := new(Server)
	s.Addr = address
	s.network = network

	// The backend is created with a shutdown callback that triggers a
	// graceful server shutdown when idle auto-exit is enabled and the last
	// workspace is removed. tigerAgent defaults to keeping the server up
	// (see [backend.DefaultAutoExitOnIdle]); --auto-exit restores the
	// embedded-server behavior.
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
func (s *Server) installHandler() {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	p.SetUnencryptedHTTP2(true)
	s.statsSvc = stats.NewService()
	c := &controllerV1{backend: s.backend, server: s, stats: s.statsSvc}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", c.handleGetHealth)
	mux.HandleFunc("GET /v1/version", c.handleGetVersion)
	mux.HandleFunc("GET /v1/config", c.handleGetConfig)
	mux.HandleFunc("GET /v1/settings", c.handleGetSettings)
	mux.HandleFunc("POST /v1/settings", c.handlePostSettings)
	mux.HandleFunc("PATCH /v1/settings", c.handlePatchSettings)
	mux.HandleFunc("POST /v1/settings/import", c.handlePostSettingsImport)
	mux.HandleFunc("GET /v1/settings/workdirs", c.handleGetSettingsWorkdirs)
	mux.HandleFunc("POST /v1/settings/workdirs", c.handlePostSettingsWorkdir)
	mux.HandleFunc("POST /v1/settings/workdirs/remove", c.handlePostSettingsWorkdirRemove)
	mux.HandleFunc("POST /v1/settings/workdirs/default", c.handlePostSettingsWorkdirDefault)
	mux.HandleFunc("POST /v1/settings/workdirs/validate", c.handlePostSettingsWorkdirsValidate)
	mux.HandleFunc("GET /v1/stats/overview", c.handleGetStatsOverview)
	mux.HandleFunc("POST /v1/settings/proxy/test", c.handlePostSettingsProxyTest)
	mux.HandleFunc("GET /v1/config/desktop", c.handleGetConfigDesktop)
	mux.HandleFunc("PATCH /v1/config/desktop", c.handlePatchConfigDesktop)
	mux.HandleFunc("GET /v1/config/browser", c.handleGetConfigBrowser)
	mux.HandleFunc("PATCH /v1/config/browser", c.handlePatchConfigBrowser)
	mux.HandleFunc("PUT /v1/config/model", c.handlePutConfigModel)
	mux.HandleFunc("GET /v1/config/providers", c.handleGetConfigProviders)
	mux.HandleFunc("PUT /v1/config/providers/{key}", c.handlePutConfigProvider)
	mux.HandleFunc("DELETE /v1/config/providers/{key}", c.handleDeleteConfigProvider)
	mux.HandleFunc("GET /v1/config/mcp", c.handleGetConfigMCP)
	mux.HandleFunc("PUT /v1/config/mcp", c.handlePutConfigMCP)
	mux.HandleFunc("POST /v1/config/mcp/remove", c.handlePostConfigMCPRemove)
	mux.HandleFunc("GET /v1/system/info", c.handleGetSystemInfo)
	mux.HandleFunc("GET /v1/logs", c.handleGetLogs)
	mux.HandleFunc("GET /v1/logs/{name}", c.handleGetLogFile)
	mux.HandleFunc("DELETE /v1/logs", c.handleDeleteLogs)
	mux.HandleFunc("GET /v1/fs/list", c.handleGetFSList)
	mux.HandleFunc("POST /v1/fs/validate", c.handlePostFSValidate)
	mux.HandleFunc("POST /v1/fs/mkdir", c.handlePostFSMkdir)
	mux.HandleFunc("GET /v1/skills/installed", c.handleGetSkillsInstalled)
	mux.HandleFunc("POST /v1/skills/install", c.handlePostSkillsInstall)
	mux.HandleFunc("POST /v1/skills/install-zip", c.handlePostSkillsInstallZip)
	mux.HandleFunc("POST /v1/skills/uninstall", c.handlePostSkillsUninstall)
	mux.HandleFunc("POST /v1/control", c.handlePostControl)
	mux.HandleFunc("PUT /v1/clients/{client_id}/lease", c.handlePutClientLease)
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
	mux.HandleFunc("POST /v1/workspaces/{id}/config/reload", c.handlePostWorkspaceConfigReload)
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
	mux.HandleFunc("PUT /v1/workspaces/{id}/files/content", c.handlePutWorkspaceFileContent)
	mux.HandleFunc("POST /v1/workspaces/{id}/files/rename", c.handlePostWorkspaceFileRename)
	mux.HandleFunc("POST /v1/workspaces/{id}/files/delete", c.handlePostWorkspaceFileDelete)
	mux.HandleFunc("POST /v1/workspaces/{id}/files/create", c.handlePostWorkspaceFileCreate)
	mux.HandleFunc("POST /v1/workspaces/{id}/files/upload", c.handlePostWorkspaceFileUpload)
	mux.HandleFunc("GET /v1/workspaces/{id}/files/raw", c.handleGetWorkspaceFileRaw)
	mux.HandleFunc("GET /v1/workspaces/{id}/git/status", c.handleGetWorkspaceGitStatus)
	mux.HandleFunc("GET /v1/workspaces/{id}/git/diff", c.handleGetWorkspaceGitDiff)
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
	// Browser UI. Static assets are public; /web/api/* uses the HttpOnly
	// cookie session (see websession.go).
	mux.HandleFunc("GET /{$}", s.handleWebRoot)
	mux.HandleFunc("GET /app", s.handleWebAppRedirect)
	mux.Handle("GET /app/", http.StripPrefix("/app", http.HandlerFunc(s.handleWebAsset)))
	mux.HandleFunc("GET /favicon.ico", s.handleWebFavicon)
	mux.HandleFunc("POST /web/api/login", s.handleWebLogin)
	mux.HandleFunc("GET /web/api/session", s.handleWebSession)
	mux.HandleFunc("POST /web/api/logout", s.handleWebLogout)
	mux.HandleFunc("GET /v1/skills/store", c.handleGetSkillStore)
	mux.HandleFunc("POST /v1/providers/probe-models", c.handlePostProbeModels)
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
// fail the decode instead of being read whole. The upload endpoint is exempt:
// it streams the body straight to disk (bounded by disk space, not memory), so
// the in-memory cap would reject large files for no reason.
func bodyLimitHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && !isStreamingUpload(r) {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// isStreamingUpload matches POST /v1/workspaces/{id}/files/upload, the only
// handler that never buffers its request body.
func isStreamingUpload(r *http.Request) bool {
	return r.Method == http.MethodPost &&
		strings.HasPrefix(r.URL.Path, "/v1/workspaces/") &&
		strings.HasSuffix(r.URL.Path, "/files/upload")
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
	lns, warnings, err := s.bindListener()
	if err != nil {
		s.lnMu.Unlock()
		return fmt.Errorf("failed to listen on %s: %w", s.Addr, err)
	}
	// Own the listeners so the "already started" guard can fire and
	// Close/Shutdown actually close them.
	s.lns = lns
	s.lnMu.Unlock()

	for _, w := range warnings {
		if s.logger != nil {
			s.logger.Warn(w, "address", s.Addr)
		}
	}
	if len(lns) == 1 {
		return s.Serve(lns[0])
	}
	errCh := make(chan error, len(lns))
	for _, ln := range lns {
		ln := ln
		go func() { errCh <- s.Serve(ln) }()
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

func (s *Server) localRequest(r *http.Request) bool {
	if s.network != "tcp" {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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
