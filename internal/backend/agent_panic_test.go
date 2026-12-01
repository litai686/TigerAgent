package backend

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

// panicCoordinator panics inside RunAccepted to model a bug in the agent run
// path. SendMessage dispatches the run on its own goroutine, outside net/http's
// recoverHandler, so without an explicit recover the panic would terminate the
// whole server process.
type panicCoordinator struct{ errorCoordinator }

func (c *panicCoordinator) RunAccepted(context.Context, *agent.AcceptedRun, string, string, ...message.Attachment) (*fantasy.AgentResult, error) {
	panic("boom")
}

// TestRunAgent_PanicIsContainedAndReported proves that a panic in the run
// goroutine no longer kills the process: the run drains normally, RunID waiters
// receive an errored terminal event, and the stack lands in the dedicated panic
// file.
func TestRunAgent_PanicIsContainedAndReported(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("TIGERAGENT_CACHE_DIR", cacheDir)

	b, _ := newTestBackend(t)
	ws := insertRunCompleteWorkspace(t, b, context.Background(), &panicCoordinator{})

	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := ws.RunCompletions().Subscribe(subCtx)

	require.NoError(t, b.SendMessage(ws.ID, proto.AgentMessage{SessionID: "S1", RunID: "run-1", Prompt: "hi"}))
	ws.runWG.Wait()

	select {
	case ev := <-ch:
		require.Equal(t, "run-1", ev.Payload.RunID)
		require.Equal(t, "S1", ev.Payload.SessionID)
		require.Contains(t, ev.Payload.Error, "agent run panicked")
	case <-time.After(2 * time.Second):
		t.Fatal("panic in the run goroutine left RunID waiters without a terminal event")
	}

	data, err := os.ReadFile(filepath.Join(cacheDir, "tigerAgent.jsonl"))
	require.NoError(t, err, "panic stack must be dumped to the dedicated panic file")
	require.Contains(t, string(data), `"evt":"proc.panic"`)
	require.Contains(t, string(data), `"sensitive":true`)
	require.Contains(t, string(data), "goroutine")
}
