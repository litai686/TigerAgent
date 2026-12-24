package backend

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent"
	"github.com/tigerAgent/tigerAgent/internal/agent/agenttest"
	"github.com/tigerAgent/tigerAgent/internal/db"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/proto"
	"github.com/tigerAgent/tigerAgent/internal/session"
)

// gatedCoordinator wraps a real agent.Coordinator and parks RunAccepted
// before delegating to it. Every method other than RunAccepted is
// inherited from the embedded coordinator, so BeginAccepted (called by
// Backend.SendMessage) and RunAccepted (called by the dispatched run)
// are the production agent.Coordinator implementations under test, not
// stubs. The gate only delays entry into the real RunAccepted so a
// cancel can be made to land in the accepted-but-not-yet-active window
// deterministically: the accept handle is not consumed by
// sessionAgent.Run until the real RunAccepted runs after the gate opens.
type gatedCoordinator struct {
	agent.Coordinator
	entered chan struct{}
	gate    chan struct{}
}

func (c *gatedCoordinator) RunAccepted(ctx context.Context, accept *agent.AcceptedRun, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	close(c.entered)
	<-c.gate
	return c.Coordinator.RunAccepted(ctx, accept, sessionID, prompt, attachments...)
}

func newRealCoordinator(t *testing.T) (*gatedCoordinator, session.Service, message.Service) {
	t.Helper()
	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q, message.WithDB(conn))

	coord, err := agenttest.NewCoordinator(t.Context(), t.TempDir(), sessions, messages)
	require.NoError(t, err)
	t.Cleanup(coord.Close)

	return &gatedCoordinator{
		Coordinator: coord,
		entered:     make(chan struct{}),
		gate:        make(chan struct{}),
	}, sessions, messages
}

func TestSendMessage_AcceptedCancelRace_RealMachinery(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)

	coord, sessions, messages := newRealCoordinator(t)
	sess, err := sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	ws := insertAgentWorkspace(t, b, coord)

	require.NoError(t, b.SendMessage(ws.ID, proto.AgentMessage{SessionID: sess.ID, Prompt: "hi"}))

	select {
	case <-coord.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatched run never entered RunAccepted")
	}

	require.NoError(t, b.CancelSession(ws.ID, sess.ID))

	close(coord.gate)

	waited := make(chan struct{})
	go func() {
		ws.runWG.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("runWG.Wait did not complete after the canceled run returned")
	}

	msgs, err := messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Equal(t, message.User, msgs[0].Role)
	require.Equal(t, message.Assistant, msgs[1].Role)
	require.Equal(t, message.FinishReasonCanceled, msgs[1].FinishReason())
}
