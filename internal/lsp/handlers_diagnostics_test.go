package lsp

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/csync"
)

func diagnosticsParams(t *testing.T, uri string, count int) json.RawMessage {
	t.Helper()
	diagnostics := make([]protocol.Diagnostic, 0, count)
	for range count {
		diagnostics = append(diagnostics, protocol.Diagnostic{Severity: protocol.SeverityError})
	}
	raw, err := json.Marshal(protocol.PublishDiagnosticsParams{
		URI:         protocol.DocumentURI(uri),
		Diagnostics: diagnostics,
	})
	require.NoError(t, err)
	return raw
}

func newTestDiagnosticsClient() *Client {
	return &Client{
		name:        "test",
		diagnostics: csync.NewVersionedMap[protocol.DocumentURI, []protocol.Diagnostic](),
	}
}

// A single save makes the server publish diagnostics for every affected file.
// Those notifications must be coalesced into one callback, otherwise one edit
// fans out into dozens of downstream SSE events (73 were measured in practice).
func TestHandleDiagnosticsCoalescesBurst(t *testing.T) {
	client := newTestDiagnosticsClient()

	var mu sync.Mutex
	var counts []int
	client.SetDiagnosticsCallback(func(_ string, count int) {
		mu.Lock()
		defer mu.Unlock()
		counts = append(counts, count)
	})

	for i := range 30 {
		HandleDiagnostics(client, diagnosticsParams(t, fmt.Sprintf("file:///f%d.go", i), 1))
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(counts) == 1
	}, 2*time.Second, 10*time.Millisecond, "a burst must collapse into a single callback")

	mu.Lock()
	require.Equal(t, 30, counts[0], "the callback must report the final total")
	mu.Unlock()

	// The cache stays immediately readable: the diagnostics tool reads the map
	// directly and must not wait for the debounce window.
	require.Len(t, client.GetDiagnostics(), 30)
}

// Separate bursts (further apart than the window) each produce their own
// callback, so steady editing still refreshes the UI.
func TestHandleDiagnosticsNotifiesPerBurst(t *testing.T) {
	client := newTestDiagnosticsClient()

	var mu sync.Mutex
	var counts []int
	client.SetDiagnosticsCallback(func(_ string, count int) {
		mu.Lock()
		defer mu.Unlock()
		counts = append(counts, count)
	})

	HandleDiagnostics(client, diagnosticsParams(t, "file:///a.go", 2))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(counts) == 1
	}, 2*time.Second, 10*time.Millisecond)

	HandleDiagnostics(client, diagnosticsParams(t, "file:///b.go", 3))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(counts) == 2
	}, 2*time.Second, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []int{2, 5}, counts)
}

// A closed client must not call back into the application.
func TestStopDiagnosticsNotifyCancelsPending(t *testing.T) {
	client := newTestDiagnosticsClient()

	called := make(chan int, 1)
	client.SetDiagnosticsCallback(func(_ string, count int) { called <- count })

	HandleDiagnostics(client, diagnosticsParams(t, "file:///a.go", 1))
	client.stopDiagnosticsNotify()

	select {
	case count := <-called:
		t.Fatalf("callback fired after stop: count=%d", count)
	case <-time.After(3 * diagNotifyDebounce):
	}
}

// A notification arriving after the client stopped (a server answering
// didClose, or a burst still in flight) must not schedule a callback into the
// application: the stop latches, it does not merely cancel the current timer.
func TestNotifyAfterStopIsIgnored(t *testing.T) {
	client := newTestDiagnosticsClient()

	called := make(chan int, 1)
	client.SetDiagnosticsCallback(func(_ string, count int) { called <- count })

	client.stopDiagnosticsNotify()
	HandleDiagnostics(client, diagnosticsParams(t, "file:///a.go", 1))

	select {
	case count := <-called:
		t.Fatalf("callback fired after stop: count=%d", count)
	case <-time.After(3 * diagNotifyDebounce):
	}
}
