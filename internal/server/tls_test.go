package server

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestCertStore(t *testing.T) *CertStore {
	t.Helper()
	cs, err := NewCertStore(t.TempDir(), DefaultCertValidityDays)
	require.NoError(t, err)
	return cs
}

func TestCertStoreGeneratesECDSAP256Identity(t *testing.T) {
	dir := t.TempDir()
	cs, err := NewCertStore(dir, 30)
	require.NoError(t, err)

	leaf := cs.Leaf()
	require.NotNil(t, leaf)
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok, "server certificate must use ECDSA")
	require.Equal(t, elliptic.P256().Params().Name, pub.Curve.Params().Name)
	require.Equal(t, x509.ECDSAWithSHA256, leaf.SignatureAlgorithm)

	require.Equal(t, []string{ServerSNI, "localhost"}, leaf.DNSNames)
	require.Contains(t, leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
	require.Equal(t, x509.KeyUsageDigitalSignature, leaf.KeyUsage)
	require.False(t, leaf.IsCA)

	// NotBefore tolerates clock skew; NotAfter honours the requested lifetime.
	require.WithinDuration(t, time.Now().Add(-5*time.Minute), leaf.NotBefore, time.Minute)
	require.WithinDuration(t, time.Now().AddDate(0, 0, 30), leaf.NotAfter, time.Minute)

	// Fingerprint format: sha256: + 43 base64url characters (32 bytes, no pad).
	fp := cs.Fingerprint()
	require.True(t, strings.HasPrefix(fp, "sha256:"), fp)
	raw := strings.TrimPrefix(fp, "sha256:")
	require.Len(t, raw, 43)
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	require.NoError(t, err)
	require.Len(t, decoded, 32)
}

func TestCertStoreFilesArePrivate(t *testing.T) {
	dir := t.TempDir()
	cs, err := NewCertStore(dir, 0)
	require.NoError(t, err)
	require.NotEmpty(t, cs.Fingerprint())

	if runtime.GOOS != "windows" {
		if info, statErr := os.Stat(dir); statErr == nil {
			require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		}
		keyInfo, err := os.Stat(filepath.Join(dir, ServerKeyFile))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), keyInfo.Mode().Perm())
		certInfo, err := os.Stat(filepath.Join(dir, ServerCertFile))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o644), certInfo.Mode().Perm())
	}
}

func TestCertStoreFingerprintStableAcrossResign(t *testing.T) {
	dir := t.TempDir()
	cs, err := NewCertStore(dir, 0)
	require.NoError(t, err)
	before := cs.Fingerprint()

	// Re-sign with the same key: the SPKI pin must not change, otherwise
	// every configured client would have to be re-pointed at a certificate
	// renewal.
	require.NoError(t, cs.RegenerateCert())
	require.Equal(t, before, cs.Fingerprint())

	// A fresh process loading the same directory must see the same pin.
	reloaded, err := NewCertStore(dir, 0)
	require.NoError(t, err)
	require.Equal(t, before, reloaded.Fingerprint())

	// A new key pair changes the pin.
	require.NoError(t, cs.RegenerateKeys())
	require.NotEqual(t, before, cs.Fingerprint())
}

func TestCertStoreRepairsMissingCertificate(t *testing.T) {
	dir := t.TempDir()
	cs, err := NewCertStore(dir, 30)
	require.NoError(t, err)
	pin := cs.Fingerprint()

	require.NoError(t, os.Remove(filepath.Join(dir, ServerCertFile)))

	repaired, err := NewCertStore(dir, 30)
	require.NoError(t, err)
	require.Equal(t, pin, repaired.Fingerprint(), "re-signing with the same key must keep the pin")
}

func TestCertStoreRegeneratesExpiredCertificate(t *testing.T) {
	dir := t.TempDir()
	cs, err := NewCertStore(dir, 1)
	require.NoError(t, err)
	pin := cs.Fingerprint()

	// Re-sign as if a year had passed: the new certificate must be valid
	// from the (simulated) present, and the pin must not change.
	keyDER, err := os.ReadFile(filepath.Join(dir, ServerKeyFile))
	require.NoError(t, err)
	future := time.Now().AddDate(1, 0, 0)
	store := &CertStore{dir: dir, validityDays: 1, now: func() time.Time { return future }}
	require.NoError(t, store.resign(keyDER))
	require.Equal(t, pin, store.Fingerprint())
	require.True(t, store.ExpiresAt().After(future))
}

func TestCertStoreRegenerateCertFailsWithoutKey(t *testing.T) {
	dir := t.TempDir()
	_, err := NewCertStore(dir, 0)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir, ServerKeyFile)))
	cs := &CertStore{dir: dir, validityDays: 1, now: time.Now}
	require.Error(t, cs.RegenerateCert())
}

// writeLegacyEd25519Identity lays down the key/certificate pair written by
// releases that used Ed25519, so the migration path can be exercised.
func writeLegacyEd25519Identity(t *testing.T, dir string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: serverCertCN},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{ServerSNI, "localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ServerKeyFile), keyDER, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ServerCertFile), der, 0o644))
}

func TestCertStoreReplacesLegacyEd25519Identity(t *testing.T) {
	dir := t.TempDir()
	writeLegacyEd25519Identity(t, dir)
	legacyPin, err := FingerprintFromFile(filepath.Join(dir, ServerCertFile))
	require.NoError(t, err)

	cs, err := NewCertStore(dir, 30)
	require.NoError(t, err)
	require.True(t, cs.LegacyIdentityReplaced(), "legacy Ed25519 material must be reported")
	require.NotEqual(t, legacyPin, cs.Fingerprint(), "the new identity has a new pin")

	pub, ok := cs.Leaf().PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok)
	require.Equal(t, elliptic.P256().Params().Name, pub.Curve.Params().Name)

	// The migrated files are stable: a restart keeps the pin and does not
	// report another migration.
	reloaded, err := NewCertStore(dir, 30)
	require.NoError(t, err)
	require.False(t, reloaded.LegacyIdentityReplaced())
	require.Equal(t, cs.Fingerprint(), reloaded.Fingerprint())
}

func TestCertStoreReplacesLegacyCertificateWithoutKey(t *testing.T) {
	dir := t.TempDir()
	writeLegacyEd25519Identity(t, dir)
	require.NoError(t, os.Remove(filepath.Join(dir, ServerKeyFile)))

	cs, err := NewCertStore(dir, 30)
	require.NoError(t, err)
	require.True(t, cs.LegacyIdentityReplaced())
	require.True(t, isP256(cs.Leaf().PublicKey))
}

func TestServerTLSConfigLoadsECDSAP256Pair(t *testing.T) {
	dir := t.TempDir()
	_, err := NewCertStore(dir, 0)
	require.NoError(t, err)

	cfg, err := ServerTLSConfig(TLSOptions{
		CertFile: filepath.Join(dir, ServerCertFile),
		KeyFile:  filepath.Join(dir, ServerKeyFile),
	})
	require.NoError(t, err)
	require.Len(t, cfg.Certificates, 1)
	require.NotNil(t, cfg.Certificates[0].Leaf)
}

func TestServerTLSConfigRejectsLegacyEd25519Pair(t *testing.T) {
	dir := t.TempDir()
	writeLegacyEd25519Identity(t, dir)

	_, err := ServerTLSConfig(TLSOptions{
		CertFile: filepath.Join(dir, ServerCertFile),
		KeyFile:  filepath.Join(dir, ServerKeyFile),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ECDSA P-256")
}

func TestServerTLSConfigTLS13WithoutClientCerts(t *testing.T) {
	cs := newTestCertStore(t)
	cfg, err := ServerTLSConfig(TLSOptions{CertStore: cs})
	require.NoError(t, err)
	require.Equal(t, uint16(tls.VersionTLS13), cfg.MinVersion)
	require.Equal(t, uint16(tls.VersionTLS13), cfg.MaxVersion)
	require.Equal(t, tls.NoClientCert, cfg.ClientAuth, "clients authenticate with a token, not a certificate")
	require.Nil(t, cfg.VerifyPeerCertificate)
	require.False(t, cfg.SessionTicketsDisabled)
}

func TestServerTLSConfigRequiresCertificatePair(t *testing.T) {
	_, err := ServerTLSConfig(TLSOptions{CertFile: "only-cert.pem"})
	require.Error(t, err)
	_, err = ServerTLSConfig(TLSOptions{})
	require.Error(t, err)
}

func TestParseFingerprint(t *testing.T) {
	want := "sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o"
	got, err := ParseFingerprint("SHA256:" + strings.TrimPrefix(want, "sha256:"))
	require.NoError(t, err)
	require.Equal(t, want, got)

	got, err = ParseFingerprint("  " + strings.TrimPrefix(want, "sha256:") + " ")
	require.NoError(t, err)
	require.Equal(t, want, got)

	_, err = ParseFingerprint("   ")
	require.Error(t, err)
}

func TestAuthStoreCreatesPersistsAndRotatesTokens(t *testing.T) {
	dir := t.TempDir()
	store, err := NewAuthStore(dir)
	require.NoError(t, err)

	first := store.FirstToken()
	require.Len(t, first.Token, 43, "32 random bytes as base64url without padding")
	decoded, err := base64.RawURLEncoding.DecodeString(first.Token)
	require.NoError(t, err)
	require.Len(t, decoded, 32)
	require.Equal(t, "default", first.Name)
	require.NotEmpty(t, first.ID)

	// A restart must keep the same tokens, otherwise every client would have
	// to be reconfigured on every restart.
	reloaded, err := NewAuthStore(dir)
	require.NoError(t, err)
	require.Equal(t, first.Token, reloaded.FirstToken().Token)

	if _, ok := store.Verify(first.Token); !ok {
		t.Fatal("token must verify")
	}
	if _, ok := store.Verify(""); ok {
		t.Fatal("empty token must not verify")
	}
	if _, ok := store.Verify(first.Token + "x"); ok {
		t.Fatal("wrong token must not verify")
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, TokensFile))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	rotated, err := store.Rotate()
	require.NoError(t, err)
	require.NotEqual(t, first.Token, rotated.Token)
	if _, ok := store.Verify(first.Token); ok {
		t.Fatal("rotation must invalidate the old token")
	}
	if _, ok := store.Verify(rotated.Token); !ok {
		t.Fatal("rotated token must verify")
	}
}

func TestAuthStoreAddAndDeleteTokens(t *testing.T) {
	store, err := NewAuthStore(t.TempDir())
	require.NoError(t, err)

	created, err := store.Add("laptop")
	require.NoError(t, err)
	require.Equal(t, "laptop", created.Name)
	require.Len(t, store.Tokens(), 2)

	deleted, err := store.Delete(created.ID)
	require.NoError(t, err)
	require.Equal(t, created.ID, deleted.ID)
	if _, ok := store.Verify(created.Token); ok {
		t.Fatal("deleted token must not verify")
	}

	// The last token cannot be deleted: it would lock the admin UI out.
	last := store.FirstToken()
	_, err = store.Delete(last.ID)
	require.Error(t, err)
	if _, ok := store.Verify(last.Token); !ok {
		t.Fatal("refused deletion must keep the token valid")
	}
}

func TestAuthStoreMigratesLegacyTokenFile(t *testing.T) {
	dir := t.TempDir()
	legacy := "legacy-token-value"
	require.NoError(t, os.WriteFile(filepath.Join(dir, legacyTokenFile), []byte(legacy+"\n"), 0o600))

	store, err := NewAuthStore(dir)
	require.NoError(t, err)
	rec, ok := store.Verify(legacy)
	require.True(t, ok, "v0.8 token must keep working after the upgrade")
	require.Equal(t, "default", rec.Name)
	require.NoFileExists(t, filepath.Join(dir, legacyTokenFile))
}

func TestAuthStoreReloadsExternalRotation(t *testing.T) {
	dir := t.TempDir()
	store, err := NewAuthStore(dir)
	require.NoError(t, err)
	old := store.FirstToken().Token

	// A second process (e.g. `tigerAgent --rotate-token`) rewrites the file
	// behind the running server's back.
	other, err := NewAuthStore(dir)
	require.NoError(t, err)
	rotated, err := other.Rotate()
	require.NoError(t, err)

	// Bypass the 1s stat throttle.
	store.checkedAt = time.Time{}
	store.mtime = time.Time{}

	if _, ok := store.Verify(old); ok {
		t.Fatal("external rotation must invalidate the old token")
	}
	if _, ok := store.Verify(rotated.Token); !ok {
		t.Fatal("external rotation must take effect without a restart")
	}
}

func TestAuthStoreTracksConnections(t *testing.T) {
	store, err := NewAuthStore(t.TempDir())
	require.NoError(t, err)
	id := store.FirstToken().ID

	require.Equal(t, 0, store.ActiveConnections(id))
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	store.AttachConn(id, a)
	store.AttachConn(id, b)
	require.Equal(t, 2, store.ActiveConnections(id))
	require.Equal(t, 2, store.TotalActiveConnections())

	store.DetachConn(a)
	require.Equal(t, 1, store.ActiveConnections(id))
}

func TestConnectionStringBundlesEverything(t *testing.T) {
	got := ConnectionString("192.168.1.20:18471", "sha256:abc", "tok")
	require.Equal(t, "tigerAgent://192.168.1.20:18471?fp=sha256:abc&token=tok", got)
}

func TestAuthHandler(t *testing.T) {
	store, err := NewAuthStore(t.TempDir())
	require.NoError(t, err)
	token := store.FirstToken().Token

	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	newServer := func(withAuth bool) http.Handler {
		s := &Server{}
		if withAuth {
			s.EnableAuth(store)
		}
		return s.authHandler(next)
	}

	do := func(h http.Handler, path, header string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Without a store every route stays open (unix sockets / named pipes).
	require.Equal(t, http.StatusOK, do(newServer(false), "/v1/config", "").Code)

	h := newServer(true)
	require.Equal(t, http.StatusOK, do(h, "/v1/health", "").Code, "health stays public")
	require.Equal(t, http.StatusOK, do(h, "/v1/version", "").Code, "version stays public")
	require.Equal(t, http.StatusOK, do(h, "/v1/tls/info", "").Code, "tls info stays public")
	require.Equal(t, http.StatusOK, do(h, "/admin/", "").Code, "admin UI handles its own session")

	unauthorized := do(h, "/v1/config", "")
	require.Equal(t, http.StatusUnauthorized, unauthorized.Code)
	require.Contains(t, unauthorized.Header().Get("WWW-Authenticate"), "Bearer")
	require.Equal(t, http.StatusUnauthorized, do(h, "/v1/config", "Bearer wrong").Code)
	require.Equal(t, http.StatusUnauthorized, do(h, "/v1/config", token).Code, "scheme is required")
	require.Equal(t, http.StatusOK, do(h, "/v1/config", "Bearer "+token).Code)
	require.Equal(t, http.StatusOK, do(h, "/v1/config", "bearer "+token).Code)
}
