package client

import (
	"context"
	"crypto/tls"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/server"
)

type tlsServer struct {
	addr  string
	pin   string
	token string
}

// startTLSServer builds a minimal TLS server through the production
// ServerTLSConfig path, optionally enforcing the bearer token.
func startTLSServer(t *testing.T, requireToken bool) *tlsServer {
	t.Helper()
	dir := t.TempDir()
	certStore, err := server.NewCertStore(dir, 0)
	require.NoError(t, err)
	cfg, err := server.ServerTLSConfig(server.TLSOptions{CertStore: certStore})
	require.NoError(t, err)

	token := ""
	if requireToken {
		store, err := server.NewAuthStore(dir)
		require.NoError(t, err)
		token = store.FirstToken().Token
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	require.NoError(t, err)
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	return &tlsServer{addr: ln.Addr().String(), pin: certStore.Fingerprint(), token: token}
}

func TestClientEnableTLSRequiresPin(t *testing.T) {
	c, err := NewClient(t.TempDir(), "tcp", "127.0.0.1:1")
	require.NoError(t, err)
	err = c.EnableTLS(TLSConfig{})
	require.Error(t, err)
}

func TestClientTLSConnectsWithPinOnly(t *testing.T) {
	ts := startTLSServer(t, false)
	c, err := NewClient(t.TempDir(), "tcp", ts.addr)
	require.NoError(t, err)
	require.NoError(t, c.EnableTLS(TLSConfig{Pin: ts.pin}))
	require.NoError(t, c.Health(context.Background()))
}

func TestClientTLSBearerTokenIsSent(t *testing.T) {
	ts := startTLSServer(t, true)
	c, err := NewClient(t.TempDir(), "tcp", ts.addr)
	require.NoError(t, err)
	require.NoError(t, c.EnableTLS(TLSConfig{Pin: ts.pin, Token: ts.token}))
	require.NoError(t, c.Health(context.Background()))
}

func TestClientTLSWithoutTokenRejected(t *testing.T) {
	ts := startTLSServer(t, true)
	c, err := NewClient(t.TempDir(), "tcp", ts.addr)
	require.NoError(t, err)
	require.NoError(t, c.EnableTLS(TLSConfig{Pin: ts.pin}))
	err = c.Health(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "401")
}

func TestClientSetTokenAppliesWithoutTLS(t *testing.T) {
	ts := startTLSServer(t, true)
	c, err := NewClient(t.TempDir(), "tcp", ts.addr)
	require.NoError(t, err)
	require.NoError(t, c.EnableTLS(TLSConfig{Pin: ts.pin}))
	c.SetToken(ts.token)
	require.NoError(t, c.Health(context.Background()))
}

func TestClientTLSPinMismatch(t *testing.T) {
	ts := startTLSServer(t, false)
	c, err := NewClient(t.TempDir(), "tcp", ts.addr)
	require.NoError(t, err)
	require.NoError(t, c.EnableTLS(TLSConfig{Pin: "sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o"}))
	err = c.Health(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, ErrFingerprintMismatch)
}
