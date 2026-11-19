package backend

import (
	"context"
	"errors"
	"fmt"
	"sync"

	tea "charm.land/bubbletea/v2"

	mcptools "github.com/tigerAgent/tigerAgent/internal/agent/tools/mcp"
	"github.com/tigerAgent/tigerAgent/internal/app"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/lsp"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
)

// SubscribeEvents returns a per-caller event channel for a workspace.
// Each caller receives all events; multiple callers do not compete.
func (b *Backend) SubscribeEvents(ctx context.Context, workspaceID string) (<-chan pubsub.Event[tea.Msg], error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}

	return ws.Events(ctx), nil
}

// GetLSPStates returns the state of all LSP clients in the workspace.
func (b *Backend) GetLSPStates(workspaceID string) (map[string]app.LSPClientInfo, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	if ws.App == nil {
		return nil, errors.New("workspace has no application instance")
	}

	return ws.App.GetLSPStatesWithManaged(), nil
}

// GetLSPDiagnostics returns diagnostics for a specific LSP client in
// the workspace.
func (b *Backend) GetLSPDiagnostics(workspaceID, lspName string) (any, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}

	for name, client := range ws.LSPManager.Clients().Seq2() {
		if name == lspName {
			return client.GetDiagnostics(), nil
		}
	}

	return nil, ErrLSPClientNotFound
}

// GetWorkspaceConfig returns the workspace-level configuration.
func (b *Backend) GetWorkspaceConfig(workspaceID string) (*config.Config, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}

	return ws.Cfg.Config(), nil
}

// GetWorkspaceProviders returns the configured providers for a
// workspace.
func (b *Backend) GetWorkspaceProviders(workspaceID string) (any, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}

	cfg := ws.Cfg.Config()
	providers := []config.ProviderConfig{}
	for _, pc := range cfg.Providers.Seq2() {
		providers = append(providers, pc)
	}
	return providers, nil
}

// LSPStart starts an LSP server for the given path.
func (b *Backend) LSPStart(ctx context.Context, workspaceID, path string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	ws.LSPManager.Start(ctx, path)
	return nil
}

// LSPStopAll stops all LSP servers for a workspace.
func (b *Backend) LSPStopAll(ctx context.Context, workspaceID string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}

	ws.LSPManager.StopAll(ctx)
	return nil
}

// LSPFixTargets returns the language servers the server can install itself,
// plus manual-install hints for the rest.
func (b *Backend) LSPFixTargets() []lsp.FixTarget {
	return lsp.FixTargets()
}

// LSPFixResult is the state of one install-and-start repair.
type LSPFixResult struct {
	Name    string
	Running bool
	Output  string
	State   lsp.ServerState
	Error   string
}

// LSPFixJob tracks one repair. Installs live outside the request because npm
// and cargo regularly take minutes, longer than any client HTTP timeout.
type LSPFixJob struct {
	mu     sync.Mutex
	result LSPFixResult
}

func (j *LSPFixJob) snapshot() LSPFixResult {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.result
}

func lspFixKey(workspaceID, name string) string {
	return workspaceID + "\x00" + name
}

// LSPFixStart schedules an install-and-start repair for the named language
// server and returns immediately with the job state. Calling it again while
// the same repair runs returns the running job instead of starting a second
// package manager. Callers poll LSPFixStatus for the outcome.
func (b *Backend) LSPFixStart(workspaceID, name string) (LSPFixResult, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return LSPFixResult{}, err
	}
	if ws.App == nil {
		return LSPFixResult{}, errors.New("workspace has no application instance")
	}
	if !lsp.IsFixable(name) {
		return LSPFixResult{}, fmt.Errorf("该语言服务器不支持自动安装: %s", name)
	}

	key := lspFixKey(workspaceID, name)
	job, ok := b.lspFixes.Get(key)
	if !ok {
		job = &LSPFixJob{}
		b.lspFixes.Set(key, job)
	}

	job.mu.Lock()
	if job.result.Running {
		snapshot := job.result
		job.mu.Unlock()
		return snapshot, nil
	}
	job.result = LSPFixResult{Name: name, Running: true, State: lsp.StateUnstarted}
	job.mu.Unlock()

	go b.runLSPFix(ws, job, name)
	return job.snapshot(), nil
}

// LSPFixStatus returns the current state of the named repair. The second
// return value is false when no repair was ever requested for that server.
func (b *Backend) LSPFixStatus(workspaceID, name string) (LSPFixResult, bool) {
	job, ok := b.lspFixes.Get(lspFixKey(workspaceID, name))
	if !ok {
		return LSPFixResult{Name: name}, false
	}
	return job.snapshot(), true
}

// runLSPFix installs the binary on the server host and starts the server. The
// workspace context is used so closing the workspace abandons the repair.
func (b *Backend) runLSPFix(ws *Workspace, job *LSPFixJob, name string) {
	var proxyURL string
	if cfg := ws.Cfg.Config(); cfg != nil && cfg.AgentProxy != nil && cfg.AgentProxy.Enabled {
		proxyURL = cfg.AgentProxy.URL
	}

	output, fixErr := lsp.Fix(ws.ctx, name, proxyURL)

	result := LSPFixResult{Name: name, Running: false, Output: output}
	if fixErr != nil {
		result.Error = fixErr.Error()
	} else {
		// A forced start ignores the auto-start allowlist: the user asked for
		// this server explicitly.
		_ = ws.LSPManager.StartByName(ws.ctx, name)
		if info, ok := ws.App.GetLSPState(name); ok {
			result.State = info.State
			if info.Error != nil {
				result.Error = info.Error.Error()
			}
		}
	}

	job.mu.Lock()
	job.result = result
	job.mu.Unlock()
}

// MCPGetStates returns the current state of all MCP clients.
func (b *Backend) MCPGetStates(_ string) map[string]mcptools.ClientInfo {
	return mcptools.GetStates()
}

// MCPRefreshPrompts refreshes prompts for a named MCP client.
func (b *Backend) MCPRefreshPrompts(ctx context.Context, _ string, name string) {
	mcptools.RefreshPrompts(ctx, name)
}

// MCPRefreshResources refreshes resources for a named MCP client.
func (b *Backend) MCPRefreshResources(ctx context.Context, _ string, name string) {
	mcptools.RefreshResources(ctx, name)
}
