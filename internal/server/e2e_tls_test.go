package server

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

// tlsTestServer is a minimal HTTPS server wired through the production
// Server.installHandler + EnableTLS path (no backend needed: the TLS info
// route is the only one exercised).
type tlsTestServer struct {
	srv    *Server
	addr   string
	pin    string
	store  *ClientStore
	cancel func()
}

func startTLSTestServer(t *testing.T, clientAuth string) *tlsTestServer {
	t.Helper()
	dir := t.TempDir()
	certStore, err := NewCertStore(dir, DefaultCertValidityDays)
	require.NoError(t, err)
	store, err := NewClientStore(dir)
	require.NoError(t, err)

	cfg, err := ServerTLSConfig(TLSOptions{
		CertStore:  certStore,
		ClientAuth: clientAuth,
		Clients:    store,
	})
	require.NoError(t, err)

	srv := &Server{}
	srv.installHandler()
	srv.SetLogger(nil)
	srv.EnableTLS(TLSSetup{
		Config:      cfg,
		Fingerprint: certStore.Fingerprint(),
		ClientAuth:  clientAuth,
		Clients:     store,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv.ln = ln
	srv.h.TLSConfig = cfg
	go func() { _ = srv.h.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.h.Close() })

	return &tlsTestServer{
		srv:   srv,
		addr:  ln.Addr().String(),
		pin:   certStore.Fingerprint(),
		store: store,
	}
}

// deviceClient builds an Ed25519 device identity and an HTTP client that
// pins the server SPKI the way real clients do.
func deviceClient(t *testing.T, serverPin string) (*http.Client, string) {
	t.Helper()
	keyPKCS8, certDER, err := NewDeviceIdentity("test-device")
	require.NoError(t, err)
	cert, err := ClientCertificateFromDER(keyPKCS8, certDER)
	require.NoError(t, err)
	fp := SPKIFingerprint(cert.Leaf)

	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		ServerName:   ServerSNI,
		Certificates: []tls.Certificate{cert},
		// Self-signed server certificate: chain validation is replaced by
		// the SPKI pin below.
		InsecureSkipVerify: true, //nolint:gosec // pin check in VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("server presented no certificate")
			}
			got := SPKIFingerprint(cs.PeerCertificates[0])
			if got != serverPin {
				return errors.New("server fingerprint mismatch: got " + got)
			}
			return nil
		},
	}
	tr := &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: false}
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	t.Cleanup(tr.CloseIdleConnections)
	return client, fp
}

func getTLSInfo(t *testing.T, client *http.Client, addr string) (*proto.TLSInfo, error) {
	t.Helper()
	rsp, err := client.Get("https://" + addr + "/v1/tls/info")
	if err != nil {
		return nil, err
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != http.StatusOK {
		return nil, errors.New("unexpected status " + rsp.Status)
	}
	var info proto.TLSInfo
	if err := json.NewDecoder(rsp.Body).Decode(&info); err != nil {
		return nil, err
	}
	return &info, nil
}

func TestTLSUnpairedClientRejectedAndRecorded(t *testing.T) {
	ts := startTLSTestServer(t, "mtls")
	client, fp := deviceClient(t, ts.pin)

	_, err := getTLSInfo(t, client, ts.addr)
	require.Error(t, err, "unpaired client must fail during the handshake")

	require.Eventually(t, func() bool {
		for _, p := range ts.store.Pending() {
			if p.Fingerprint == fp {
				return true
			}
		}
		return false
	}, 2*time.Second, 50*time.Millisecond, "pending.json must record the fingerprint")
}

func TestTLSPairedClientSucceeds(t *testing.T) {
	ts := startTLSTestServer(t, "mtls")
	client, fp := deviceClient(t, ts.pin)
	require.NoError(t, ts.store.Pair(fp, "test-device"))

	info, err := getTLSInfo(t, client, ts.addr)
	require.NoError(t, err)
	require.True(t, info.TLSRequired)
	require.Equal(t, "mtls", info.ClientAuth)
	require.Equal(t, "tls1.3", info.Protocol)
	require.Equal(t, ts.pin, info.Fingerprint)
	require.Equal(t, ServerSNI, info.ServerName)
}

func TestTLSClientPinMismatchFailsBeforeRequest(t *testing.T) {
	ts := startTLSTestServer(t, "mtls")
	wrongPin := "sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o"
	client, fp := deviceClient(t, wrongPin)
	require.NoError(t, ts.store.Pair(fp, "test-device"))

	_, err := getTLSInfo(t, client, ts.addr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "fingerprint mismatch")
}

func TestTLSRevokedClientRejected(t *testing.T) {
	ts := startTLSTestServer(t, "mtls")
	client, fp := deviceClient(t, ts.pin)
	require.NoError(t, ts.store.Pair(fp, "test-device"))
	_, err := getTLSInfo(t, client, ts.addr)
	require.NoError(t, err)

	_, err = ts.store.Revoke(fp)
	require.NoError(t, err)

	// New connection (fresh transport) must fail at the handshake.
	client2, _ := deviceClient(t, ts.pin)
	reloaded := ts.store
	require.False(t, reloaded.IsPaired(fp))
	_, err = getTLSInfo(t, client2, ts.addr)
	require.Error(t, err)
}

func TestTLSDroppingLiveConnections(t *testing.T) {
	ts := startTLSTestServer(t, "mtls")
	client, fp := deviceClient(t, ts.pin)
	require.NoError(t, ts.store.Pair(fp, "test-device"))

	_, err := getTLSInfo(t, client, ts.addr)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return ts.srv.countConnsFor(fp) == 1
	}, 2*time.Second, 20*time.Millisecond, "connection registry must record the fingerprint")

	closed := ts.srv.DropConnections(fp)
	require.Equal(t, 1, closed)
}

func (s *Server) countConnsFor(fp string) int {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	n := 0
	for _, track := range s.conns {
		if track.fingerprint() == fp {
			n++
		}
	}
	return n
}

func TestTLSPlaintextRequestRejected(t *testing.T) {
	ts := startTLSTestServer(t, "mtls")
	conn, err := net.DialTimeout("tcp", ts.addr, 2*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	_, _ = conn.Write([]byte("GET /v1/tls/info HTTP/1.1\r\nHost: x\r\n\r\n"))
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 256)
	n, readErr := conn.Read(buf)
	require.True(t, readErr != nil || !strings.Contains(string(buf[:n]), "200"), "plaintext must not be served")
}

func TestTLSTwelveRejected(t *testing.T) {
	ts := startTLSTestServer(t, "mtls")

	// Pair a fresh device so the handshake would otherwise succeed; the
	// only reason it must fail is the TLS 1.2 version floor.
	keyPKCS8, certDER, err := NewDeviceIdentity("tls12-device")
	require.NoError(t, err)
	cert, err := ClientCertificateFromDER(keyPKCS8, certDER)
	require.NoError(t, err)
	require.NoError(t, ts.store.Pair(SPKIFingerprint(cert.Leaf), "tls12-device"))

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", ts.addr, &tls.Config{
		MinVersion:         tls.VersionTLS12,
		MaxVersion:         tls.VersionTLS12,
		ServerName:         ServerSNI,
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true, //nolint:gosec // test only
	})
	if err == nil {
		conn.Close()
		t.Fatal("TLS 1.2 must be rejected")
	}
}

func TestTLSClientAuthNoneAcceptsAnyClient(t *testing.T) {
	ts := startTLSTestServer(t, "none")
	tr := &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion:         tls.VersionTLS13,
		ServerName:         ServerSNI,
		InsecureSkipVerify: true, //nolint:gosec // self-signed test server
	}}
	c := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	defer tr.CloseIdleConnections()

	info, err := getTLSInfo(t, c, ts.addr)
	require.NoError(t, err)
	require.Equal(t, "none", info.ClientAuth)
	require.True(t, info.TLSRequired)
}

func TestTLSInfoOnPlaintextServer(t *testing.T) {
	srv := &Server{}
	srv.installHandler()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/tls/info", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var info proto.TLSInfo
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&info))
	require.False(t, info.TLSRequired)
	require.Equal(t, "plaintext", info.Protocol)
	require.Equal(t, "none", info.ClientAuth)
}

func TestNonEd25519ClientCertificateRejected(t *testing.T) {
	// The verifier type-asserts the public key; a nil/other key must be
	// refused rather than skipped.
	cs := newTestCertStore(t)
	clients, err := NewClientStore(t.TempDir())
	require.NoError(t, err)
	cfg, err := ServerTLSConfig(TLSOptions{CertStore: cs, ClientAuth: "mtls", Clients: clients})
	require.NoError(t, err)
	require.Error(t, cfg.VerifyPeerCertificate(nil, nil))
}

func TestSessionResumptionDisabledUnderMTLS(t *testing.T) {
	cs := newTestCertStore(t)
	clients, err := NewClientStore(t.TempDir())
	require.NoError(t, err)
	cfg, err := ServerTLSConfig(TLSOptions{CertStore: cs, ClientAuth: "mtls", Clients: clients})
	require.NoError(t, err)
	require.True(t, cfg.SessionTicketsDisabled)
}

// helpers used by the plaintext info test; kept local so the harness does not
// depend on the full e2e scaffolding.
