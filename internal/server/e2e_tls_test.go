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
// Server.installHandler + EnableTLS path (no backend needed: /v1/health,
// /v1/version and /v1/tls/info are the routes exercised).
type tlsTestServer struct {
	srv   *Server
	addr  string
	pin   string
	token string
}

func startTLSTestServer(t *testing.T, withAuth bool) *tlsTestServer {
	t.Helper()
	dir := t.TempDir()
	certStore, err := NewCertStore(dir, DefaultCertValidityDays)
	require.NoError(t, err)

	cfg, err := ServerTLSConfig(TLSOptions{CertStore: certStore})
	require.NoError(t, err)

	srv := &Server{}
	srv.installHandler()
	srv.SetLogger(nil)
	srv.EnableTLS(TLSSetup{Config: cfg, Fingerprint: certStore.Fingerprint()})

	var token string
	if withAuth {
		authStore, err := NewAuthStore(dir)
		require.NoError(t, err)
		srv.EnableAuth(authStore)
		token = authStore.FirstToken().Token
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv.lns = []net.Listener{ln}
	srv.h.TLSConfig = cfg
	go func() { _ = srv.h.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.h.Close() })

	return &tlsTestServer{
		srv:   srv,
		addr:  ln.Addr().String(),
		pin:   certStore.Fingerprint(),
		token: token,
	}
}

// pinnedClient builds an HTTP client that pins the server SPKI the way real
// clients do. No client certificate: authentication happens at the HTTP layer.
func pinnedClient(t *testing.T, serverPin, token string) *http.Client {
	t.Helper()
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: ServerSNI,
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
	client := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
	}
	if token != "" {
		client.Transport = &bearerTransport{base: tr, token: token}
	}
	t.Cleanup(tr.CloseIdleConnections)
	return client
}

// bearerTransport adds the Authorization header to every request.
type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (b *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(req)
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

func TestTLSPinnedClientConnectsWithoutClientCertificate(t *testing.T) {
	ts := startTLSTestServer(t, true)
	client := pinnedClient(t, ts.pin, "")

	// /v1/tls/info is public: this proves the TLS handshake succeeds without
	// any client certificate.
	info, err := getTLSInfo(t, client, ts.addr)
	require.NoError(t, err)
	require.True(t, info.TLSRequired)
	require.Equal(t, "token", info.Auth)
	require.Equal(t, "tls1.3", info.Protocol)
	require.Equal(t, ts.pin, info.Fingerprint)
	require.Equal(t, ServerSNI, info.ServerName)
}

func TestTLSClientPinMismatchFailsBeforeRequest(t *testing.T) {
	ts := startTLSTestServer(t, true)
	wrongPin := "sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o"
	client := pinnedClient(t, wrongPin, ts.token)

	_, err := getTLSInfo(t, client, ts.addr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "fingerprint mismatch")
}

func TestTokenRequiredForProtectedEndpoints(t *testing.T) {
	ts := startTLSTestServer(t, true)

	// No token: the public health endpoint still answers…
	public := pinnedClient(t, ts.pin, "")
	rsp, err := public.Get("https://" + ts.addr + "/v1/health")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rsp.StatusCode)
	_ = rsp.Body.Close()

	// …but a protected endpoint is rejected before it reaches the handler.
	rsp, err = public.Get("https://" + ts.addr + "/v1/config")
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, rsp.StatusCode)
	require.Contains(t, rsp.Header.Get("WWW-Authenticate"), "Bearer")
	_ = rsp.Body.Close()

	// A wrong token is rejected the same way.
	wrong := pinnedClient(t, ts.pin, "not-the-token")
	rsp, err = wrong.Get("https://" + ts.addr + "/v1/config")
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, rsp.StatusCode)
	_ = rsp.Body.Close()
}

func TestTLSPlaintextRequestRejected(t *testing.T) {
	ts := startTLSTestServer(t, true)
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
	ts := startTLSTestServer(t, false)

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", ts.addr, &tls.Config{
		MinVersion:         tls.VersionTLS12,
		MaxVersion:         tls.VersionTLS12,
		ServerName:         ServerSNI,
		InsecureSkipVerify: true, //nolint:gosec // test only
	})
	if err == nil {
		conn.Close()
		t.Fatal("TLS 1.2 must be rejected")
	}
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
	require.Equal(t, "none", info.Auth)
}
