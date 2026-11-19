package app

import (
	"context"
	"time"

	"github.com/admAgent/admAgent/internal/lsp"
	"github.com/admAgent/admAgent/internal/lsp/managed"
	"github.com/admAgent/admAgent/internal/pubsub"
)

// LSPEventType represents the type of LSP event
type LSPEventType string

const (
	LSPEventStateChanged       LSPEventType = "state_changed"
	LSPEventDiagnosticsChanged LSPEventType = "diagnostics_changed"
	LSPEventInstallProgress    LSPEventType = "install_progress"
	LSPEventJobFinished        LSPEventType = "job_finished"
)

// LSPEvent represents an event in the LSP system
type LSPEvent struct {
	Type            LSPEventType
	Name            string
	State           lsp.ServerState
	Error           error
	ErrorType       string
	Reason          string
	Fix             *managed.Fix
	Guide           *managed.Guide
	Runtime         *managed.RuntimeInfo
	ServerVersion   string
	Managed         bool
	Job             *managed.JobInfo
	DiagnosticCount int
}

// LSPClientInfo holds information about an LSP client's state
type LSPClientInfo struct {
	Name            string
	State           lsp.ServerState
	Error           error
	ErrorType       string
	Reason          string
	Fix             *managed.Fix
	Guide           *managed.Guide
	Runtime         *managed.RuntimeInfo
	ServerVersion   string
	Managed         bool
	Client          *lsp.Client
	DiagnosticCount int
	ConnectedAt     time.Time
}

// SubscribeLSPEvents returns a channel for LSP events scoped to this
// application (workspace) instance. Each workspace only receives the
// events published by its own LSP manager.
func (app *App) SubscribeLSPEvents(ctx context.Context) <-chan pubsub.Event[LSPEvent] {
	return app.lspBroker.Subscribe(ctx)
}

// GetLSPStates returns the current state of all LSP clients.
func (app *App) GetLSPStates() map[string]LSPClientInfo {
	return app.lspStates.Copy()
}

// GetLSPStatesWithManaged merges the curated managed catalog into the
// workspace state so the panel can offer install/repair actions for servers
// that have no client yet.
func (app *App) GetLSPStatesWithManaged() map[string]LSPClientInfo {
	states := app.GetLSPStates()
	if app.LSPManager == nil {
		return states
	}
	for _, entry := range app.LSPManager.ManagedCatalog() {
		if _, ok := states[entry.Name]; ok {
			continue
		}
		status, ok := app.LSPManager.ManagedStatus(entry.Name)
		if !ok {
			continue
		}
		states[entry.Name] = LSPClientInfo{
			Name:          entry.Name,
			State:         lsp.StateUnstarted,
			Reason:        status.Reason,
			Fix:           status.Fix,
			Guide:         status.Guide,
			Runtime:       status.Runtime,
			ServerVersion: status.Version,
			Managed:       status.Managed,
		}
	}
	return states
}

// GetLSPState returns the state of a specific LSP client.
func (app *App) GetLSPState(name string) (LSPClientInfo, bool) {
	return app.lspStates.Get(name)
}

// updateLSPState updates the state of an LSP client and publishes an event.
// errType carries the lsp.ErrorType* classification of err (empty when there
// is no failure), letting clients tell "not installed" from "startup failed".
func (app *App) updateLSPState(name string, state lsp.ServerState, err error, errType string, client *lsp.Client, diagnosticCount int) {
	info := LSPClientInfo{
		Name:            name,
		State:           state,
		Error:           err,
		ErrorType:       errType,
		Client:          client,
		DiagnosticCount: diagnosticCount,
	}
	if app.LSPManager != nil {
		if status, ok := app.LSPManager.ManagedStatus(name); ok {
			info.Reason = status.Reason
			info.Fix = status.Fix
			info.Guide = status.Guide
			info.Runtime = status.Runtime
			info.ServerVersion = status.Version
			info.Managed = status.Managed
			if state == lsp.StateError && status.Installed && info.Fix == nil {
				info.Reason = "startup_failed"
				info.Fix = &managed.Fix{Kind: "retry", Server: name}
			}
		}
	}
	if state == lsp.StateReady {
		info.ConnectedAt = time.Now()
	} else if existing, ok := app.lspStates.Get(name); ok {
		info.ConnectedAt = existing.ConnectedAt
	}
	app.lspStates.Set(name, info)

	// Publish state change event
	app.lspBroker.Publish(pubsub.UpdatedEvent, LSPEvent{
		Type:            LSPEventStateChanged,
		Name:            name,
		State:           state,
		Error:           err,
		ErrorType:       errType,
		Reason:          info.Reason,
		Fix:             info.Fix,
		Guide:           info.Guide,
		Runtime:         info.Runtime,
		ServerVersion:   info.ServerVersion,
		Managed:         info.Managed,
		DiagnosticCount: diagnosticCount,
	})
}

// updateLSPDiagnostics updates the diagnostic count for an LSP client and publishes an event
func (app *App) updateLSPDiagnostics(name string, diagnosticCount int) {
	if info, exists := app.lspStates.Get(name); exists {
		info.DiagnosticCount = diagnosticCount
		app.lspStates.Set(name, info)

		// Publish diagnostics change event
		app.lspBroker.Publish(pubsub.UpdatedEvent, LSPEvent{
			Type:            LSPEventDiagnosticsChanged,
			Name:            name,
			State:           info.State,
			Error:           info.Error,
			ErrorType:       info.ErrorType,
			Reason:          info.Reason,
			Fix:             info.Fix,
			Guide:           info.Guide,
			Runtime:         info.Runtime,
			ServerVersion:   info.ServerVersion,
			Managed:         info.Managed,
			DiagnosticCount: diagnosticCount,
		})
	}
}

// PublishLSPJobEvent forwards a managed install job to this workspace's
// LSP event stream.
func (app *App) PublishLSPJobEvent(info managed.JobInfo) {
	typ := LSPEventInstallProgress
	switch info.Status {
	case managed.JobSucceeded, managed.JobFailed, managed.JobCanceled:
		typ = LSPEventJobFinished
	}
	app.lspBroker.Publish(pubsub.UpdatedEvent, LSPEvent{
		Type: typ,
		Name: info.Name,
		Job:  &info,
	})
}
