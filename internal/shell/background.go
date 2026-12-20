package shell

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/csync"
)

const (
	// MaxBackgroundJobs is the maximum number of concurrently running background
	// jobs allowed. Only jobs that are still executing count against this limit:
	// completed jobs move to a separate finished store and stay readable through
	// job_output without blocking new work. Counting finished jobs here used to
	// turn the limit into "jobs created in the last 8 hours", which starved every
	// session once parallel sessions had accumulated 50 background shells.
	MaxBackgroundJobs = 50
	// CompletedJobRetentionMinutes is how long to keep completed jobs before
	// auto-cleanup (8 hours)
	CompletedJobRetentionMinutes = 8 * 60
	// MaxFinishedJobs bounds how many completed jobs are retained for job_output
	// lookups. Finished jobs no longer consume MaxBackgroundJobs slots, so this
	// cap only exists to bound output memory.
	MaxFinishedJobs = 128
	// MaxBackgroundOutputBytes caps how much stdout/stderr is retained per job.
	// Only the tail is kept; long-running servers would otherwise grow their
	// buffers without bound.
	MaxBackgroundOutputBytes = 1 << 20
	// bgShellKillTimeout is the maximum time to wait for a background shell
	// to exit after its context is cancelled. If the shell doesn't exit
	// within this period, Kill returns anyway — the shell is already removed
	// from the manager and its context is cancelled, so it cannot be tracked
	// or waited on further. This prevents indefinite hangs when a child
	// process holds pipe handles open after the parent is killed (common on
	// Windows).
	bgShellKillTimeout = 10 * time.Second
)

const truncatedOutputNotice = "[earlier output truncated; showing the tail]\n"

// syncBufferInitialCapacity is the first allocation of a background job's
// output buffer. Buffers grow on demand up to their limit so a one-line
// command does not reserve the full MaxBackgroundOutputBytes per stream.
const syncBufferInitialCapacity = 64 << 10

// syncBuffer is a thread-safe, growable ring buffer that keeps at most
// `limit` bytes. Once the limit is exceeded the oldest bytes are dropped and a
// truncated flag is set so readers know the output is incomplete. A ring
// avoids the O(n²) copying a bytes.Buffer would need to discard a prefix on
// every write from a chatty long-running process, while lazy growth keeps
// small commands cheap.
type syncBuffer struct {
	mu        sync.RWMutex
	buf       []byte
	head      int
	size      int
	limit     int
	truncated bool
}

func newSyncBuffer(limit int) *syncBuffer {
	return &syncBuffer{limit: limit}
}

func (sb *syncBuffer) Write(p []byte) (n int, err error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()

	n = len(p)
	if sb.limit <= 0 {
		sb.buf = append(sb.buf, p...)
		return n, nil
	}
	if n == 0 {
		return 0, nil
	}

	if len(p) >= sb.limit {
		start := len(p) - sb.limit
		for start < len(p) && p[start]&0xC0 == 0x80 {
			start++
		}
		p = p[start:]
		sb.ensureCapacityLocked(sb.limit)
		sb.head = 0
		sb.size = copy(sb.buf, p)
		sb.truncated = true
		return n, nil
	}

	if overflow := sb.size + len(p) - sb.limit; overflow > 0 {
		sb.dropOldestLocked(overflow)
	}
	sb.ensureCapacityLocked(sb.size + len(p))

	tail := (sb.head + sb.size) % len(sb.buf)
	copied := copy(sb.buf[tail:], p)
	copy(sb.buf, p[copied:])
	sb.size += len(p)
	return n, nil
}

// ensureCapacityLocked grows the ring to at least `need` bytes, doubling from
// syncBufferInitialCapacity up to limit. Existing content is re-packed at the
// start of the new slice.
func (sb *syncBuffer) ensureCapacityLocked(need int) {
	if need <= len(sb.buf) {
		return
	}
	capacity := len(sb.buf)
	if capacity == 0 {
		capacity = min(sb.limit, syncBufferInitialCapacity)
	}
	for capacity < need {
		capacity = min(sb.limit, capacity*2)
	}
	buf := make([]byte, capacity)
	sb.copyOutLocked(buf)
	sb.buf = buf
	sb.head = 0
}

// dropOldestLocked discards the first `drop` bytes, advancing past UTF-8
// continuation bytes so the retained tail starts on a rune boundary.
func (sb *syncBuffer) dropOldestLocked(drop int) {
	if drop <= 0 {
		return
	}
	if drop >= sb.size {
		sb.head = 0
		sb.size = 0
		sb.truncated = true
		return
	}
	head := (sb.head + drop) % len(sb.buf)
	remaining := sb.size - drop
	for remaining > 0 && sb.buf[head]&0xC0 == 0x80 {
		head = (head + 1) % len(sb.buf)
		remaining--
	}
	sb.head = head
	sb.size = remaining
	sb.truncated = true
}

func (sb *syncBuffer) WriteString(s string) (n int, err error) {
	return sb.Write([]byte(s))
}

// copyOutLocked writes the logical buffer content into dst in order and
// returns the number of bytes copied.
func (sb *syncBuffer) copyOutLocked(dst []byte) int {
	if sb.size == 0 {
		return 0
	}
	capacity := len(sb.buf)
	end := sb.head + sb.size
	if end <= capacity {
		return copy(dst, sb.buf[sb.head:end])
	}
	n := copy(dst, sb.buf[sb.head:])
	return n + copy(dst[n:], sb.buf[:end-capacity])
}

func (sb *syncBuffer) String() string {
	sb.mu.RLock()
	defer sb.mu.RUnlock()

	if sb.limit <= 0 {
		return string(sb.buf)
	}
	out := make([]byte, sb.size)
	sb.copyOutLocked(out)
	if sb.truncated {
		return truncatedOutputNotice + string(out)
	}
	return string(out)
}

// Len reports the buffered byte count without copying the content.
func (sb *syncBuffer) Len() int {
	sb.mu.RLock()
	defer sb.mu.RUnlock()
	if sb.limit <= 0 {
		return len(sb.buf)
	}
	return sb.size
}

// Tail returns at most the last limit bytes of the buffer and reports whether
// earlier bytes were dropped. A cut that lands mid-rune replaces the invalid
// bytes instead of trimming the whole tail, so GBK/binary output still returns
// something readable.
func (sb *syncBuffer) Tail(limit int) (string, bool) {
	sb.mu.RLock()
	defer sb.mu.RUnlock()
	if sb.limit <= 0 {
		if limit <= 0 || len(sb.buf) <= limit {
			return strings.ToValidUTF8(string(sb.buf), "\uFFFD"), false
		}
		return strings.ToValidUTF8(string(sb.buf[len(sb.buf)-limit:]), "\uFFFD"), true
	}
	n := sb.size
	if n == 0 {
		return "", false
	}
	truncated := false
	if limit > 0 && n > limit {
		n = limit
		truncated = true
	}
	buf := make([]byte, n)
	pos := (sb.head + (sb.size - n)) % len(sb.buf)
	first := copy(buf, sb.buf[pos:])
	if first < n {
		copy(buf[first:], sb.buf[:n-first])
	}
	return strings.ToValidUTF8(string(buf), "\uFFFD"), truncated
}

// BackgroundShell represents a shell running in the background.
type BackgroundShell struct {
	ID string
	// OwnerID is the workspace ownership token used to scope tool lookups and
	// workspace shutdown cleanup. Empty is the legacy/standalone scope.
	OwnerID     string
	SessionID   string
	Command     string
	Description string
	Shell       *Shell
	WorkingDir  string
	StartedAt   time.Time // when the process was launched
	ctx         context.Context
	cancel      context.CancelFunc
	stdout      *syncBuffer
	stderr      *syncBuffer
	done        chan struct{}
	exitErr     error
	completedAt atomic.Int64 // Unix milliseconds when job completed (0 if still running)
}

// RunningFor reports how long the shell has been running. Finished shells
// report their total runtime, frozen at the completion time. Sub-second
// runtimes are never reported as negative: completion is recorded in Unix
// milliseconds and the difference is clamped at zero.
func (bs *BackgroundShell) RunningFor() time.Duration {
	if bs.StartedAt.IsZero() {
		return 0
	}
	end := time.Now()
	if ts := bs.completedAt.Load(); ts != 0 {
		end = time.UnixMilli(ts)
	}
	if d := end.Sub(bs.StartedAt); d > 0 {
		return d
	}
	return 0
}

// BackgroundShellManager manages background shell instances. Running and
// finished jobs are kept in separate maps: running jobs are bounded by
// MaxBackgroundJobs, while finished jobs stay readable for job_output lookups
// and are bounded by time (CompletedJobRetentionMinutes) and count
// (MaxFinishedJobs).
type BackgroundShellManager struct {
	running  *csync.Map[string, *BackgroundShell]
	finished *csync.Map[string, *BackgroundShell]

	// mu serialises running→finished transitions with lookups so a job that
	// just completed is never invisible to Get/Kill, and makes the
	// MaxBackgroundJobs check-and-insert atomic across parallel tool calls.
	mu sync.RWMutex
}

var (
	backgroundManager     *BackgroundShellManager
	backgroundManagerOnce sync.Once
	idCounter             atomic.Uint64
)

// newBackgroundShellManager creates a fresh BackgroundShellManager for tests
// and the process-wide singleton.
func newBackgroundShellManager() *BackgroundShellManager {
	return &BackgroundShellManager{
		running:  csync.NewMap[string, *BackgroundShell](),
		finished: csync.NewMap[string, *BackgroundShell](),
	}
}

// ownerContextKey carries the workspace ownership token through agent run
// contexts. Tools resolve it to scope background job lookups and kills to
// their workspace while quotas, LRU eviction and cleanup stay process-wide in
// the singleton manager.
type ownerContextKey struct{}

// WithOwner returns a copy of ctx carrying ownerID. An empty owner leaves ctx
// untouched so callers without workspace wiring keep the default scope and do
// not erase an outer owner.
func WithOwner(ctx context.Context, ownerID string) context.Context {
	if ownerID == "" {
		return ctx
	}
	return context.WithValue(ctx, ownerContextKey{}, ownerID)
}

// OwnerFromContext returns the workspace ownership token attached to ctx, or
// "" when none is attached (standalone tools, tests, legacy callers).
func OwnerFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if ownerID, ok := ctx.Value(ownerContextKey{}).(string); ok {
		return ownerID
	}
	return ""
}

// GetBackgroundShellManager returns the process-wide singleton background
// shell manager. Workspace isolation is enforced per job via OwnerID rather
// than separate manager instances, so MaxBackgroundJobs, MaxFinishedJobs and
// finished-history eviction keep bounding the whole server process.
func GetBackgroundShellManager() *BackgroundShellManager {
	backgroundManagerOnce.Do(func() {
		backgroundManager = newBackgroundShellManager()
	})
	return backgroundManager
}

// Start creates and starts a new background shell owned by the legacy
// ownerless scope. Workspace-aware callers should use StartForOwner.
func (m *BackgroundShellManager) Start(ctx context.Context, sessionID, workingDir string, blockFuncs []BlockFunc, command string, description string) (*BackgroundShell, error) {
	return m.StartForOwner(ctx, "", sessionID, workingDir, blockFuncs, command, description)
}

// StartForOwner creates and starts a new background shell with the given
// ownerID. sessionID records session ownership so session deletion can
// terminate its jobs; ownerID scopes tool lookups and App.Shutdown cleanup.
// The running-job limit is shared across every owner in this manager.
func (m *BackgroundShellManager) StartForOwner(ctx context.Context, ownerID, sessionID, workingDir string, blockFuncs []BlockFunc, command string, description string) (*BackgroundShell, error) {
	// Check the running-job limit. Finished jobs are readable through Get but
	// do not occupy a slot.
	m.mu.Lock()
	if m.running.Len() >= MaxBackgroundJobs {
		m.mu.Unlock()
		return nil, m.jobLimitError(sessionID)
	}

	id := fmt.Sprintf("%03X", idCounter.Add(1))

	shell := NewShell(&Options{
		WorkingDir: workingDir,
		BlockFuncs: blockFuncs,
	})

	shellCtx, cancel := context.WithCancel(ctx)

	bgShell := &BackgroundShell{
		ID:          id,
		OwnerID:     ownerID,
		SessionID:   sessionID,
		Command:     command,
		Description: description,
		WorkingDir:  workingDir,
		StartedAt:   time.Now(),
		Shell:       shell,
		ctx:         shellCtx,
		cancel:      cancel,
		stdout:      newSyncBuffer(MaxBackgroundOutputBytes),
		stderr:      newSyncBuffer(MaxBackgroundOutputBytes),
		done:        make(chan struct{}),
	}

	m.running.Set(id, bgShell)
	m.mu.Unlock()

	go func() {
		defer close(bgShell.done)

		err := shell.ExecStream(shellCtx, command, bgShell.stdout, bgShell.stderr)

		bgShell.exitErr = err
		bgShell.completedAt.Store(time.Now().UnixMilli())
		// Move the job out of the running set so its slot frees immediately.
		// A job killed while it was still running was already taken and is not
		// retained here.
		m.moveToFinished(bgShell)
	}()

	return bgShell, nil
}

// moveToFinished transfers a completed job from the running set to the
// finished history. It returns without retaining anything when another
// goroutine (Kill/Remove) already took the job.
func (m *BackgroundShellManager) moveToFinished(bs *BackgroundShell) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.running.Take(bs.ID); !ok {
		return
	}
	m.finished.Set(bs.ID, bs)
	m.evictFinishedOverflowLocked()
}

// jobLimitError explains which of the caller's jobs can be killed to free a
// slot. It deliberately lists only the caller's session so one session cannot
// learn about (or interfere with) another session's jobs.
func (m *BackgroundShellManager) jobLimitError(sessionID string) error {
	ids := m.runningIDsBySession(sessionID)
	if len(ids) > 0 {
		return fmt.Errorf("maximum number of background jobs (%d) reached (running in this session: %s). Use job_kill to terminate one, or wait for a job to complete", MaxBackgroundJobs, strings.Join(ids, ", "))
	}
	return fmt.Errorf("maximum number of background jobs (%d) reached (no running jobs belong to this session). Wait for other sessions' jobs to complete before retrying", MaxBackgroundJobs)
}

func (m *BackgroundShellManager) runningIDsBySession(sessionID string) []string {
	if sessionID == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var ids []string
	for bs := range m.running.Seq() {
		if bs.SessionID == sessionID {
			ids = append(ids, bs.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// Get retrieves a background shell by ID regardless of owner, whether it is
// still running or has already finished. Tools must use GetOwned.
func (m *BackgroundShellManager) Get(id string) (*BackgroundShell, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lookupLocked(id)
}

// GetOwned retrieves a background shell by ID only when it belongs to
// ownerID. Empty ownerID addresses the legacy ownerless scope.
func (m *BackgroundShellManager) GetOwned(id, ownerID string) (*BackgroundShell, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	bs, ok := m.lookupLocked(id)
	if !ok || bs.OwnerID != ownerID {
		return nil, false
	}
	return bs, true
}

func (m *BackgroundShellManager) lookupLocked(id string) (*BackgroundShell, bool) {
	if bs, ok := m.running.Get(id); ok {
		return bs, true
	}
	return m.finished.Get(id)
}

// Remove removes a background shell from the manager without terminating it.
// This is useful when a shell has already completed and you just want to clean
// up tracking.
func (m *BackgroundShellManager) Remove(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.running.Take(id); ok {
		return nil
	}
	if _, ok := m.finished.Take(id); ok {
		return nil
	}
	return fmt.Errorf("background shell not found: %s", id)
}

// Kill terminates a background shell by ID regardless of owner. Tools must
// use KillOwned. It cancels the shell's context and waits up to
// bgShellKillTimeout for the shell to exit. If the shell does not exit within
// that period (e.g. a child process holds pipe handles open), Kill returns
// without blocking further — the shell is already removed from the manager and
// its context is cancelled, so it cannot be tracked or waited on further.
func (m *BackgroundShellManager) Kill(id string) error {
	return m.killScoped(id, "", false)
}

// KillOwned terminates a background shell only when it belongs to ownerID. A
// job owned by another workspace is reported as not found so its existence is
// not leaked across workspaces.
func (m *BackgroundShellManager) KillOwned(id, ownerID string) error {
	return m.killScoped(id, ownerID, true)
}

func (m *BackgroundShellManager) killScoped(id, ownerID string, requireOwner bool) error {
	m.mu.Lock()
	if shell, ok := m.running.Get(id); ok {
		if requireOwner && shell.OwnerID != ownerID {
			m.mu.Unlock()
			return fmt.Errorf("background shell not found: %s", id)
		}
		m.running.Take(id)
		m.mu.Unlock()
		shell.cancel()
		select {
		case <-shell.done:
		case <-time.After(bgShellKillTimeout):
			// The shell didn't exit within the timeout. It's already removed
			// from the manager and its context is cancelled, so we return
			// without blocking indefinitely.
		}
		return nil
	}
	if shell, ok := m.finished.Get(id); ok {
		if requireOwner && shell.OwnerID != ownerID {
			m.mu.Unlock()
			return fmt.Errorf("background shell not found: %s", id)
		}
		// A finished job has no process left to wait for; just drop its history.
		m.finished.Take(id)
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	return fmt.Errorf("background shell not found: %s", id)
}

// KillSession terminates and forgets every job owned by the given session.
// Used when a session is deleted so its servers/watchers do not outlive it.
func (m *BackgroundShellManager) KillSession(ctx context.Context, sessionID string) int {
	if sessionID == "" {
		return 0
	}
	return m.killMatching(ctx, func(bs *BackgroundShell) bool {
		return bs.SessionID == sessionID
	})
}

// KillSessionOwned terminates and forgets every job owned by both ownerID and
// sessionID. Workspace-aware session deletion uses it to keep another
// workspace's jobs out of reach even if session IDs ever collide.
func (m *BackgroundShellManager) KillSessionOwned(ctx context.Context, ownerID, sessionID string) int {
	if sessionID == "" {
		return 0
	}
	return m.killMatching(ctx, func(bs *BackgroundShell) bool {
		return bs.OwnerID == ownerID && bs.SessionID == sessionID
	})
}

// KillOwner terminates and forgets every job owned by the given workspace
// owner. App.Shutdown calls it instead of KillAll so a workspace teardown
// never touches other workspaces' running or finished jobs.
func (m *BackgroundShellManager) KillOwner(ctx context.Context, ownerID string) int {
	return m.killMatching(ctx, func(bs *BackgroundShell) bool {
		return bs.OwnerID == ownerID
	})
}

// killMatching terminates every running job matching match and drops matching
// finished history entries, waiting for cancelled shells to exit (bounded by
// bgShellKillTimeout and ctx). The finished sweep is repeated after waiting so
// a job that raced to completion cannot leave a stale history entry behind.
func (m *BackgroundShellManager) killMatching(ctx context.Context, match func(*BackgroundShell) bool) int {
	m.mu.Lock()
	var running []*BackgroundShell
	for bs := range m.running.Seq() {
		if !match(bs) {
			continue
		}
		if _, ok := m.running.Take(bs.ID); ok {
			running = append(running, bs)
		}
	}

	removed := len(running)
	for bs := range m.finished.Seq() {
		if !match(bs) {
			continue
		}
		if _, ok := m.finished.Take(bs.ID); ok {
			removed++
		}
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, bs := range running {
		wg.Go(func() {
			bs.cancel()
			select {
			case <-bs.done:
			case <-time.After(bgShellKillTimeout):
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()

	m.mu.Lock()
	for bs := range m.finished.Seq() {
		if !match(bs) {
			continue
		}
		if _, ok := m.finished.Take(bs.ID); ok {
			removed++
		}
	}
	m.mu.Unlock()

	return removed
}

// BackgroundShellInfo contains information about a background shell.
type BackgroundShellInfo struct {
	ID          string
	Command     string
	Description string
}

// RunningCount reports how many jobs are currently executing. Finished jobs are
// not included: they remain readable but do not consume a concurrency slot.
func (m *BackgroundShellManager) RunningCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.running.Len()
}

// List returns all background shell IDs, running and finished.
func (m *BackgroundShellManager) List() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, m.running.Len()+m.finished.Len())
	for id := range m.running.Seq2() {
		ids = append(ids, id)
	}
	for id := range m.finished.Seq2() {
		ids = append(ids, id)
	}
	return ids
}

// Cleanup removes finished jobs whose retention period expired and evicts the
// oldest finished jobs beyond MaxFinishedJobs. Running jobs are never touched.
func (m *BackgroundShellManager) Cleanup() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UnixMilli()
	retentionMillis := int64(CompletedJobRetentionMinutes) * 60 * 1000

	var toRemove []string
	for shell := range m.finished.Seq() {
		completedAt := shell.completedAt.Load()
		if completedAt > 0 && now-completedAt > retentionMillis {
			toRemove = append(toRemove, shell.ID)
		}
	}

	removed := 0
	for _, id := range toRemove {
		if _, ok := m.finished.Take(id); ok {
			removed++
		}
	}

	return removed + m.evictFinishedOverflowLocked()
}

// evictFinishedOverflowLocked drops the oldest finished jobs until at most
// MaxFinishedJobs remain. The caller must hold m.mu.
func (m *BackgroundShellManager) evictFinishedOverflowLocked() int {
	evicted := 0
	for m.finished.Len() > MaxFinishedJobs {
		var oldest *BackgroundShell
		for shell := range m.finished.Seq() {
			if oldest == nil || shell.completedAt.Load() < oldest.completedAt.Load() {
				oldest = shell
			}
		}
		if oldest == nil {
			break
		}
		if _, ok := m.finished.Take(oldest.ID); ok {
			evicted++
		}
	}
	return evicted
}

// KillAll terminates every running background shell in this manager and
// clears its finished history. The provided context bounds how long the
// function waits for each shell to exit. Workspace shutdowns use KillOwner so
// other workspaces hosted in the same manager are not affected; KillAll is
// reserved for process-wide shutdown and tests.
func (m *BackgroundShellManager) KillAll(ctx context.Context) {
	m.mu.Lock()
	running := slices.Collect(m.running.Seq())
	m.running.Reset(map[string]*BackgroundShell{})
	m.finished.Reset(map[string]*BackgroundShell{})
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, shell := range running {
		wg.Go(func() {
			shell.cancel()
			select {
			case <-shell.done:
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
}

// GetOutput returns the current output of a background shell.
func (bs *BackgroundShell) GetOutput() (stdout string, stderr string, done bool, err error) {
	select {
	case <-bs.done:
		return bs.stdout.String(), bs.stderr.String(), true, bs.exitErr
	default:
		return bs.stdout.String(), bs.stderr.String(), false, nil
	}
}

// OutputStats reports the current stdout/stderr sizes, completion state and job
// error without copying the buffered output. Listing jobs only needs the sizes,
// and the buffers can hold megabytes.
func (bs *BackgroundShell) OutputStats() (stdoutLen, stderrLen int, done bool, err error) {
	select {
	case <-bs.done:
		return bs.stdout.Len(), bs.stderr.Len(), true, bs.exitErr
	default:
		return bs.stdout.Len(), bs.stderr.Len(), false, nil
	}
}

// OutputTail returns at most limit bytes from the end of each stream. It is the
// bounded counterpart of GetOutput for the shell-job detail endpoint.
func (bs *BackgroundShell) OutputTail(limit int) (stdout, stderr string, truncated, done bool, err error) {
	stdout, truncatedOut := bs.stdout.Tail(limit)
	stderr, truncatedErr := bs.stderr.Tail(limit)
	select {
	case <-bs.done:
		return stdout, stderr, truncatedOut || truncatedErr, true, bs.exitErr
	default:
		return stdout, stderr, truncatedOut || truncatedErr, false, nil
	}
}

// IsDone checks if the background shell has finished execution.
func (bs *BackgroundShell) IsDone() bool {
	select {
	case <-bs.done:
		return true
	default:
		return false
	}
}

// Wait blocks until the background shell completes.
func (bs *BackgroundShell) Wait() {
	<-bs.done
}

func (bs *BackgroundShell) WaitContext(ctx context.Context) bool {
	select {
	case <-bs.done:
		return true
	case <-ctx.Done():
		return false
	}
}
