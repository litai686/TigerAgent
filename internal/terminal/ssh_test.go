package terminal

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

type testSSHServer struct {
	t          *testing.T
	listener   net.Listener
	signer     ssh.Signer
	password   string
	mu         sync.Mutex
	ptyRows    int
	ptyCols    int
	resizeSeen []string
}

func newTestSSHServer(t *testing.T, password string) *testSSHServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(conn ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if string(pass) == password {
				return nil, nil
			}
			return nil, fmt.Errorf("bad password")
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &testSSHServer{t: t, listener: ln, signer: signer, password: password}
	t.Cleanup(func() { _ = ln.Close() })
	go s.acceptLoop(cfg)
	return s
}

func (s *testSSHServer) addr() (string, int) {
	host, port, err := net.SplitHostPort(s.listener.Addr().String())
	require.NoError(s.t, err)
	var p int
	_, err = fmt.Sscanf(port, "%d", &p)
	require.NoError(s.t, err)
	return host, p
}

func (s *testSSHServer) acceptLoop(cfg *ssh.ServerConfig) {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn, cfg)
	}
}

func (s *testSSHServer) handleConn(conn net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "only session")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		go s.handleSession(ch, chReqs)
	}
}

func (s *testSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		switch req.Type {
		case "pty-req":
			var p struct {
				Term    string
				Columns uint32
				Rows    uint32
				Width   uint32
				Height  uint32
				Modes   string
			}
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			s.mu.Lock()
			s.ptyRows, s.ptyCols = int(p.Rows), int(p.Columns)
			s.mu.Unlock()
			_ = req.Reply(true, nil)
		case "window-change":
			var p struct {
				Cols   uint32
				Rows   uint32
				Width  uint32
				Height uint32
			}
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			s.mu.Lock()
			s.resizeSeen = append(s.resizeSeen, fmt.Sprintf("%dx%d", p.Cols, p.Rows))
			s.mu.Unlock()
			_ = req.Reply(true, nil)
		case "shell":
			_ = req.Reply(true, nil)
			go s.serveShell(ch)
		case "env":
			_ = req.Reply(true, nil)
		default:
			_ = req.Reply(false, nil)
		}
	}
}

func (s *testSSHServer) serveShell(ch ssh.Channel) {
	_, _ = io.WriteString(ch, "test-shell ready\r\n")
	buf := make([]byte, 4096)
	for {
		n, err := ch.Read(buf)
		if n > 0 {
			input := string(buf[:n])
			if strings.Contains(input, "exit") {
				_, _ = io.WriteString(ch, "bye\r\n")
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				_ = ch.Close()
				return
			}
			_, _ = ch.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (s *testSSHServer) sizes() (rows, cols int, resizes []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ptyRows, s.ptyCols, append([]string(nil), s.resizeSeen...)
}

func testTarget(server *testSSHServer) Target {
	host, port := server.addr()
	return Target{
		ID:                 "test",
		Name:               "test",
		Host:               host,
		Port:               port,
		User:               "tester",
		Auth:               "password",
		Password:           server.password,
		HostKey:            "pin",
		HostKeyFingerprint: ssh.FingerprintSHA256(server.signer.PublicKey()),
		ConnectTimeout:     3 * time.Second,
		Keepalive:          0,
	}
}

func waitForTerminal(t *testing.T, s *Session, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(allText(s.Output(0, MaxOutputLimitBytes)), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("terminal output never contained %q: %q", want, allText(s.Output(0, MaxOutputLimitBytes)))
}

func TestSSHSessionLifecycle(t *testing.T) {
	server := newTestSSHServer(t, "secret")
	m := newTestManager(t)

	target := testTarget(server)
	s, err := m.Create(CreateOptions{
		WorkspaceID:  "ws-ssh",
		Target:       &target,
		Cols:         81,
		Rows:         25,
		ControllerID: "client-a",
	})
	require.NoError(t, err)
	t.Cleanup(func() { s.Close(context.Background()) })

	waitForTerminal(t, s, "test-shell ready")
	rows, cols, _ := server.sizes()
	require.Equal(t, 25, rows)
	require.Equal(t, 81, cols)
	info := s.Info()
	require.Equal(t, KindPTY, info.Kind)
	require.Equal(t, StateOpen, info.State)
	require.Equal(t, "client-a", info.ControllerID)
	require.Equal(t, 81, info.Cols)
	require.Equal(t, 25, info.Rows)

	require.NoError(t, s.Input("client-a", []byte("hello\r")))
	waitForTerminal(t, s, "hello")

	require.NoError(t, s.Resize("client-a", 100, 40))
	require.Eventually(t, func() bool {
		_, _, resizes := server.sizes()
		for _, resize := range resizes {
			if resize == "100x40" {
				return true
			}
		}
		return false
	}, time.Second, 10*time.Millisecond)

	controller, _, err := s.Attach("client-b", false)
	require.ErrorIs(t, err, ErrReadOnly)
	require.Equal(t, "client-a", controller)
	_, _, err = s.Attach("client-b", true)
	require.NoError(t, err)
	require.Equal(t, "client-b", s.Info().ControllerID)

	require.NoError(t, s.Input("client-b", []byte("exit\r")))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && s.Info().State != StateExited {
		time.Sleep(20 * time.Millisecond)
	}
	require.Equal(t, StateExited, s.Info().State)
	require.NotNil(t, s.Info().LastExitCode)
}

func TestSSHSessionAuthFailure(t *testing.T) {
	server := newTestSSHServer(t, "secret")
	m := newTestManager(t)
	target := testTarget(server)
	target.Password = "wrong"

	_, err := m.Create(CreateOptions{WorkspaceID: "ws", Target: &target})
	require.ErrorIs(t, err, ErrSSHAuth)
}

func TestSSHSessionHostKeyMismatch(t *testing.T) {
	server := newTestSSHServer(t, "secret")
	m := newTestManager(t)
	target := testTarget(server)
	target.HostKeyFingerprint = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

	_, err := m.Create(CreateOptions{WorkspaceID: "ws", Target: &target})
	require.ErrorIs(t, err, ErrSSHHostKey)
}

func TestSSHSessionReadOnlyRejectsInput(t *testing.T) {
	server := newTestSSHServer(t, "secret")
	m := newTestManager(t)
	target := testTarget(server)
	s, err := m.Create(CreateOptions{
		WorkspaceID:  "ws",
		Target:       &target,
		ControllerID: "owner",
	})
	require.NoError(t, err)
	t.Cleanup(func() { s.Close(context.Background()) })

	require.ErrorIs(t, s.Input("other", []byte("x")), ErrReadOnly)
	require.ErrorIs(t, s.Resize("other", 80, 24), ErrReadOnly)
	_, _, err = s.Attach("other", false)
	require.ErrorIs(t, err, ErrReadOnly)
}

func TestSSHInputQueueOverflow(t *testing.T) {
	q := newInputQueue(4)
	require.NoError(t, q.push([]byte("abcd")))
	require.ErrorIs(t, q.push([]byte("e")), ErrInputOverflow)
	q.close()
	require.ErrorIs(t, q.push([]byte("x")), ErrClosed)
}

func TestSSHTargetLabelIPv6(t *testing.T) {
	target := Target{User: "u", Host: "2001:db8::1", Port: 2222}
	require.Equal(t, "u@[2001:db8::1]:2222", target.Label())
}

func TestSSHSessionCloseIsIdempotent(t *testing.T) {
	server := newTestSSHServer(t, "secret")
	m := newTestManager(t)
	target := testTarget(server)
	s, err := m.Create(CreateOptions{WorkspaceID: "ws", Target: &target})
	require.NoError(t, err)

	s.Close(context.Background())
	s.Close(context.Background())
	require.NoError(t, m.Delete(context.Background(), "ws", s.ID()))
	require.ErrorIs(t, m.Delete(context.Background(), "ws", s.ID()), ErrNotFound)
	_, err = m.Get("ws", s.ID())
	require.ErrorIs(t, err, ErrNotFound)
}
