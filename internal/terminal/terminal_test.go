package terminal

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager()
	t.Cleanup(func() {
		m.StopJanitor()
		m.CloseAll(context.Background())
	})
	return m
}

func allText(out Output) string {
	var b strings.Builder
	for _, c := range out.Chunks {
		b.WriteString(c.Data)
	}
	return b.String()
}

// newTestSession opens a server-local PTY session. Tests that only exercise
// bookkeeping still pay one real shell process; that is the cheapest way to
// keep Create on its production path.
func newTestSession(t *testing.T, m *Manager) *Session {
	t.Helper()
	target := Target{ID: "local", Name: "Local", Transport: TransportLocal}
	s, err := m.Create(CreateOptions{
		WorkspaceID:   "ws-1",
		WorkspacePath: t.TempDir(),
		Target:        &target,
	})
	require.NoError(t, err)
	// Stop the shell before t.TempDir() cleanup removes its working
	// directory; on Windows an open cwd blocks RemoveAll.
	t.Cleanup(func() { s.Close(context.Background()) })
	return s
}

func TestOutputBufferEvictsWholeChunks(t *testing.T) {
	buf := newOutputBuffer(64)
	buf.append(StreamStdout, strings.Repeat("a", 40))
	buf.append(StreamStdout, strings.Repeat("b", 40))

	chunks, nextAfter, firstSeq, truncated, total := buf.snapshot(0, MaxOutputLimitBytes)
	require.True(t, truncated)
	require.Len(t, chunks, 1)
	require.Equal(t, StreamStdout, chunks[0].Stream)
	require.Equal(t, int64(2), chunks[0].Seq)
	require.Equal(t, int64(2), firstSeq)
	require.Equal(t, int64(2), nextAfter)
	require.LessOrEqual(t, total, 64)
}

func TestOutputBufferCursor(t *testing.T) {
	buf := newOutputBuffer(ScrollbackBytes)
	buf.append(StreamStdout, "one")
	buf.append(StreamStderr, "two")
	buf.append(StreamSystem, "three")

	chunks, nextAfter, _, truncated, _ := buf.snapshot(1, MaxOutputLimitBytes)
	require.False(t, truncated)
	require.Len(t, chunks, 2)
	require.Equal(t, int64(2), chunks[0].Seq)
	require.Equal(t, int64(3), nextAfter)

	chunks, nextAfter, _, truncated, _ = buf.snapshot(nextAfter, MaxOutputLimitBytes)
	require.False(t, truncated)
	require.Empty(t, chunks)
	require.Equal(t, int64(3), nextAfter)
}

func TestOutputBufferRespectsLimitWithOneChunk(t *testing.T) {
	buf := newOutputBuffer(ScrollbackBytes)
	buf.append(StreamStdout, strings.Repeat("x", 40))
	buf.append(StreamStdout, strings.Repeat("y", 40))

	chunks, nextAfter, _, _, _ := buf.snapshot(0, 50)
	require.Len(t, chunks, 1)
	require.Equal(t, int64(1), nextAfter)
}

func TestPendingWriterMergesStreams(t *testing.T) {
	out := newOutputBuffer(ScrollbackBytes)
	w := newPendingWriter(out, PTYChunkBytes)
	w.Write(StreamStdout, []byte("a"))
	w.Write(StreamStdout, []byte("b"))
	w.Flush()
	w.Write(StreamStderr, []byte("err"))
	w.Flush()

	chunks, _, _, _, _ := out.snapshot(0, MaxOutputLimitBytes)
	require.Len(t, chunks, 2)
	require.Equal(t, "ab", chunks[0].Data)
	require.Equal(t, StreamStderr, chunks[1].Stream)
}

func TestPendingWriterSplitsLargeWrites(t *testing.T) {
	out := newOutputBuffer(ScrollbackBytes)
	w := newPendingWriter(out, PTYChunkBytes)
	w.Write(StreamStdout, []byte(strings.Repeat("x", 3*PTYChunkBytes)))
	w.Flush()

	chunks, _, _, _, _ := out.snapshot(0, MaxOutputLimitBytes)
	require.Len(t, chunks, 3)
	for i, c := range chunks {
		want := PTYChunkBytes
		if i == len(chunks)-1 {
			want = 0
		}
		require.LessOrEqual(t, len(c.Data), PTYChunkBytes)
		require.GreaterOrEqual(t, len(c.Data), want)
	}
}

func TestManagerWorkspaceLimit(t *testing.T) {
	m := newTestManager(t)
	m.limits.MaxSessionsPerWorkspace = 1

	newTestSession(t, m)
	target := Target{ID: "local", Name: "Local", Transport: TransportLocal}
	_, err := m.Create(CreateOptions{
		WorkspaceID:   "ws-1",
		WorkspacePath: t.TempDir(),
		Target:        &target,
	})
	require.ErrorIs(t, err, ErrLimit)
}

func TestManagerReapIdle(t *testing.T) {
	m := newTestManager(t)
	m.limits.IdleTimeout = time.Millisecond
	s := newTestSession(t, m)

	s.mu.Lock()
	s.sshState = StateExited
	s.lastActive = time.Now().Add(-time.Second)
	s.mu.Unlock()

	require.Equal(t, 1, m.ReapIdle())
	_, err := m.Get("ws-1", s.id)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestManagerCloseWorkspace(t *testing.T) {
	m := newTestManager(t)
	for i := 0; i < 2; i++ {
		newTestSession(t, m)
	}
	require.Len(t, m.List("ws-1"), 2)

	m.CloseWorkspace(context.Background(), "ws-1")
	require.Empty(t, m.List("ws-1"))
}

func TestClampOutputLimit(t *testing.T) {
	require.Equal(t, DefaultOutputLimitBytes, ClampOutputLimit(0))
	require.Equal(t, MinOutputLimitBytes, ClampOutputLimit(1))
	require.Equal(t, MaxOutputLimitBytes, ClampOutputLimit(MaxOutputLimitBytes*2))
}
