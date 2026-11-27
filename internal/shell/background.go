package shell

import (
	"bytes"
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
	// MaxBackgroundJobs is the maximum number of concurrent background jobs allowed
	MaxBackgroundJobs = 50
	// CompletedJobRetentionMinutes is how long to keep completed jobs before auto-cleanup (8 hours)
	CompletedJobRetentionMinutes = 8 * 60
	// bgShellKillTimeout is the maximum time to wait for a background shell
	// to exit after its context is cancelled. If the shell doesn't exit
	// within this period, Kill returns anyway — the shell is already removed
	// from the manager and its context is cancelled, so it cannot be tracked
	// or waited on further. This prevents indefinite hangs when a child
	// process holds pipe handles open after the parent is killed (common on
	// Windows).
	bgShellKillTimeout = 10 * time.Second
)

// syncBuffer is a thread-safe wrapper around bytes.Buffer.
type syncBuffer struct {
	buf bytes.Buffer
	mu  sync.RWMutex
}

func (sb *syncBuffer) Write(p []byte) (n int, err error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.buf.Write(p)
}

func (sb *syncBuffer) WriteString(s string) (n int, err error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.buf.WriteString(s)
}

func (sb *syncBuffer) String() string {
	sb.mu.RLock()
	defer sb.mu.RUnlock()
	return sb.buf.String()
}

// Len reports the buffered byte count without copying the content.
func (sb *syncBuffer) Len() int {
	sb.mu.RLock()
	defer sb.mu.RUnlock()
	return sb.buf.Len()
}

// Tail returns at most the last limit bytes of the buffer and reports whether
// earlier bytes were dropped. A cut that lands mid-rune replaces the invalid
// bytes instead of trimming the whole tail, so GBK/binary output still returns
// something readable.
func (sb *syncBuffer) Tail(limit int) (string, bool) {
	sb.mu.RLock()
	defer sb.mu.RUnlock()
	data := sb.buf.Bytes()
	if limit <= 0 || len(data) <= limit {
		return strings.ToValidUTF8(string(data), "\uFFFD"), false
	}
	return strings.ToValidUTF8(string(data[len(data)-limit:]), "\uFFFD"), true
}

// BackgroundShell represents a shell running in the background.
type BackgroundShell struct {
	ID          string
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

// BackgroundShellManager manages background shell instances.
type BackgroundShellManager struct {
	shells *csync.Map[string, *BackgroundShell]
}

var (
	backgroundManager     *BackgroundShellManager
	backgroundManagerOnce sync.Once
	idCounter             atomic.Uint64
)

// newBackgroundShellManager creates a new BackgroundShellManager instance.
func newBackgroundShellManager() *BackgroundShellManager {
	return &BackgroundShellManager{
		shells: csync.NewMap[string, *BackgroundShell](),
	}
}

// GetBackgroundShellManager returns the singleton background shell manager.
func GetBackgroundShellManager() *BackgroundShellManager {
	backgroundManagerOnce.Do(func() {
		backgroundManager = newBackgroundShellManager()
	})
	return backgroundManager
}

// Start creates and starts a new background shell with the given command.
func (m *BackgroundShellManager) Start(ctx context.Context, workingDir string, blockFuncs []BlockFunc, command string, description string) (*BackgroundShell, error) {
	// Check job limit
	if m.shells.Len() >= MaxBackgroundJobs {
		return nil, fmt.Errorf("maximum number of background jobs (%d) reached. Please terminate or wait for some jobs to complete", MaxBackgroundJobs)
	}

	id := fmt.Sprintf("%03X", idCounter.Add(1))

	shell := NewShell(&Options{
		WorkingDir: workingDir,
		BlockFuncs: blockFuncs,
	})

	shellCtx, cancel := context.WithCancel(ctx)

	bgShell := &BackgroundShell{
		ID:          id,
		Command:     command,
		Description: description,
		WorkingDir:  workingDir,
		StartedAt:   time.Now(),
		Shell:       shell,
		ctx:         shellCtx,
		cancel:      cancel,
		stdout:      &syncBuffer{},
		stderr:      &syncBuffer{},
		done:        make(chan struct{}),
	}

	m.shells.Set(id, bgShell)

	go func() {
		defer close(bgShell.done)

		err := shell.ExecStream(shellCtx, command, bgShell.stdout, bgShell.stderr)

		bgShell.exitErr = err
		bgShell.completedAt.Store(time.Now().UnixMilli())
	}()

	return bgShell, nil
}

// Get retrieves a background shell by ID.
func (m *BackgroundShellManager) Get(id string) (*BackgroundShell, bool) {
	return m.shells.Get(id)
}

// Remove removes a background shell from the manager without terminating it.
// This is useful when a shell has already completed and you just want to clean up tracking.
func (m *BackgroundShellManager) Remove(id string) error {
	_, ok := m.shells.Take(id)
	if !ok {
		return fmt.Errorf("background shell not found: %s", id)
	}
	return nil
}

// Kill terminates a background shell by ID. It cancels the shell's context
// and waits up to bgShellKillTimeout for the shell to exit. If the shell
// does not exit within that period (e.g. a child process holds pipe handles
// open), Kill returns without blocking further — the shell is already
// removed from the manager and its context is cancelled.
func (m *BackgroundShellManager) Kill(id string) error {
	shell, ok := m.shells.Take(id)
	if !ok {
		return fmt.Errorf("background shell not found: %s", id)
	}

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

// BackgroundShellInfo contains information about a background shell.
type BackgroundShellInfo struct {
	ID          string
	Command     string
	Description string
}

// List returns all background shell IDs.
func (m *BackgroundShellManager) List() []string {
	ids := make([]string, 0, m.shells.Len())
	for id := range m.shells.Seq2() {
		ids = append(ids, id)
	}
	return ids
}

// Cleanup removes completed jobs that have been finished for more than the retention period
func (m *BackgroundShellManager) Cleanup() int {
	now := time.Now().UnixMilli()
	retentionMillis := int64(CompletedJobRetentionMinutes * 60 * 1000)

	var toRemove []string
	for shell := range m.shells.Seq() {
		completedAt := shell.completedAt.Load()
		if completedAt > 0 && now-completedAt > retentionMillis {
			toRemove = append(toRemove, shell.ID)
		}
	}

	for _, id := range toRemove {
		m.Remove(id)
	}

	return len(toRemove)
}

// KillAll terminates all background shells. The provided context bounds how
// long the function waits for each shell to exit.
func (m *BackgroundShellManager) KillAll(ctx context.Context) {
	shells := slices.Collect(m.shells.Seq())
	m.shells.Reset(map[string]*BackgroundShell{})

	var wg sync.WaitGroup
	for _, shell := range shells {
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
