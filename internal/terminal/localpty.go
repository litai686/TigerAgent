package terminal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	pty "github.com/aymanbagabas/go-pty"
)

// localPTYSpec describes the shell that backs a server-local interactive
// terminal (the built-in "local" target).
type localPTYSpec struct {
	Shell string
	Args  []string
	Dir   string
	Env   []string
}

// localPTYSession owns one pseudo-terminal running on the server host. It is
// the transport half of a KindPTY session whose target transport is "local".
type localPTYSession struct {
	term  *pty.Cmd
	p     pty.Pty
	queue *inputQueue

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	onOutput func(stream string, p []byte)
	onState  func(state string, exitCode *int, message string)

	mu     sync.Mutex
	closed bool
}

func newLocalPTYSession(
	ctx context.Context,
	spec localPTYSpec,
	cols, rows int,
	onOutput func(stream string, p []byte),
	onState func(state string, exitCode *int, message string),
) (*localPTYSession, error) {
	if spec.Shell == "" {
		spec = defaultLocalPTYSpec(spec.Dir, spec.Env)
	}
	if cols <= 0 {
		cols = DefaultCols
	}
	if rows <= 0 {
		rows = DefaultRows
	}

	p, err := pty.New()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPTYStart, err)
	}
	if err := p.Resize(cols, rows); err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("%w: resize: %v", ErrPTYStart, err)
	}
	cmd := p.Command(spec.Shell, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = withPTYEnv(spec.Env)
	if err := cmd.Start(); err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("%w: start %s: %v", ErrPTYStart, spec.Shell, err)
	}

	s := &localPTYSession{
		term:     cmd,
		p:        p,
		queue:    newInputQueue(InputQueueBytes),
		done:     make(chan struct{}),
		onOutput: onOutput,
		onState:  onState,
	}
	s.ctx, s.cancel = context.WithCancel(ctx)

	go s.readLoop()
	go s.inputLoop()
	go s.waitLoop()
	return s, nil
}

func (s *localPTYSession) readLoop() {
	buf := make([]byte, 32*1024)
	for {
		n, err := s.p.Read(buf)
		if n > 0 && s.onOutput != nil {
			s.onOutput(StreamStdout, buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (s *localPTYSession) inputLoop() {
	for {
		p, ok := s.queue.pop()
		if !ok {
			return
		}
		if _, err := s.p.Write(p); err != nil {
			s.shutdown(StateDisconnected, nil, "write to pty failed", true)
			return
		}
	}
}

func (s *localPTYSession) waitLoop() {
	err := s.term.Wait()
	code := 0
	message := ""
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else if errors.Is(err, os.ErrClosed) {
			code = 0
		} else {
			message = err.Error()
		}
	}
	s.shutdown(StateExited, &code, message, true)
	// done means "the child process is gone", not "shutdown started": Close
	// waits on it to decide whether the CloseGrace kill is needed, and
	// shutdown itself returns before the process has been reaped.
	close(s.done)
}

func (s *localPTYSession) Write(p []byte) (int, error) {
	if err := s.queue.push(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *localPTYSession) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return ErrResizeInvalid
	}
	if err := s.p.Resize(cols, rows); err != nil {
		return fmt.Errorf("%w: %v", ErrResizeInvalid, err)
	}
	return nil
}

func (s *localPTYSession) Close(ctx context.Context) {
	s.shutdown("", nil, "", false)
	waitCtx, cancel := context.WithTimeout(ctx, CloseGrace)
	defer cancel()
	select {
	case <-s.done:
	case <-waitCtx.Done():
		if s.term != nil && s.term.Process != nil {
			_ = s.term.Process.Kill()
		}
	}
}

func (s *localPTYSession) shutdown(state string, exitCode *int, message string, notify bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	s.cancel()
	s.queue.close()
	_ = s.p.Close()
	if notify && s.onState != nil && state != "" {
		s.onState(state, cloneInt(exitCode), message)
	}
}

// withPTYEnv forces the terminal capabilities the PTY advertises, replacing
// inherited values instead of appending duplicates.
func withPTYEnv(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "TERM=") || strings.HasPrefix(kv, "COLORTERM=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "TERM=xterm-256color", "COLORTERM=truecolor")
}

// defaultLocalPTYSpec picks the interactive shell for the server host. Unix
// prefers $SHELL (falling back to bash/sh) as a login shell; Windows uses
// COMSPEC, which is ConPTY-capable through go-pty.
func defaultLocalPTYSpec(dir string, env []string) localPTYSpec {
	if runtime.GOOS == "windows" {
		shell := os.Getenv("COMSPEC")
		if shell == "" {
			shell = "cmd.exe"
		}
		return localPTYSpec{Shell: shell, Dir: dir, Env: env}
	}
	candidates := []string{os.Getenv("SHELL"), "/bin/bash", "/bin/sh"}
	for _, shell := range candidates {
		if shell == "" {
			continue
		}
		if info, err := os.Stat(shell); err == nil && !info.IsDir() {
			return localPTYSpec{Shell: shell, Args: []string{"-l"}, Dir: dir, Env: env}
		}
	}
	return localPTYSpec{Shell: "/bin/sh", Args: []string{"-l"}, Dir: dir, Env: env}
}

// localPTYDir returns the directory the local shell should start in: the
// workspace root when it exists, otherwise the server user's home.
func localPTYDir(workspacePath string) string {
	if workspacePath != "" {
		if info, err := os.Stat(workspacePath); err == nil && info.IsDir() {
			return workspacePath
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	return ""
}
