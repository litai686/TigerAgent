// Package mcp provides functionality for managing Model Context Protocol (MCP)
// clients within the tigerAgent application.
package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/csync"
	"github.com/tigerAgent/tigerAgent/internal/executil"
	"github.com/tigerAgent/tigerAgent/internal/home"
	"github.com/tigerAgent/tigerAgent/internal/permission"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
	"github.com/tigerAgent/tigerAgent/internal/version"
)

func parseLevel(level mcp.LoggingLevel) slog.Level {
	switch level {
	case "info":
		return slog.LevelInfo
	case "notice":
		return slog.LevelInfo
	case "warning":
		return slog.LevelWarn
	default:
		return slog.LevelDebug
	}
}

// ClientSession wraps an mcp.ClientSession with a context cancel function so
// that the context created during session establishment is properly cleaned up
// on close.
type ClientSession struct {
	*mcp.ClientSession
	cancel context.CancelFunc
}

// Close cancels the session context and then closes the underlying session.
func (s *ClientSession) Close() error {
	s.cancel()
	return s.ClientSession.Close()
}

var (
	sessions = csync.NewMap[string, *ClientSession]()
	states   = csync.NewMap[string, ClientInfo]()
	broker   = pubsub.NewBroker[Event]()
	initOnce sync.Once
	initDone = make(chan struct{})

	// MCP state is process-wide (sessions/states/broker are package globals),
	// but Initialize is called by every workspace App. Guard it with a refcount
	// and a config signature: the server hosts several workspaces, each one
	// used to re-spawn every MCP server again, and a single workspace teardown
	// used to close the sessions all the other workspaces were still using.
	//
	// broker is created once for the process lifetime and never replaced or
	// shut down: SubscribeEvents readers and their goroutines live in every
	// workspace App, and swapping the broker out from under them was a data
	// race that also silently orphaned their subscriptions. Subscribers clean
	// themselves up when their ctx is cancelled (Broker.Subscribe).
	initMu   sync.Mutex
	initRefs int
	initSig  string
)

// State represents the current state of an MCP client
type State int

const (
	StateDisabled State = iota
	StateStarting
	StateConnected
	StateError
)

func (s State) String() string {
	switch s {
	case StateDisabled:
		return "disabled"
	case StateStarting:
		return "starting"
	case StateConnected:
		return "connected"
	case StateError:
		return "error"
	default:
		return "unknown"
	}
}

// EventType represents the type of MCP event
type EventType uint

const (
	EventStateChanged EventType = iota
	EventToolsListChanged
	EventPromptsListChanged
	EventResourcesListChanged
)

// Event represents an event in the MCP system
type Event struct {
	Type   EventType
	Name   string
	State  State
	Error  error
	Counts Counts
}

// Counts number of available tools, prompts, etc.
type Counts struct {
	Tools     int
	Prompts   int
	Resources int
}

// ClientInfo holds information about an MCP client's state
type ClientInfo struct {
	Name        string
	State       State
	Error       error
	Client      *ClientSession
	Counts      Counts
	ConnectedAt time.Time
}

// SubscribeEvents returns a channel for MCP events
func SubscribeEvents(ctx context.Context) <-chan pubsub.Event[Event] {
	return broker.Subscribe(ctx)
}

// GetStates returns the current state of all MCP clients
func GetStates() map[string]ClientInfo {
	return states.Copy()
}

// GetState returns the state of a specific MCP client
func GetState(name string) (ClientInfo, bool) {
	return states.Get(name)
}

// Close closes all MCP clients. This should be called during application shutdown.
func Close(ctx context.Context) error {
	initMu.Lock()
	if initRefs > 0 {
		initRefs--
	}
	if initRefs > 0 {
		// Another workspace still depends on the process-wide MCP sessions;
		// tearing them down here used to break every other workspace.
		initMu.Unlock()
		return nil
	}
	initSig = ""
	initMu.Unlock()

	closeSessions(ctx)
	// The shared broker stays alive: see the var block comment. Subscribers
	// (one per workspace App) exit when their own ctx is cancelled.
	return nil
}

// closeSessions shuts down every registered MCP client. It is shared by Close
// (last owner gone) and by Initialize when the last owner disappeared while
// the clients were still starting.
func closeSessions(ctx context.Context) {
	var wg sync.WaitGroup
	for name, session := range sessions.Seq2() {
		wg.Go(func() {
			done := make(chan error, 1)
			go func() {
				done <- session.Close()
			}()
			select {
			case err := <-done:
				if err != nil &&
					!errors.Is(err, io.EOF) &&
					!errors.Is(err, context.Canceled) &&
					err.Error() != "signal: killed" {
					slog.Warn("Failed to shutdown MCP client", "name", name, "error", err)
				}
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
}

// mcpConfigSignature renders the MCP configuration into a stable string so
// Initialize can skip re-initializing unchanged servers.
func mcpConfigSignature(cfg *config.ConfigStore) string {
	data, err := json.Marshal(cfg.Config().MCP)
	if err != nil {
		// Conservative: an unhashable config always re-initializes.
		return fmt.Sprintf("unhashable:%p", cfg)
	}
	return string(data)
}

// Retain registers one App's dependency on the process-wide MCP sessions. It
// must be called synchronously before a (possibly async) Initialize; otherwise
// a fast workspace teardown can Close before Initialize counts its ref, and the
// sessions spawned afterwards are never released.
func Retain() {
	initMu.Lock()
	initRefs++
	initMu.Unlock()
}

// Initialize initializes MCP clients based on the provided configuration.
//
// The MCP registry is process-wide, so repeated calls from different
// workspaces are refcounted (see Retain) and deduplicated by configuration
// signature: only the first workspace (or a config change) actually spawns
// the servers.
func Initialize(ctx context.Context, permissions permission.Service, cfg *config.ConfigStore) {
	sig := mcpConfigSignature(cfg)

	initMu.Lock()
	active := initRefs > 0
	needsInit := active && sig != initSig
	if needsInit {
		initSig = sig
	}
	initMu.Unlock()
	if !active {
		// The owning App was torn down before this async call ran: its ref is
		// already released and Close removed the sessions, so spawning here
		// would leak them.
		initOnce.Do(func() { close(initDone) })
		return
	}
	if !needsInit {
		initOnce.Do(func() { close(initDone) })
		return
	}

	slog.Info("Initializing MCP clients")
	var wg sync.WaitGroup
	// Initialize states for all configured MCPs
	for name, m := range cfg.Config().MCP {
		if m.Disabled {
			updateState(name, StateDisabled, nil, nil, Counts{})
			slog.Debug("Skipping disabled MCP", "name", name)
			continue
		}

		// Set initial starting state
		wg.Add(1)
		go func(name string, m config.MCPConfig) {
			defer func() {
				wg.Done()
				if r := recover(); r != nil {
					var err error
					switch v := r.(type) {
					case error:
						err = v
					case string:
						err = fmt.Errorf("panic: %s", v)
					default:
						err = fmt.Errorf("panic: %v", v)
					}
					updateState(name, StateError, err, nil, Counts{})
					slog.Error("Panic in MCP client initialization", "error", err, "name", name)
				}
			}()

			if err := initClient(ctx, cfg, name, m, cfg.Resolver()); err != nil {
				slog.Debug("Failed to initialize MCP client", "name", name, "error", err)
			}
		}(name, m)
	}
	wg.Wait()
	initOnce.Do(func() { close(initDone) })

	// The last owner may have been torn down while the clients above were still
	// starting; nobody is left to call Close, so release them here.
	initMu.Lock()
	orphaned := initRefs == 0
	if orphaned {
		initSig = ""
	}
	initMu.Unlock()
	if orphaned {
		closeSessions(ctx)
	}
}

// WaitForInit blocks until MCP initialization is complete.
// If Initialize was never called, this returns immediately.
func WaitForInit(ctx context.Context) error {
	select {
	case <-initDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InitializeSingle initializes a single MCP client by name.
func InitializeSingle(ctx context.Context, name string, cfg *config.ConfigStore) error {
	m, exists := cfg.Config().MCP[name]
	if !exists {
		return fmt.Errorf("mcp '%s' not found in configuration", name)
	}

	if m.Disabled {
		updateState(name, StateDisabled, nil, nil, Counts{})
		slog.Debug("Skipping disabled MCP", "name", name)
		return nil
	}

	return initClient(ctx, cfg, name, m, cfg.Resolver())
}

// initClient initializes a single MCP client with the given configuration.
func initClient(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, resolver config.VariableResolver) error {
	// Set initial starting state.
	updateState(name, StateStarting, nil, nil, Counts{})

	session, err := createSession(ctx, name, m, resolver)
	if err != nil {
		clearMCPData(name)
		return err
	}

	toolCount, err := registerSessionTools(ctx, cfg, name, session)
	if err != nil {
		slog.Error("Error listing tools", "error", err)
		updateState(name, StateError, err, nil, Counts{})
		closeSession(name, session)
		return err
	}

	prompts, err := getPrompts(ctx, session)
	if err != nil {
		slog.Error("Error listing prompts", "error", err)
		updateState(name, StateError, err, nil, Counts{})
		closeSession(name, session)
		return err
	}

	updatePrompts(name, prompts)

	resources, err := getResources(ctx, session)
	if err != nil {
		slog.Error("Error listing resources", "error", err)
		updateState(name, StateError, err, nil, Counts{})
		closeSession(name, session)
		return err
	}
	resourceCount := updateResources(name, resources)

	sessions.Set(name, session)

	updateState(name, StateConnected, nil, session, Counts{
		Tools:     toolCount,
		Prompts:   len(prompts),
		Resources: resourceCount,
	})

	return nil
}

// DisableSingle disables and closes a single MCP client by name.
func DisableSingle(cfg *config.ConfigStore, name string) error {
	// Serialize with getOrRenewClient to prevent a race where a
	// concurrent renewal rebuilds and re-registers the session after
	// we've torn it down.
	mu := renewLock(name)
	mu.Lock()
	defer mu.Unlock()

	if session, ok := sessions.Take(name); ok {
		closeSession(name, session)
	}

	// Clear tools, prompts, and resources for this MCP.
	clearMCPData(name)

	// Update state to disabled.
	updateState(name, StateDisabled, nil, nil, Counts{})

	slog.Info("Disabled mcp client", "name", name)
	return nil
}

// unknownServerErr explains a server name that has no live session. A bare
// "not available" leaves the caller nothing to correct to, and models that
// never learned the server names answer it by guessing again — so the message
// carries the names that do exist and the tool to call for their resources.
func unknownServerErr(cfg *config.ConfigStore, name string) error {
	names := cfg.Config().EnabledMCPNames()
	available := "none (no MCP server is enabled)"
	if len(names) > 0 {
		available = strings.Join(names, ", ")
	}
	if m, ok := cfg.Config().MCP[name]; ok && m.Disabled {
		return fmt.Errorf("mcp '%s' is disabled; enabled MCP servers: %s", name, available)
	}
	return fmt.Errorf(
		"mcp '%s' not found; enabled MCP servers: %s. Call list_mcp_resources without mcp_name to see their resources",
		name, available,
	)
}

func getOrRenewClient(ctx context.Context, cfg *config.ConfigStore, name string) (*ClientSession, error) {
	m := cfg.Config().MCP[name]
	timeout := mcpTimeout(m)

	// Fast path: reuse a healthy session without taking the renewal lock.
	if sess, ok := sessions.Get(name); ok {
		if err := pingSession(ctx, sess, timeout); err == nil {
			return sess, nil
		}
	}

	// Serialize renewals per server to prevent race conditions.
	mu := renewLock(name)
	mu.Lock()
	defer mu.Unlock()

	// Under the lock the map is stable.
	sess, ok := sessions.Get(name)
	if !ok {
		return nil, unknownServerErr(cfg, name)
	}

	// A concurrent goroutine may have already renewed the session.
	pingErr := pingSession(ctx, sess, timeout)
	if pingErr == nil {
		return sess, nil
	}

	state, _ := states.Get(name)
	// StateError closes the dead session and clears its tools, prompts,
	// and resources from the registry.
	updateState(name, StateError, maybeTimeoutErr(pingErr, timeout), nil, state.Counts)

	sess, err := createSession(ctx, name, m, cfg.Resolver())
	if err != nil {
		clearMCPData(name)
		return nil, err
	}

	// Re-list and re-register tools, prompts, and resources on the fresh session.
	var counts Counts
	counts.Tools, err = registerSessionTools(ctx, cfg, name, sess)
	if err != nil {
		updateState(name, StateError, err, nil, Counts{})
		closeSession(name, sess)
		return nil, err
	}

	prompts, err := getPrompts(ctx, sess)
	if err != nil {
		updateState(name, StateError, err, nil, Counts{})
		closeSession(name, sess)
		return nil, err
	}
	updatePrompts(name, prompts)
	counts.Prompts = len(prompts)

	resources, err := getResources(ctx, sess)
	if err != nil {
		updateState(name, StateError, err, nil, Counts{})
		closeSession(name, sess)
		return nil, err
	}
	counts.Resources = updateResources(name, resources)

	sessions.Set(name, sess)
	updateState(name, StateConnected, nil, sess, counts)
	return sess, nil
}

// updateState updates the state of an MCP client and publishes an event.
// When transitioning to StateError, it atomically removes and closes the session,
// and clears all registry entries to prevent stale tool advertisements.
func updateState(name string, state State, err error, client *ClientSession, counts Counts) {
	info := ClientInfo{
		Name:   name,
		State:  state,
		Error:  err,
		Client: client,
		Counts: counts,
	}
	switch state {
	case StateConnected:
		info.ConnectedAt = time.Now()
	case StateError:
		// A session that has errored is dead to us. Atomically remove it and
		// close it so the child process and its stdio pipes are released.
		// Clearing the tool registry keeps the agent from advertising tools
		// it can no longer call.
		if old, ok := sessions.Take(name); ok {
			closeSession(name, old)
		}
		// Drop every registry entry for the dead server.
		allTools.Del(name)
		allPrompts.Del(name)
		allResources.Del(name)
	}
	states.Set(name, info)

	// Publish state change event
	broker.Publish(pubsub.UpdatedEvent, Event{
		Type:   EventStateChanged,
		Name:   name,
		State:  state,
		Error:  err,
		Counts: counts,
	})
}

func createSession(ctx context.Context, name string, m config.MCPConfig, resolver config.VariableResolver) (*ClientSession, error) {
	timeout := mcpTimeout(m)
	mcpCtx, cancel := context.WithCancel(ctx)
	cancelTimer := time.AfterFunc(timeout, cancel)

	transport, err := createTransport(mcpCtx, m, resolver)
	if err != nil {
		updateState(name, StateError, err, nil, Counts{})
		slog.Error("Error creating MCP client", "error", err, "name", name)
		cancel()
		cancelTimer.Stop()
		return nil, err
	}

	client := mcp.NewClient(
		&mcp.Implementation{
			Name:    "tigerAgent",
			Version: version.Version,
			Title:   "tigerAgent",
		},
		&mcp.ClientOptions{
			ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
				broker.Publish(pubsub.UpdatedEvent, Event{
					Type: EventToolsListChanged,
					Name: name,
				})
			},
			PromptListChangedHandler: func(context.Context, *mcp.PromptListChangedRequest) {
				broker.Publish(pubsub.UpdatedEvent, Event{
					Type: EventPromptsListChanged,
					Name: name,
				})
			},
			ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) {
				broker.Publish(pubsub.UpdatedEvent, Event{
					Type: EventResourcesListChanged,
					Name: name,
				})
			},
			LoggingMessageHandler: func(ctx context.Context, req *mcp.LoggingMessageRequest) {
				level := parseLevel(req.Params.Level)
				slog.Log(ctx, level, "MCP log", "name", name, "logger", req.Params.Logger, "data", req.Params.Data)
			},
		},
	)

	session, err := client.Connect(mcpCtx, transport, nil)
	if err != nil {
		err = maybeStdioErr(err, transport)
		updateState(name, StateError, maybeTimeoutErr(err, timeout), nil, Counts{})
		slog.Error("MCP client failed to initialize", "error", err, "name", name)
		cancel()
		cancelTimer.Stop()
		return nil, err
	}

	cancelTimer.Stop()
	slog.Debug("MCP client initialized", "name", name)
	return &ClientSession{session, cancel}, nil
}

// maybeStdioErr if a stdio mcp prints an error in non-json format, it'll fail
// to parse, and the cli will then close it, causing the EOF error.
// so, if we got an EOF err, and the transport is STDIO, we try to exec it
// again with a timeout and collect the output so we can add details to the
// error.
// this happens particularly when starting things with npx, e.g. if node can't
// be found or some other error like that.
func maybeStdioErr(err error, transport mcp.Transport) error {
	if !errors.Is(err, io.EOF) {
		return err
	}
	ct, ok := transport.(*mcp.CommandTransport)
	if !ok {
		return err
	}
	if err2 := stdioCheck(ct.Command); err2 != nil {
		err = errors.Join(err, err2)
	}
	return err
}

func maybeTimeoutErr(err error, timeout time.Duration) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("timed out after %s", timeout)
	}
	return err
}

func createTransport(ctx context.Context, m config.MCPConfig, resolver config.VariableResolver) (mcp.Transport, error) {
	switch m.Type {
	case config.MCPStdio:
		command, err := resolver.ResolveValue(m.Command)
		if err != nil {
			return nil, fmt.Errorf("invalid mcp command: %w", err)
		}
		if strings.TrimSpace(command) == "" {
			return nil, fmt.Errorf("mcp stdio config requires a non-empty 'command' field")
		}
		args, err := m.ResolvedArgs(resolver)
		if err != nil {
			return nil, err
		}
		envs, err := m.ResolvedEnv(resolver)
		if err != nil {
			return nil, err
		}
		cmd := executil.CommandContext(ctx, home.Long(command), args...)
		cmd.Env = append(os.Environ(), envs...)
		return &mcp.CommandTransport{
			Command: cmd,
		}, nil
	case config.MCPHttp:
		url, err := m.ResolvedURL(resolver)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(url) == "" {
			return nil, fmt.Errorf("mcp http config requires a non-empty 'url' field")
		}
		headers, err := m.ResolvedHeaders(resolver)
		if err != nil {
			return nil, err
		}
		client := &http.Client{
			Transport: &headerRoundTripper{
				headers: headers,
			},
		}
		return &mcp.StreamableClientTransport{
			Endpoint:   url,
			HTTPClient: client,
		}, nil
	case config.MCPSSE:
		url, err := m.ResolvedURL(resolver)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(url) == "" {
			return nil, fmt.Errorf("mcp sse config requires a non-empty 'url' field")
		}
		headers, err := m.ResolvedHeaders(resolver)
		if err != nil {
			return nil, err
		}
		client := &http.Client{
			Transport: &headerRoundTripper{
				headers: headers,
			},
		}
		return &mcp.SSEClientTransport{
			Endpoint:   url,
			HTTPClient: client,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported mcp type: %s", m.Type)
	}
}

type headerRoundTripper struct {
	headers map[string]string
}

func (rt headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	for k, v := range rt.headers {
		req.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func mcpTimeout(m config.MCPConfig) time.Duration {
	return time.Duration(cmp.Or(m.Timeout, 10)) * time.Second
}

func stdioCheck(old *exec.Cmd) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	cmd := executil.CommandContext(ctx, old.Path, old.Args...)
	cmd.Env = old.Env
	out, err := cmd.CombinedOutput()
	if err == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil
	}
	return fmt.Errorf("%w: %s", err, string(out))
}

// closeSession closes an MCP session, logging only unexpected errors. EOF,
// context cancellation, and a killed child are the ordinary result of tearing
// a session down and are not worth surfacing.
func closeSession(name string, s *ClientSession) {
	if err := s.Close(); err != nil &&
		!errors.Is(err, io.EOF) &&
		!errors.Is(err, context.Canceled) &&
		err.Error() != "signal: killed" {
		slog.Warn("Error closing MCP session", "name", name, "error", err)
	}
}

// clearMCPData drops every registry entry for the named server.
func clearMCPData(name string) {
	allTools.Del(name)
	allPrompts.Del(name)
	allResources.Del(name)
}

// registerSessionTools lists tools from the session and registers them
// in the global tool registry. Returns the number of tools registered.
func registerSessionTools(ctx context.Context, cfg *config.ConfigStore, name string, session *ClientSession) (int, error) {
	tools, err := getTools(ctx, session)
	if err != nil {
		return 0, err
	}
	return updateTools(cfg, name, tools), nil
}

// pingSession pings a session with the server's configured timeout.
func pingSession(ctx context.Context, s *ClientSession, timeout time.Duration) error {
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.Ping(pingCtx, nil)
}

// renewLock returns a per-server mutex to serialize session renewals.
// Two concurrent tool calls can both observe a dead session and race to
// rebuild it: one may close the session the other just registered, or
// overwrite and leak a live replacement. Under this lock only the first
// arrival rebuilds; later arrivals re-check and reuse the healthy result.
var renewLocks = csync.NewMap[string, *sync.Mutex]()

func renewLock(name string) *sync.Mutex {
	return renewLocks.GetOrSet(name, func() *sync.Mutex {
		return &sync.Mutex{}
	})
}
