package terminal

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Package-level limits. They are constants (not config) for the first
// release; docs/terminal-management-plan.md §4.9 records the values so the
// desktop can render them without guessing.
const (
	// ScrollbackBytes caps one session's retained output.
	ScrollbackBytes = 1 << 20
	// IdleTimeout is how long a disconnected session is kept before being
	// reaped.
	IdleTimeout = 30 * time.Minute
	// MaxSessionsPerWorkspace and MaxSessionsTotal are the creation quotas.
	MaxSessionsPerWorkspace = 8
	MaxSessionsTotal        = 32
	// CloseGrace is how long DELETE waits for the PTY backend to stop.
	CloseGrace = 5 * time.Second
	// Output response limits for GET .../output.
	MinOutputLimitBytes     = 16 * 1024
	DefaultOutputLimitBytes = 256 * 1024
	MaxOutputLimitBytes     = 1 << 20
	// PTYChunkBytes and PTYFlushInterval bound PTY output latency and event
	// size. Interactive echo needs to arrive immediately.
	PTYChunkBytes    = 4 * 1024
	PTYFlushInterval = 16 * time.Millisecond
	// PTYFastFlushInterval/PTYFastFlushBytes make keystroke echo fast without
	// inflating the event rate for bulk output: a small pending buffer is
	// flushed on the fast tick (budgeted per second), while larger buffers
	// keep the 4 KiB / 16 ms batching above.
	PTYFastFlushInterval    = 2 * time.Millisecond
	PTYFastFlushBytes       = 128
	PTYFastFlushesPerSecond = 120
	// InputQueueBytes bounds the per-session SSH stdin backlog.
	InputQueueBytes = 64 * 1024
	// DefaultCols and DefaultRows are used when a create request omits size.
	DefaultCols = 80
	DefaultRows = 24
	// ControllerLease is how long the last input/resize/attach keeps a client
	// in control of an SSH session.
	ControllerLease = 5 * time.Minute
	// JanitorInterval is how often idle sessions are reaped.
	JanitorInterval = time.Minute
)

// Limits mirrors the limits object returned by GET .../terminals.
type Limits struct {
	MaxSessionsPerWorkspace int
	MaxSessionsTotal        int
	ScrollbackBytes         int
	IdleTimeout             time.Duration
}

// DefaultLimits returns the package defaults.
func DefaultLimits() Limits {
	return Limits{
		MaxSessionsPerWorkspace: MaxSessionsPerWorkspace,
		MaxSessionsTotal:        MaxSessionsTotal,
		ScrollbackBytes:         ScrollbackBytes,
		IdleTimeout:             IdleTimeout,
	}
}

// CreateOptions describes one new terminal session. Target must already be
// resolved and validated by the caller (this package must not import backend).
type CreateOptions struct {
	WorkspaceID   string
	WorkspacePath string
	Name          string
	Env           []string

	// Target is required and must already be resolved/validated.
	Target *Target
	// Cols/Rows configure the initial PTY size.
	Cols int
	Rows int
	// ControllerID makes the creator the initial controller.
	ControllerID string
	// Notify receives output/state events for the session.
	Notify func(Event)
}

// Manager owns every terminal session in the process, grouped by workspace.
//
// A process-global singleton (GetManager) mirrors
// shell.GetBackgroundShellManager: sessions outlive individual HTTP requests
// and are shared by every client connected to the same workspace.
type Manager struct {
	mu          sync.Mutex
	byWorkspace map[string]map[string]*Session
	total       int
	seq         uint64

	// reserving counts SSH dials in flight so quota checks stay correct
	// without holding the manager lock across network I/O.
	reserving            int
	reservingByWorkspace map[string]int

	limits  Limits
	baseCtx context.Context
	cancel  context.CancelFunc
	now     func() time.Time

	janitorOnce sync.Once
	stopJanitor chan struct{}
}

// NewManager builds a manager that does not start the janitor. Tests use it
// directly; production goes through GetManager.
func NewManager() *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		byWorkspace:          map[string]map[string]*Session{},
		reservingByWorkspace: map[string]int{},
		limits:               DefaultLimits(),
		baseCtx:              ctx,
		cancel:               cancel,
		now:                  time.Now,
		stopJanitor:          make(chan struct{}),
	}
}

var (
	managerOnce sync.Once
	manager     *Manager
)

// GetManager returns the process-wide manager, starting its janitor on first
// use.
func GetManager() *Manager {
	managerOnce.Do(func() {
		manager = NewManager()
		manager.startJanitor()
	})
	return manager
}

// Limits returns the configured quotas.
func (m *Manager) Limits() Limits {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.limits
}

// Create registers a new interactive session. The target is dialed outside
// the manager lock after reserving a quota slot.
func (m *Manager) Create(opts CreateOptions) (*Session, error) {
	return m.createPTY(opts)
}

func (m *Manager) createPTY(opts CreateOptions) (*Session, error) {
	if opts.Target == nil {
		return nil, ErrTargetInvalid
	}
	cols, rows := opts.Cols, opts.Rows
	if cols <= 0 {
		cols = DefaultCols
	}
	if rows <= 0 {
		rows = DefaultRows
	}

	m.mu.Lock()
	if m.total+m.reserving >= m.limits.MaxSessionsTotal {
		m.mu.Unlock()
		return nil, ErrLimit
	}
	if len(m.byWorkspace[opts.WorkspaceID])+m.reservingByWorkspace[opts.WorkspaceID] >= m.limits.MaxSessionsPerWorkspace {
		m.mu.Unlock()
		return nil, ErrLimit
	}
	m.reserving++
	m.reservingByWorkspace[opts.WorkspaceID]++
	id, name := m.nextIdentityLocked(opts.Name)
	now := m.now()
	m.mu.Unlock()

	release := func() {
		m.mu.Lock()
		m.reserving--
		m.reservingByWorkspace[opts.WorkspaceID]--
		m.mu.Unlock()
	}

	out := newOutputBuffer(m.limits.ScrollbackBytes)
	s := &Session{
		id:          id,
		name:        name,
		workspaceID: opts.WorkspaceID,
		kind:        KindPTY,
		targetID:    opts.Target.ID,
		targetLabel: opts.Target.Label(),
		out:         out,
		wr:          newPendingWriter(out, PTYChunkBytes),
		base:        m.baseCtx,
		now:         m.now,
		notify:      opts.Notify,
		createdAt:   now,
		lastActive:  now,
		connectedAt: now,
		cols:        cols,
		rows:        rows,
		sshState:    StateOpen,
	}
	s.wr.notify = func(chunk Chunk) {
		if s.probe != nil {
			s.probe.markEvent(time.Now())
		}
		s.notifyChunk(chunk)
	}
	s.ctx, s.cancel = context.WithCancel(m.baseCtx)
	if latencyProbeEnabled() {
		s.probe = newEchoProbe(opts.WorkspaceID, id, now)
	}
	if opts.ControllerID != "" {
		s.controller = opts.ControllerID
		s.controllerAt = now
	}

	onOutput := func(stream string, p []byte) {
		if s.probe != nil {
			s.probe.markOutput(time.Now())
		}
		s.wr.Write(stream, p)
	}
	var (
		backend ptyBackend
		err     error
	)
	if opts.Target.IsLocal() {
		env := opts.Env
		if env == nil {
			env = os.Environ()
		}
		spec := defaultLocalPTYSpec(localPTYDir(opts.WorkspacePath), env)
		backend, err = newLocalPTYSession(s.ctx, spec, cols, rows, onOutput, s.onPTYState)
	} else {
		backend, err = newSSHSession(s.ctx, *opts.Target, cols, rows, onOutput, s.onPTYState)
	}
	if err != nil {
		s.cancel()
		release()
		return nil, err
	}
	s.pty = backend
	go s.ptyFlushLoop(s.ctx)

	m.mu.Lock()
	m.reserving--
	m.reservingByWorkspace[opts.WorkspaceID]--
	if m.total >= m.limits.MaxSessionsTotal || len(m.byWorkspace[opts.WorkspaceID]) >= m.limits.MaxSessionsPerWorkspace {
		m.mu.Unlock()
		s.cancel()
		backend.Close(context.Background())
		return nil, ErrLimit
	}
	sessions := m.byWorkspace[opts.WorkspaceID]
	if sessions == nil {
		sessions = map[string]*Session{}
		m.byWorkspace[opts.WorkspaceID] = sessions
	}
	sessions[s.id] = s
	m.total++
	m.mu.Unlock()
	return s, nil
}

// nextIdentityLocked allocates the next session id/name. Callers must hold
// m.mu.
func (m *Manager) nextIdentityLocked(requested string) (string, string) {
	m.seq++
	seq := m.seq
	name := strings.TrimSpace(requested)
	if name == "" {
		name = fmt.Sprintf("Terminal %d", seq)
	}
	return fmt.Sprintf("t-%d", seq), name
}

// Get returns one session or ErrNotFound.
func (m *Manager) Get(workspaceID, id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sessions := m.byWorkspace[workspaceID]; sessions != nil {
		if s := sessions[id]; s != nil {
			return s, nil
		}
	}
	return nil, ErrNotFound
}

// List returns the workspace's sessions ordered by creation time.
func (m *Manager) List(workspaceID string) []*Session {
	m.mu.Lock()
	sessions := make([]*Session, 0, len(m.byWorkspace[workspaceID]))
	for _, s := range m.byWorkspace[workspaceID] {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].createdAt.Equal(sessions[j].createdAt) {
			return sessions[i].id < sessions[j].id
		}
		return sessions[i].createdAt.Before(sessions[j].createdAt)
	})
	return sessions
}

// Delete closes and removes one session. Missing ids return ErrNotFound;
// the HTTP layer keeps DELETE idempotent by mapping that to 204.
func (m *Manager) Delete(ctx context.Context, workspaceID, id string) error {
	s, err := m.Get(workspaceID, id)
	if err != nil {
		return err
	}
	s.Close(ctx)
	m.remove(workspaceID, id)
	return nil
}

// CloseWorkspace closes every session of a workspace. It is called from the
// workspace teardown path so a dead workspace cannot leak shells.
func (m *Manager) CloseWorkspace(ctx context.Context, workspaceID string) {
	m.mu.Lock()
	sessions := m.byWorkspace[workspaceID]
	delete(m.byWorkspace, workspaceID)
	m.total -= len(sessions)
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Add(1)
		go func(s *Session) {
			defer wg.Done()
			s.Close(ctx)
		}(s)
	}
	wg.Wait()
}

// CloseAll interrupts and closes every session. It is used on server
// shutdown, next to shell.GetBackgroundShellManager().KillAll.
func (m *Manager) CloseAll(ctx context.Context) {
	m.cancel()

	m.mu.Lock()
	var sessions []*Session
	for _, byID := range m.byWorkspace {
		for _, s := range byID {
			sessions = append(sessions, s)
		}
	}
	m.byWorkspace = map[string]map[string]*Session{}
	m.total = 0
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Add(1)
		go func(s *Session) {
			defer wg.Done()
			s.Close(ctx)
		}(s)
	}
	wg.Wait()
}

// ReapIdle closes sessions whose last command activity is older than the idle
// timeout. Running sessions are never reaped.
func (m *Manager) ReapIdle() int {
	type entry struct {
		workspaceID string
		session     *Session
	}
	now := m.now()
	limits := m.Limits()

	m.mu.Lock()
	entries := make([]entry, 0, m.total)
	for wsID, byID := range m.byWorkspace {
		for _, s := range byID {
			entries = append(entries, entry{workspaceID: wsID, session: s})
		}
	}
	m.mu.Unlock()

	reaped := 0
	for _, e := range entries {
		if e.session.closeIfIdle(now, limits.IdleTimeout) {
			m.remove(e.workspaceID, e.session.id)
			reaped++
		}
	}
	return reaped
}

func (m *Manager) remove(workspaceID, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sessions := m.byWorkspace[workspaceID]
	if sessions == nil {
		return
	}
	if _, ok := sessions[id]; !ok {
		return
	}
	delete(sessions, id)
	m.total--
	if len(sessions) == 0 {
		delete(m.byWorkspace, workspaceID)
	}
}

func (m *Manager) startJanitor() {
	m.janitorOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(JanitorInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					m.ReapIdle()
				case <-m.stopJanitor:
					return
				}
			}
		}()
	})
}

// StopJanitor stops the janitor goroutine (tests only; production keeps it
// running for the process lifetime).
func (m *Manager) StopJanitor() {
	select {
	case <-m.stopJanitor:
	default:
		close(m.stopJanitor)
	}
}

// ClampOutputLimit bounds limit_bytes from the request.
func ClampOutputLimit(n int) int {
	if n <= 0 {
		return DefaultOutputLimitBytes
	}
	if n < MinOutputLimitBytes {
		return MinOutputLimitBytes
	}
	if n > MaxOutputLimitBytes {
		return MaxOutputLimitBytes
	}
	return n
}
