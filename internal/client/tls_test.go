package client

import (
	"context"
	"crypto/tls"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/server"
)

type tlsServer struct {
	addr string
	pin  string
	cfg  *server.ClientStore
	dir  string
}

func startTLSServer(t *testing.T, clientAuth string) *tlsServer {
	t.Helper()
	dir := t.TempDir()
	certStore, err := server.NewCertStore(dir, 0)
	require.NoError(t, err)
	clients, err := server.NewClientStore(dir)
	require.NoError(t, err)
	cfg, err := server.ServerTLSConfig(server.TLSOptions{
		CertStore:  certStore,
		ClientAuth: clientAuth,
		Clients:    clients,
	})
	require.NoError(t, err)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	return &tlsServer{addr: ln.Addr().String(), pin: certStore.Fingerprint(), cfg: clients, dir: dir}
}

func TestClientEnableTLSRequiresPin(t *testing.T) {
	c, err := NewClient(t.TempDir(), "tcp", "127.0.0.1:1")
	require.NoError(t, err)
	err = c.EnableTLS(TLSConfig{})
	require.Error(t, err)
}

func TestClientTLSPairedDeviceConnects(t *testing.T) {
	ts := startTLSServer(t, "mtls")
	dev, err := LoadOrCreateDevice(t.TempDir(), "test-device")
	require.NoError(t, err)
	require.NoError(t, ts.cfg.Pair(dev.Fingerprint, "test-device"))

	c, err := NewClient(t.TempDir(), "tcp", ts.addr)
	require.NoError(t, err)
	require.NoError(t, c.EnableTLS(TLSConfig{
		Pin:            ts.pin,
		DeviceKeyPKCS8: dev.KeyPKCS8,
		DeviceCertDER:  dev.CertDER,
	}))
	require.NoError(t, c.Health(context.Background()))
}

func TestClientTLSUnpairedDeviceRejected(t *testing.T) {
	ts := startTLSServer(t, "mtls")
	dev, err := LoadOrCreateDevice(t.TempDir(), "test-device")
	require.NoError(t, err)

	c, err := NewClient(t.TempDir(), "tcp", ts.addr)
	require.NoError(t, err)
	require.NoError(t, c.EnableTLS(TLSConfig{
		Pin:            ts.pin,
		DeviceKeyPKCS8: dev.KeyPKCS8,
		DeviceCertDER:  dev.CertDER,
	}))
	err = c.Health(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, ErrClientNotPaired)
}

func TestClientTLSPinMismatch(t *testing.T) {
	ts := startTLSServer(t, "mtls")
	dev, err := LoadOrCreateDevice(t.TempDir(), "test-device")
	require.NoError(t, err)
	require.NoError(t, ts.cfg.Pair(dev.Fingerprint, "test-device"))

	c, err := NewClient(t.TempDir(), "tcp", ts.addr)
	require.NoError(t, err)
	require.NoError(t, c.EnableTLS(TLSConfig{
		Pin:            "sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o",
		DeviceKeyPKCS8: dev.KeyPKCS8,
		DeviceCertDER:  dev.CertDER,
	}))
	err = c.Health(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, ErrFingerprintMismatch)
}

func TestDeviceIdentityPersists(t *testing.T) {
	dir := t.TempDir()
	first, err := LoadOrCreateDevice(dir, "laptop")
	require.NoError(t, err)
	second, err := LoadOrCreateDevice(dir, "laptop")
	require.NoError(t, err)
	require.Equal(t, first.Fingerprint, second.Fingerprint)

	// Losing the certificate but keeping the key must preserve the pairing.
	_, certPath := DevicePaths(dir)
	require.NoError(t, os.Remove(certPath))
	third, err := LoadOrCreateDevice(dir, "laptop")
	require.NoError(t, err)
	require.Equal(t, first.Fingerprint, third.Fingerprint)
}

// keep the time import used if the handshake timeout constant is adjusted.
var _ = time.Second
