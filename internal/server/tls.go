package server

import (
	"crypto/ed25519"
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
//	server.key     Ed25519 private key, PKCS#8 DER, 0600
//	server.crt     self-signed certificate, DER, 0644
//	clients.json   paired client public keys (see clientauth.go)
//	pending.json   unpaired fingerprints seen recently (see clientauth.go)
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

// Client certificate rejection reasons. They surface in the TLS alert the
// client sees ("bad certificate") and in the server log, where the message
// carries the detail.
var (
	// ErrNoClientCert means the peer completed the handshake without a
	// client certificate.
	ErrNoClientCert = errors.New("client certificate required")
	// ErrClientKeyNotEd25519 means the certificate holds a non-Ed25519 key.
	ErrClientKeyNotEd25519 = errors.New("client certificate key is not ed25519")
	// ErrClientCertMissingEKU means the certificate lacks clientAuth EKU.
	ErrClientCertMissingEKU = errors.New("client certificate missing clientAuth extended key usage")
	// ErrClientNotPaired means the fingerprint is not in clients.json.
	ErrClientNotPaired = errors.New("client certificate not paired")
)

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

// CertStore owns the server's Ed25519 identity: key, self-signed
// certificate, and the resulting SPKI pin. It is safe for concurrent use.
type CertStore struct {
	dir          string
	validityDays int
	now          func() time.Time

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
			return cs.generate()
		}
		return nil
	default:
		return cs.generate()
	}
}

func (cs *CertStore) load(keyDER, certDER []byte) error {
	parsed, err := parseCertificateBytes(certDER)
	if err != nil {
		return err
	}
	if _, ok := parsed.PublicKey.(ed25519.PublicKey); !ok {
		return fmt.Errorf("%w: server certificate key", ErrClientKeyNotEd25519)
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
	_, priv, err := ed25519.GenerateKey(rand.Reader)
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

func (cs *CertStore) resignKey(priv ed25519.PrivateKey) error {
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("%w: server private key", ErrClientKeyNotEd25519)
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

func (cs *CertStore) createCertificate(pub ed25519.PublicKey, priv ed25519.PrivateKey) ([]byte, error) {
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

func (cs *CertStore) writeKey(priv ed25519.PrivateKey) error {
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
	// ClientAuth is "mtls" (default when empty) or "none".
	ClientAuth string
	// Clients is the paired-device whitelist. Required for "mtls".
	Clients *ClientStore
	// PairWindowAutoApprove lets an active pairing window accept unknown
	// devices instead of rejecting them (see ClientStore.OpenWindow).
	PairWindowAutoApprove bool
}

// ServerTLSConfig builds the server-side tls.Config: TLS 1.3 only, Ed25519
// certificate, optional Ed25519 client-certificate authentication with the
// paired-device whitelist as trust anchor.
func ServerTLSConfig(opts TLSOptions) (*tls.Config, error) {
	cert, err := resolveServerCertificate(opts)
	if err != nil {
		return nil, err
	}
	cfg := baseTLSConfig(cert)
	mode := opts.ClientAuth
	if mode == "" {
		mode = "mtls"
	}
	if mode == "none" {
		return cfg, nil
	}
	if opts.Clients == nil {
		return nil, errors.New("client authentication requires a client store")
	}
	// Session resumption skips VerifyPeerCertificate, so a revoked device
	// could keep reconnecting with an old ticket. Revocation must be
	// immediate, at the cost of one full 1-RTT handshake per connection.
	cfg.SessionTicketsDisabled = true
	cfg.ClientAuth = tls.RequireAnyClientCert
	cfg.VerifyPeerCertificate = clientVerifier(opts.Clients, "")
	// The verifier needs the peer address to honour a private-only pairing
	// window, but VerifyPeerCertificate has no connection handle. Hand each
	// connection its own config carrying the address captured here.
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		per := baseTLSConfig(cert)
		per.SessionTicketsDisabled = true
		per.ClientAuth = tls.RequireAnyClientCert
		per.VerifyPeerCertificate = clientVerifier(opts.Clients, peerAddr(hello))
		return per, nil
	}
	return cfg, nil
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

// peerAddr returns hello's remote address, or "" when it cannot be determined.
func peerAddr(hello *tls.ClientHelloInfo) string {
	if hello == nil || hello.Conn == nil || hello.Conn.RemoteAddr() == nil {
		return ""
	}
	return hello.Conn.RemoteAddr().String()
}

// clientVerifier returns the VerifyPeerCertificate callback for a single
// connection, bound to its peer address.
func clientVerifier(clients *ClientStore, remoteAddr string) func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return ErrNoClientCert
		}
		cert, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return fmt.Errorf("parse client certificate: %w", err)
		}
		if _, ok := cert.PublicKey.(ed25519.PublicKey); !ok {
			return ErrClientKeyNotEd25519
		}
		if !hasClientAuthEKU(cert) {
			return ErrClientCertMissingEKU
		}
		fp := SPKIFingerprint(cert)
		if clients.IsPaired(fp) {
			return nil
		}
		if clients.tryPairWindow(fp, remoteAddr) {
			return nil
		}
		// Remember who tried, so `tigerAgent clients` can show a pending
		// fingerprint the operator can approve.
		clients.RecordPending(fp, remoteAddr)
		return fmt.Errorf("%w: %s", ErrClientNotPaired, fp)
	}
}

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
	if _, ok := cert.PrivateKey.(ed25519.PrivateKey); !ok {
		return tls.Certificate{}, fmt.Errorf("%w: server private key", ErrClientKeyNotEd25519)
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

func parsePrivateKey(keyDER []byte) (ed25519.PrivateKey, error) {
	raw := keyDER
	if block, _ := pem.Decode(raw); block != nil {
		raw = block.Bytes
	}
	key, err := x509.ParsePKCS8PrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("parse server key: %w", err)
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%w: server private key", ErrClientKeyNotEd25519)
	}
	return priv, nil
}

func hasClientAuthEKU(cert *x509.Certificate) bool {
	for _, eku := range cert.ExtKeyUsage {
		if eku == x509.ExtKeyUsageClientAuth {
			return true
		}
	}
	return false
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generate serial number: %w", err)
	}
	return serial, nil
}

// GenerateDeviceCertificate mints a self-signed clientAuth certificate for the
// given Ed25519 key. Clients generate their own identity; the server only
// needs it in tests and for `pair --export-client`.
func GenerateDeviceCertificate(priv ed25519.PrivateKey, commonName string, validityDays int) ([]byte, error) {
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("%w: device private key", ErrClientKeyNotEd25519)
	}
	if validityDays <= 0 {
		validityDays = DefaultCertValidityDays
	}
	if commonName == "" {
		commonName = "tigerAgent-client"
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(0, 0, validityDays),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	return x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
}

// GenerateDeviceCertFromKeyPKCS8 re-signs a clientAuth certificate for an
// existing PKCS#8 Ed25519 key, keeping the device fingerprint stable.
func GenerateDeviceCertFromKeyPKCS8(keyPKCS8 []byte, commonName string) ([]byte, error) {
	priv, err := parsePrivateKey(keyPKCS8)
	if err != nil {
		return nil, err
	}
	return GenerateDeviceCertificate(priv, commonName, DefaultCertValidityDays)
}

// NewDeviceIdentity creates an Ed25519 key pair and matching clientAuth
// certificate. Returned key is PKCS#8 DER.
func NewDeviceIdentity(commonName string) (keyPKCS8 []byte, certDER []byte, err error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	keyPKCS8, err = x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, err
	}
	certDER, err = GenerateDeviceCertificate(priv, commonName, DefaultCertValidityDays)
	if err != nil {
		return nil, nil, err
	}
	return keyPKCS8, certDER, nil
}

// ClientCertificateFromDER builds a tls.Certificate from a PKCS#8 key and a
// DER (or PEM) client certificate.
func ClientCertificateFromDER(keyPKCS8, certDER []byte) (tls.Certificate, error) {
	priv, err := parsePrivateKey(keyPKCS8)
	if err != nil {
		return tls.Certificate{}, err
	}
	der := certDER
	if block, _ := pem.Decode(der); block != nil {
		der = block.Bytes
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("parse client certificate: %w", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: leaf}, nil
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
