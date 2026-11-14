package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// TLS material layout inside the store directory:
//
//	server.key     ECDSA P-256 private key, PKCS#8 DER, 0600
//	server.crt     self-signed certificate, DER, 0644
//	token          bearer token for client authentication (see auth.go)
const (
	// DefaultTLSDirName is the directory (under the global workspace dir)
	// holding TLS material.
	DefaultTLSDirName = "tls"
	// DefaultCertValidityDays is the self-signed certificate lifetime.
	DefaultCertValidityDays = 3650
	// ServerCertFile / ServerKeyFile are the file names in the store dir.
	ServerCertFile = "server.crt"
	ServerKeyFile  = "server.key"
	// ServerSNI is the fixed DNS name clients put in SNI and the server
	// advertises in its SANs. Real identity checks use the SPKI pin.
	ServerSNI = "tigerAgent.local"

	serverCertCN = "tigerAgent"
)

// errNotP256 rejects key material that is not an ECDSA P-256 key. P-256 is
// the most widely supported TLS 1.3 signature algorithm (including browsers,
// which reject Ed25519 certificates).
var errNotP256 = errors.New("key is not ECDSA P-256")

// isP256 reports whether pub is an ECDSA key on the NIST P-256 curve.
func isP256(pub any) bool {
	key, ok := pub.(*ecdsa.PublicKey)
	if !ok || key.Curve == nil {
		return false
	}
	params := key.Curve.Params()
	return params != nil && params.Name == elliptic.P256().Params().Name
}

// SPKIFingerprint returns the pin for a certificate:
//
//	"sha256:" + base64url_nopad(sha256(cert.RawSubjectPublicKeyInfo))
//
// Using the SPKI rather than the whole certificate keeps the pin stable
// when a certificate is re-signed with the same key. Both the server and
// every client must compute it identically; this is the only cross-language
// algorithm agreement in the design.
func SPKIFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:])
}

// FingerprintFromDER parses a DER (or PEM) certificate and returns its pin.
func FingerprintFromDER(der []byte) (string, error) {
	cert, err := parseCertificateBytes(der)
	if err != nil {
		return "", err
	}
	return SPKIFingerprint(cert), nil
}

// FingerprintFromFile reads a PEM or DER certificate file and returns its pin.
func FingerprintFromFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	fp, err := FingerprintFromDER(raw)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return fp, nil
}

func parseCertificateBytes(raw []byte) (*x509.Certificate, error) {
	if block, _ := pem.Decode(raw); block != nil {
		raw = block.Bytes
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}
	return cert, nil
}

// CertStore owns the server's ECDSA P-256 identity: key, self-signed
// certificate, and the resulting SPKI pin. It is safe for concurrent use.
type CertStore struct {
	dir          string
	validityDays int
	now          func() time.Time

	// legacyReplaced records that a pre-ECDSA (Ed25519) identity was found
	// on disk and replaced with a fresh key pair during loadOrCreate.
	legacyReplaced bool

	mu          sync.RWMutex
	cert        tls.Certificate
	leaf        *x509.Certificate
	fingerprint string
}

// NewCertStore loads the identity from dir, creating (or repairing) it when
// missing or expired. A missing certificate with an intact key re-signs with
// the same key so the pin does not change.
func NewCertStore(dir string, validityDays int) (*CertStore, error) {
	if validityDays <= 0 {
		validityDays = DefaultCertValidityDays
	}
	cs := &CertStore{dir: dir, validityDays: validityDays, now: time.Now}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create tls dir: %w", err)
	}
	if err := cs.loadOrCreate(); err != nil {
		return nil, err
	}
	return cs, nil
}

// Dir returns the directory holding the TLS material.
func (cs *CertStore) Dir() string { return cs.dir }

// Fingerprint returns the server's SPKI pin.
func (cs *CertStore) Fingerprint() string {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.fingerprint
}

// Certificate returns the server certificate ready for tls.Config.
func (cs *CertStore) Certificate() tls.Certificate {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.cert
}

// Leaf returns the parsed server certificate.
func (cs *CertStore) Leaf() *x509.Certificate {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.leaf
}

// LegacyIdentityReplaced reports whether an Ed25519 identity left over from
// an older release was replaced by a fresh ECDSA P-256 identity on load. The
// SPKI pin changes in that case, so every client must re-pair.
func (cs *CertStore) LegacyIdentityReplaced() bool { return cs.legacyReplaced }

// ExpiresAt reports the certificate NotAfter.
func (cs *CertStore) ExpiresAt() time.Time {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	if cs.leaf == nil {
		return time.Time{}
	}
	return cs.leaf.NotAfter
}

func (cs *CertStore) keyPath() string  { return filepath.Join(cs.dir, ServerKeyFile) }
func (cs *CertStore) certPath() string { return filepath.Join(cs.dir, ServerCertFile) }

func (cs *CertStore) loadOrCreate() error {
	keyDER, keyErr := os.ReadFile(cs.keyPath())
	certDER, certErr := os.ReadFile(cs.certPath())

	switch {
	case keyErr == nil && certErr == nil:
		if err := cs.load(keyDER, certDER); err == nil {
			if cs.leaf.NotAfter.After(cs.now()) {
				return nil
			}
			// Expired: re-sign with the same key so the pin survives.
			return cs.resign(keyDER)
		}
		// Corrupt pair: re-sign with the same key when it still parses,
		// otherwise the key itself is unusable and a fresh identity is the
		// only way to start (which changes the pin).
		fallthrough
	case keyErr == nil:
		if err := cs.resign(keyDER); err != nil {
			if errors.Is(err, errNotP256) {
				// Legacy Ed25519 identity from an older release: it cannot be
				// reused, so mint a new ECDSA P-256 identity (new pin).
				cs.legacyReplaced = true
			}
			return cs.generate()
		}
		return nil
	default:
		if certErr == nil {
			// Key gone but a legacy Ed25519 certificate remains: still a
			// one-time algorithm migration, worth warning about.
			if parsed, parseErr := parseCertificateBytes(certDER); parseErr == nil && !isP256(parsed.PublicKey) {
				cs.legacyReplaced = true
			}
		}
		return cs.generate()
	}
}

func (cs *CertStore) load(keyDER, certDER []byte) error {
	parsed, err := parseCertificateBytes(certDER)
	if err != nil {
		return err
	}
	if !isP256(parsed.PublicKey) {
		return fmt.Errorf("%w: server certificate key", errNotP256)
	}
	key, err := parsePrivateKey(keyDER)
	if err != nil {
		return err
	}
	cs.set(tls.Certificate{Certificate: [][]byte{parsed.Raw}, PrivateKey: key, Leaf: parsed}, parsed)
	return nil
}

func (cs *CertStore) set(cert tls.Certificate, leaf *x509.Certificate) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.cert = cert
	cs.leaf = leaf
	cs.fingerprint = SPKIFingerprint(leaf)
}

// generate mints a brand new key and certificate.
func (cs *CertStore) generate() error {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	if err := cs.writeKey(priv); err != nil {
		return err
	}
	return cs.resignKey(priv)
}

// RegenerateKeys mints a new key pair, which changes the pin and requires
// every paired client to re-pair.
func (cs *CertStore) RegenerateKeys() error {
	return cs.generate()
}

// RegenerateCert re-signs with the existing key, keeping the pin stable.
func (cs *CertStore) RegenerateCert() error {
	keyDER, err := os.ReadFile(cs.keyPath())
	if err != nil {
		return err
	}
	return cs.resign(keyDER)
}

func (cs *CertStore) resign(keyDER []byte) error {
	priv, err := parsePrivateKey(keyDER)
	if err != nil {
		return err
	}
	return cs.resignKey(priv)
}

func (cs *CertStore) resignKey(priv *ecdsa.PrivateKey) error {
	pub, ok := priv.Public().(*ecdsa.PublicKey)
	if !ok || !isP256(pub) {
		return fmt.Errorf("%w: server private key", errNotP256)
	}
	der, err := cs.createCertificate(pub, priv)
	if err != nil {
		return err
	}
	if err := os.WriteFile(cs.certPath(), der, 0o644); err != nil {
		return fmt.Errorf("write server certificate: %w", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	cs.set(tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: parsed}, parsed)
	return nil
}

func (cs *CertStore) createCertificate(pub *ecdsa.PublicKey, priv *ecdsa.PrivateKey) ([]byte, error) {
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := cs.now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: serverCertCN},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(0, 0, cs.validityDays),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{ServerSNI, "localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	return x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
}

func (cs *CertStore) writeKey(priv *ecdsa.PrivateKey) error {
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	if err := os.WriteFile(cs.keyPath(), der, 0o600); err != nil {
		return fmt.Errorf("write server key: %w", err)
	}
	// Enforce the mode even if the file already existed with wider bits.
	_ = os.Chmod(cs.keyPath(), 0o600)
	return nil
}

// TLSOptions configures ServerTLSConfig.
type TLSOptions struct {
	// CertStore supplies the server identity. When nil, CertFile/KeyFile
	// must both be set.
	CertStore *CertStore
	// CertFile and KeyFile replace the self-signed identity. Both are
	// required together.
	CertFile string
	KeyFile  string
}

// ServerTLSConfig builds the server-side tls.Config: TLS 1.3 only with the
// server's ECDSA P-256 certificate. Clients authenticate the server by pinning
// the SPKI fingerprint; the client itself is authenticated by the bearer token
// in internal/server/auth.go, so no client certificate is requested here.
func ServerTLSConfig(opts TLSOptions) (*tls.Config, error) {
	cert, err := resolveServerCertificate(opts)
	if err != nil {
		return nil, err
	}
	return baseTLSConfig(cert), nil
}

// baseTLSConfig builds the identity/protocol part of the server config. It is
// called per connection because copying a tls.Config by value copies the lock
// it embeds.
func baseTLSConfig(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
	}
}

// resolveServerCertificate picks the server identity from a file pair or the
// self-signed store.
func resolveServerCertificate(opts TLSOptions) (tls.Certificate, error) {
	if opts.CertFile != "" || opts.KeyFile != "" {
		if opts.CertFile == "" || opts.KeyFile == "" {
			return tls.Certificate{}, errors.New("--tls-cert and --tls-key must be provided together")
		}
		return loadCertificatePair(opts.CertFile, opts.KeyFile)
	}
	if opts.CertStore == nil {
		return tls.Certificate{}, errors.New("no server certificate: set a cert store or --tls-cert/--tls-key")
	}
	return opts.CertStore.Certificate(), nil
}

func loadCertificatePair(certFile, keyFile string) (tls.Certificate, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read tls cert: %w", err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read tls key: %w", err)
	}
	cert, err := tls.X509KeyPair(normalizePEM(certPEM, "CERTIFICATE"), normalizePEM(keyPEM, "PRIVATE KEY"))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load tls key pair: %w", err)
	}
	priv, ok := cert.PrivateKey.(*ecdsa.PrivateKey)
	if !ok || !isP256(priv.Public()) {
		return tls.Certificate{}, fmt.Errorf("%w: server private key", errNotP256)
	}
	if len(cert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(cert.Certificate[0]); err == nil {
			cert.Leaf = leaf
		}
	}
	return cert, nil
}

// normalizePEM wraps raw DER in a PEM block so DER and PEM inputs both work.
func normalizePEM(raw []byte, blockType string) []byte {
	if block, _ := pem.Decode(raw); block != nil {
		return raw
	}
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: raw})
}

func parsePrivateKey(keyDER []byte) (*ecdsa.PrivateKey, error) {
	raw := keyDER
	if block, _ := pem.Decode(raw); block != nil {
		raw = block.Bytes
	}
	key, err := x509.ParsePKCS8PrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("parse server key: %w", err)
	}
	priv, ok := key.(*ecdsa.PrivateKey)
	if !ok || !isP256(priv.Public()) {
		return nil, fmt.Errorf("%w: server private key", errNotP256)
	}
	return priv, nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generate serial number: %w", err)
	}
	return serial, nil
}

// ParseFingerprint normalizes an operator-provided fingerprint: it accepts
// the "sha256:" prefixed form and tolerates whitespace/case differences in
// the prefix.
func ParseFingerprint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("empty fingerprint")
	}
	if i := strings.IndexByte(s, ':'); i > 0 && strings.EqualFold(s[:i], "sha256") {
		s = s[i+1:]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("empty fingerprint")
	}
	return "sha256:" + s, nil
}
