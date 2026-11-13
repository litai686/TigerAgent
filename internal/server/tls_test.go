package server

import (
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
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

func TestCertStoreGeneratesEd25519Identity(t *testing.T) {
	dir := t.TempDir()
	cs, err := NewCertStore(dir, 30)
	require.NoError(t, err)

	leaf := cs.Leaf()
	require.NotNil(t, leaf)
	_, ok := leaf.PublicKey.(ed25519.PublicKey)
	require.True(t, ok, "server certificate must use Ed25519")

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
	// every paired client would have to re-pair for a certificate renewal.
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

func TestSPKIFingerprintIgnoresCertificateBody(t *testing.T) {
	keyPKCS8, certDER, err := NewDeviceIdentity("device-a")
	require.NoError(t, err)
	first, err := ClientCertificateFromDER(keyPKCS8, certDER)
	require.NoError(t, err)

	second, err := ClientCertificateFromDER(keyPKCS8, mustResign(t, keyPKCS8, certDER, "device-b"))
	require.NoError(t, err)

	require.Equal(t, SPKIFingerprint(first.Leaf), SPKIFingerprint(second.Leaf),
		"re-signing with the same key must keep the SPKI pin")
}

func mustResign(t *testing.T, keyPKCS8, _ []byte, name string) []byte {
	t.Helper()
	priv, err := parsePrivateKey(keyPKCS8)
	require.NoError(t, err)
	der, err := GenerateDeviceCertificate(priv, name, 10)
	require.NoError(t, err)
	return der
}

func TestGenerateDeviceCertificateHasClientAuthEKU(t *testing.T) {
	keyPKCS8, certDER, err := NewDeviceIdentity("macbook")
	require.NoError(t, err)
	require.NotEmpty(t, keyPKCS8)

	leaf, err := parseCertificateBytes(certDER)
	require.NoError(t, err)
	require.Equal(t, "macbook", leaf.Subject.CommonName)
	require.Contains(t, leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth)
	require.NotContains(t, leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
	_, ok := leaf.PublicKey.(ed25519.PublicKey)
	require.True(t, ok)
}

func TestServerTLSConfigRequiresTLS13AndNoTickets(t *testing.T) {
	cs := newTestCertStore(t)
	clients, err := NewClientStore(t.TempDir())
	require.NoError(t, err)

	cfg, err := ServerTLSConfig(TLSOptions{CertStore: cs, ClientAuth: "mtls", Clients: clients})
	require.NoError(t, err)
	require.Equal(t, uint16(tls.VersionTLS13), cfg.MinVersion)
	require.Equal(t, uint16(tls.VersionTLS13), cfg.MaxVersion)
	require.True(t, cfg.SessionTicketsDisabled)
	require.Equal(t, tls.RequireAnyClientCert, cfg.ClientAuth)
	require.NotNil(t, cfg.VerifyPeerCertificate)
}

func TestServerTLSConfigClientAuthNone(t *testing.T) {
	cs := newTestCertStore(t)
	cfg, err := ServerTLSConfig(TLSOptions{CertStore: cs, ClientAuth: "none"})
	require.NoError(t, err)
	require.Equal(t, tls.NoClientCert, cfg.ClientAuth)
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
