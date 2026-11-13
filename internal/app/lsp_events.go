package app

import (
	"context"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/lsp"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
)

// LSPEventType represents the type of LSP event
type LSPEventType string

const (
	LSPEventStateChanged       LSPEventType = "state_changed"
	LSPEventDiagnosticsChanged LSPEventType = "diagnostics_changed"
)

// LSPEvent represents an event in the LSP system
type LSPEvent struct {
	Type            LSPEventType
	Name            string
	State           lsp.ServerState
	Error           error
	ErrorType       string
	DiagnosticCount int
}

// LSPClientInfo holds information about an LSP client's state
type LSPClientInfo struct {
	Name            string
	State           lsp.ServerState
	Error           error
	ErrorType       string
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
			DiagnosticCount: diagnosticCount,
		})
	}
}
