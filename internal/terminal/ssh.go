package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sshSession owns one SSH client connection and its PTY shell. It is one
// transport half of a terminal.Session with KindPTY (the other is the
// server-local PTY); all policy (controller lease, output ring, limits,
// workspace lifecycle) lives in Session.
type sshSession struct {
	target Target

	client *ssh.Client
	sess   *ssh.Session
	stdin  io.WriteCloser
	queue  *inputQueue

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	onOutput func(stream string, p []byte)
	onState  func(state string, exitCode *int, message string)

	mu     sync.Mutex
	closed bool
}

func newSSHSession(
	ctx context.Context,
	target Target,
	cols, rows int,
	onOutput func(stream string, p []byte),
	onState func(state string, exitCode *int, message string),
) (*sshSession, error) {
	if target.Port <= 0 {
		target.Port = 22
	}
	if cols <= 0 {
		cols = DefaultCols
	}
	if rows <= 0 {
		rows = DefaultRows
	}
	timeout := target.ConnectTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	hostKey, err := sshHostKeyCallback(target)
	if err != nil {
		return nil, err
	}
	auth, err := sshAuthMethods(target)
	if err != nil {
		return nil, err
	}

	addr := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSSHDial, err)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	cc, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:            target.User,
		Auth:            auth,
		HostKeyCallback: hostKey,
		Timeout:         timeout,
	})
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, classifySSHConnectError(err)
	}
	client := ssh.NewClient(cc, chans, reqs)

	sess, err := client.NewSession()
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("%w: open session: %v", ErrSSHDial, err)
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}); err != nil {
		_ = sess.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w: request pty: %v", ErrSSHDial, err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w: stdout pipe: %v", ErrSSHDial, err)
	}
	stderr, err := sess.StderrPipe()
	if err != nil {
		_ = sess.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w: stderr pipe: %v", ErrSSHDial, err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w: stdin pipe: %v", ErrSSHDial, err)
	}
	if err := sess.Shell(); err != nil {
		_ = sess.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w: start shell: %v", ErrSSHDial, err)
	}

	s := &sshSession{
		target:   target,
		client:   client,
		sess:     sess,
		stdin:    stdin,
		queue:    newInputQueue(InputQueueBytes),
		done:     make(chan struct{}),
		onOutput: onOutput,
		onState:  onState,
	}
	s.ctx, s.cancel = context.WithCancel(ctx)

	go s.readLoop(stdout, StreamStdout)
	go s.readLoop(stderr, StreamStderr)
	go s.inputLoop()
	go s.waitLoop()
	if target.Keepalive > 0 {
		go s.keepaliveLoop(target.Keepalive)
	}
	return s, nil
}

func (s *sshSession) readLoop(r io.Reader, stream string) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 && s.onOutput != nil {
			s.onOutput(stream, buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (s *sshSession) inputLoop() {
	for {
		p, ok := s.queue.pop()
		if !ok {
			return
		}
		if _, err := s.stdin.Write(p); err != nil {
			s.shutdown(StateDisconnected, nil, "write to stdin failed", true)
			return
		}
	}
}

func (s *sshSession) waitLoop() {
	err := s.sess.Wait()
	state := StateExited
	message := ""
	var exit *int
	if err != nil {
		var exitErr *ssh.ExitError
		var missing *ssh.ExitMissingError
		switch {
		case errors.As(err, &exitErr):
			code := exitErr.ExitStatus()
			exit = &code
			if sig := exitErr.Signal(); sig != "" {
				message = "signal " + sig
			}
		case errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed):
			// Normal channel close without an exit-status.
			code := 0
			exit = &code
		case errors.As(err, &missing):
			// The channel was torn down without an exit-status: a dropped
			// connection, not a shell that exited. Reporting StateExited with
			// code 0 would tell the client the remote command finished fine.
			state = StateDisconnected
			message = err.Error()
		default:
			state = StateDisconnected
			message = err.Error()
		}
	} else {
		code := 0
		exit = &code
	}
	s.shutdown(state, exit, message, true)
}

func (s *sshSession) keepaliveLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			_, _, err := s.client.SendRequest("keepalive@openssh.com", true, nil)
			if err == nil {
				failures = 0
				continue
			}
			failures++
			if failures >= 3 {
				s.shutdown(StateDisconnected, nil, "keepalive failed: "+err.Error(), true)
				return
			}
		}
	}
}

func (s *sshSession) Write(p []byte) (int, error) {
	if err := s.queue.push(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *sshSession) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return ErrResizeInvalid
	}
	if err := s.sess.WindowChange(rows, cols); err != nil {
		return fmt.Errorf("%w: %v", ErrResizeInvalid, err)
	}
	return nil
}

func (s *sshSession) Close(ctx context.Context) {
	s.shutdown("", nil, "", false)
	waitCtx, cancel := context.WithTimeout(ctx, CloseGrace)
	defer cancel()
	select {
	case <-s.done:
	case <-waitCtx.Done():
	}
}

func (s *sshSession) shutdown(state string, exitCode *int, message string, notify bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	s.cancel()
	s.queue.close()
	_ = s.sess.Close()
	_ = s.client.Close()
	if notify && s.onState != nil && state != "" {
		s.onState(state, cloneInt(exitCode), message)
	}
	close(s.done)
}

func cloneInt(v *int) *int {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func sshHostKeyCallback(t Target) (ssh.HostKeyCallback, error) {
	switch t.HostKey {
	case "", "known_hosts":
		if t.KnownHostsPath == "" {
			return nil, fmt.Errorf("%w: known_hosts_path is empty", ErrSSHHostKey)
		}
		cb, err := knownhosts.New(t.KnownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("%w: load known_hosts: %v", ErrSSHHostKey, err)
		}
		return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if err := cb(hostname, remote, key); err != nil {
				return fmt.Errorf("%w: %v (host key %s)", ErrSSHHostKey, err, ssh.FingerprintSHA256(key))
			}
			return nil
		}, nil
	case "pin":
		want := t.HostKeyFingerprint
		return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			got := ssh.FingerprintSHA256(key)
			if got != want {
				return fmt.Errorf("%w: fingerprint mismatch: got %s", ErrSSHHostKey, got)
			}
			return nil
		}, nil
	case "insecure":
		slog.Warn("ssh host key verification disabled", "target", t.ID, "host", t.Host)
		return ssh.InsecureIgnoreHostKey(), nil
	default:
		return nil, fmt.Errorf("%w: unknown host_key %q", ErrTargetInvalid, t.HostKey)
	}
}

func sshAuthMethods(t Target) ([]ssh.AuthMethod, error) {
	switch t.Auth {
	case "", "key":
		raw, err := os.ReadFile(t.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("%w: read key: %v", ErrSSHAuth, err)
		}
		var signer ssh.Signer
		if t.KeyPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(raw, []byte(t.KeyPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(raw)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: parse key: %v", ErrSSHAuth, err)
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	case "password":
		if t.Password == "" {
			return nil, fmt.Errorf("%w: password is empty", ErrSSHAuth)
		}
		return []ssh.AuthMethod{ssh.Password(t.Password)}, nil
	default:
		return nil, fmt.Errorf("%w: unknown auth %q", ErrTargetInvalid, t.Auth)
	}
}

func classifySSHConnectError(err error) error {
	if errors.Is(err, ErrSSHHostKey) {
		return err
	}
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) {
		return fmt.Errorf("%w: %v", ErrSSHHostKey, err)
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "unable to authenticate") ||
		strings.Contains(lower, "no supported methods remain") ||
		strings.Contains(lower, "permission denied") {
		return fmt.Errorf("%w: %v", ErrSSHAuth, err)
	}
	return fmt.Errorf("%w: %v", ErrSSHDial, err)
}

// inputQueue is a bounded byte queue between HTTP input requests and the SSH
// stdin writer. Pushes never block; the writer may block on the channel
// window, which is exactly the backpressure the HTTP layer must not absorb.
type inputQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	max    int
	closed bool
}

func newInputQueue(max int) *inputQueue {
	q := &inputQueue{max: max}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *inputQueue) push(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return ErrClosed
	}
	if len(p) > q.max-len(q.buf) {
		return ErrInputOverflow
	}
	q.buf = append(q.buf, p...)
	q.cond.Signal()
	return nil
}

func (q *inputQueue) pop() ([]byte, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.buf) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.buf) == 0 {
		return nil, false
	}
	out := append([]byte(nil), q.buf...)
	q.buf = q.buf[:0]
	return out, true
}

func (q *inputQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}
