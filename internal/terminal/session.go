package terminal

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Session states exposed over HTTP. There is deliberately no "closed" state:
// closing a terminal removes it from the manager and the API answers 204.
const (
	StateOpen         = "open"
	StateExited       = "exited"
	StateDisconnected = "disconnected"
)

// Info is the serialisable snapshot of a session (GET .../terminals).
type Info struct {
	ID           string
	Name         string
	Kind         Kind
	TargetID     string
	TargetLabel  string
	State        string
	LastExitCode *int
	Cols         int
	Rows         int
	ControllerID string
	ConnectedAt  *time.Time
	CreatedAt    time.Time
	LastActiveAt time.Time
	OutputBytes  int
}

// Output is one incremental read of a session's scrollback.
type Output struct {
	Kind        Kind
	State       string
	ExitCode    *int
	Chunks      []Chunk
	NextAfter   int64
	FirstSeq    int64
	OutputBytes int
	Truncated   bool
}

// Session is one long-lived interactive terminal. It owns a PTY backend (SSH
// to a configured target or a pseudo-terminal on the server host) plus the
// shared output ring buffer, controller lease and lifecycle. All exported
// methods are safe for concurrent use.
type Session struct {
	id          string
	name        string
	workspaceID string
	kind        Kind
	targetID    string
	targetLabel string

	pty    ptyBackend
	out    *outputBuffer
	wr     *pendingWriter
	base   context.Context
	ctx    context.Context
	cancel context.CancelFunc
	now    func() time.Time
	notify func(Event)
	// probe is nil unless TIGERAGENT_TERMINAL_LATENCY is set; see latency.go.
	probe *echoProbe

	mu sync.Mutex
	// closing latches once Close starts so input/attach cannot race a
	// DELETE or the idle reaper into a half-closed session.
	closing      bool
	createdAt    time.Time
	lastActive   time.Time
	controller   string
	controllerAt time.Time
	cols         int
	rows         int
	connectedAt  time.Time
	sshState     string
	sshExit      *int
}

// ptyBackend is the transport half of a session: an SSH channel to a remote
// target or a pseudo-terminal started on the server host. Policy (controller
// lease, output ring, limits, lifecycle) stays in Session.
type ptyBackend interface {
	Write(p []byte) (int, error)
	Resize(cols, rows int) error
	Close(ctx context.Context)
}

// Write buffers a chunk of output, flushing when the stream changes or the
// accumulated data reaches the configured chunk size.
func (w *pendingWriter) Write(stream string, p []byte) {
	if len(p) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stream != "" && w.stream != stream {
		w.flushLocked()
	}
	w.stream = stream
	w.buf = append(w.buf, p...)
	for len(w.buf) >= w.chunkBytes {
		if chunk, ok := w.out.append(w.stream, string(w.buf[:w.chunkBytes])); ok && w.notify != nil {
			w.notify(chunk)
		}
		w.buf = w.buf[w.chunkBytes:]
	}
	if len(w.buf) == 0 {
		w.buf = nil
	}
}

// Flush emits whatever is pending. It is called by the PTY flush loop so
// low-rate output still looks live.
func (w *pendingWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushLocked()
}

func (w *pendingWriter) flushLocked() {
	if len(w.buf) == 0 {
		return
	}
	if chunk, ok := w.out.append(w.stream, string(w.buf)); ok && w.notify != nil {
		w.notify(chunk)
	}
	w.buf = nil
}

// Pending reports how many bytes are waiting for the next flush.
func (w *pendingWriter) Pending() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.buf)
}

// pendingWriter merges consecutive writes of the same stream into bounded
// chunks. chunkBytes is a hard upper bound so a response limit can always
// carry at least one whole chunk.
type pendingWriter struct {
	mu         sync.Mutex
	out        *outputBuffer
	chunkBytes int
	stream     string
	buf        []byte
	notify     func(Chunk)
}

func newPendingWriter(out *outputBuffer, chunkBytes int) *pendingWriter {
	return &pendingWriter{out: out, chunkBytes: chunkBytes}
}

// Close cancels the PTY backend and waits for it to shut down. It never
// blocks forever: the backend bounds its own shutdown.
func (s *Session) Close(ctx context.Context) {
	s.mu.Lock()
	s.closing = true
	cancel := s.cancel
	pty := s.pty
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if pty != nil {
		pty.Close(ctx)
	}
}

// Info returns a snapshot for the list endpoint.
func (s *Session) Info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	var connectedAt *time.Time
	if !s.connectedAt.IsZero() {
		v := s.connectedAt
		connectedAt = &v
	}
	return Info{
		ID:           s.id,
		Name:         s.name,
		Kind:         s.kind,
		TargetID:     s.targetID,
		TargetLabel:  s.targetLabel,
		State:        s.stateLocked(),
		LastExitCode: cloneExitCode(s.sshExit),
		Cols:         s.cols,
		Rows:         s.rows,
		ControllerID: s.controller,
		ConnectedAt:  connectedAt,
		CreatedAt:    s.createdAt,
		LastActiveAt: s.lastActive,
		OutputBytes:  s.out.total(),
	}
}

// Output returns chunks after the given cursor. limitBytes is expected to be
// clamped by the caller (at least MinOutputLimitBytes).
func (s *Session) Output(after int64, limitBytes int) Output {
	s.mu.Lock()
	state := s.stateLocked()
	exitCode := cloneExitCode(s.sshExit)
	s.mu.Unlock()

	chunks, nextAfter, firstSeq, truncated, total := s.out.snapshot(after, limitBytes)
	return Output{
		Kind:        s.kind,
		State:       state,
		ExitCode:    exitCode,
		Chunks:      chunks,
		NextAfter:   nextAfter,
		FirstSeq:    firstSeq,
		OutputBytes: total,
		Truncated:   truncated,
	}
}

// Kind reports the session backend.
func (s *Session) Kind() Kind { return s.kind }

// ID returns the stable session id.
func (s *Session) ID() string { return s.id }

func (s *Session) stateLocked() string {
	if s.sshState == "" {
		return StateOpen
	}
	return s.sshState
}

func (s *Session) ensureControllerLocked(clientID string) error {
	if clientID == "" {
		return ErrInputInvalid
	}
	if s.closing {
		return ErrClosed
	}
	now := s.now()
	if s.controller == "" || s.controller == clientID || now.Sub(s.controllerAt) > ControllerLease {
		s.controller = clientID
		s.controllerAt = now
		s.lastActive = now
		return nil
	}
	return ErrReadOnly
}

// Input writes raw bytes to an interactive session's stdin.
func (s *Session) Input(clientID string, data []byte) error {
	s.mu.Lock()
	if err := s.ensureControllerLocked(clientID); err != nil {
		s.mu.Unlock()
		return err
	}
	pty := s.pty
	probe := s.probe
	s.mu.Unlock()
	if pty == nil {
		return ErrClosed
	}
	if probe != nil {
		probe.markInput(s.now())
	}
	_, err := pty.Write(data)
	return err
}

// Resize applies a PTY window size to an interactive session.
func (s *Session) Resize(clientID string, cols, rows int) error {
	if cols < 1 || cols > 1024 || rows < 1 || rows > 1024 {
		return ErrResizeInvalid
	}
	s.mu.Lock()
	if err := s.ensureControllerLocked(clientID); err != nil {
		s.mu.Unlock()
		return err
	}
	pty := s.pty
	s.mu.Unlock()
	if pty == nil {
		return ErrClosed
	}
	if err := pty.Resize(cols, rows); err != nil {
		return err
	}
	s.mu.Lock()
	s.cols = cols
	s.rows = rows
	s.lastActive = s.now()
	s.mu.Unlock()
	return nil
}

// Attach acquires or renews the controller lease. When another client holds
// it and force is false, the current controller and expiry are returned with
// ErrReadOnly.
func (s *Session) Attach(clientID string, force bool) (string, time.Time, error) {
	if clientID == "" {
		return "", time.Time{}, ErrInputInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return "", time.Time{}, ErrClosed
	}
	now := s.now()
	if s.controller == "" || s.controller == clientID || now.Sub(s.controllerAt) > ControllerLease || force {
		s.controller = clientID
		s.controllerAt = now
		s.lastActive = now
		return clientID, now.Add(ControllerLease), nil
	}
	return s.controller, s.controllerAt.Add(ControllerLease), ErrReadOnly
}

// Release drops the lease when the caller is the controller. Other clients
// are ignored so a stale view cannot steal control.
func (s *Session) Release(clientID string) {
	if clientID == "" {
		return
	}
	s.mu.Lock()
	if s.controller == clientID {
		s.controller = ""
		s.controllerAt = time.Time{}
	}
	s.mu.Unlock()
}

func (s *Session) onPTYState(state string, exitCode *int, message string) {
	s.mu.Lock()
	s.sshState = state
	if exitCode != nil {
		s.sshExit = cloneExitCode(exitCode)
	}
	s.lastActive = s.now()
	s.controller = ""
	s.mu.Unlock()

	slog.Info("terminal pty state", "workspace", s.workspaceID, "terminal", s.id, "state", state, "exit_code", derefInt(exitCode), "message", message)

	text := ""
	switch state {
	case StateExited:
		code := 0
		if exitCode != nil {
			code = *exitCode
		}
		text = fmt.Sprintf("\n[exit %d]\n", code)
		if message != "" {
			text = fmt.Sprintf("\n[exit %d: %s]\n", code, message)
		}
	case StateDisconnected:
		text = "\n[connection lost]\n"
		if message != "" {
			text = "\n[connection lost: " + message + "]\n"
		}
	}
	if text != "" {
		s.wr.Write(StreamSystem, []byte(text))
		s.wr.Flush()
	}
	if s.notify != nil {
		s.notify(Event{
			TerminalID: s.id,
			Kind:       s.kind,
			Event:      EventState,
			State:      state,
			ExitCode:   cloneExitCode(exitCode),
			Message:    message,
		})
	}
}

func (s *Session) notifyChunk(chunk Chunk) {
	if s.notify == nil {
		return
	}
	s.notify(Event{TerminalID: s.id, Kind: s.kind, Event: EventOutput, Chunk: &chunk})
}

func (s *Session) ptyFlushLoop(ctx context.Context) {
	ticker := time.NewTicker(PTYFastFlushInterval)
	defer ticker.Stop()
	lastFlush := time.Now()
	refill := time.Now()
	fastBudget := PTYFastFlushesPerSecond
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if now.Sub(refill) >= time.Second {
				fastBudget = PTYFastFlushesPerSecond
				refill = now
			}
			pending := s.wr.Pending()
			if pending == 0 {
				continue
			}
			// Keystroke echo is tiny: flush it on the fast tick so it does not
			// wait for the 16 ms batch window. Bulk output stays on the 16 ms
			// cadence to keep the workspace SSE event rate bounded.
			if pending <= PTYFastFlushBytes && fastBudget > 0 {
				s.wr.Flush()
				fastBudget--
				lastFlush = now
				continue
			}
			if now.Sub(lastFlush) >= PTYFlushInterval {
				s.wr.Flush()
				lastFlush = now
			}
		}
	}
}

// closeIfIdle reaps a disconnected/exited session after the idle timeout so
// a dead target does not keep its scrollback forever. Open sessions are never
// reaped.
func (s *Session) closeIfIdle(now time.Time, idle time.Duration) bool {
	s.mu.Lock()
	if s.closing || now.Sub(s.lastActive) < idle || (s.sshState != StateDisconnected && s.sshState != StateExited) {
		s.mu.Unlock()
		return false
	}
	s.closing = true
	cancel := s.cancel
	pty := s.pty
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if pty != nil {
		pty.Close(context.Background())
	}
	return true
}

func cloneExitCode(v *int) *int {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func derefInt(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}
