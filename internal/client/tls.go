package client

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/server"
)

// Transport-security failures a caller must distinguish from ordinary
// connectivity problems. Match them with errors.Is.
var (
	// ErrFingerprintMismatch means the server presented a certificate whose
	// SPKI does not match the pin we stored. Never fall back to plaintext or
	// auto-accept the new key: this is either a rebuild/reinstall or a MITM.
	ErrFingerprintMismatch = errors.New("server fingerprint mismatch")
	// ErrNoServerCert means the server completed the handshake without a
	// certificate.
	ErrNoServerCert = errors.New("server presented no certificate")
	// ErrClientNotPaired means the server rejected our client certificate: the
	// device is not in clients.json (or was revoked). The user must approve
	// this device's fingerprint on the server.
	ErrClientNotPaired = errors.New("client certificate not paired")
	// ErrServerRequiresTLS means we reached a TLS server with a plaintext
	// request (or an old client).
	ErrServerRequiresTLS = errors.New("server requires TLS")
)

// TLSConfig describes how to authenticate to a tcp:// server: pin the
// server's SPKI and present this device's Ed25519 client certificate.
type TLSConfig struct {
	// Pin is the server SPKI fingerprint ("sha256:..."), obtained out of band
	// (`tigerAgent --print-fingerprint`, `pair --qr`, or the server log).
	Pin string
	// DeviceKeyPKCS8 and DeviceCertDER are this device's identity.
	DeviceKeyPKCS8 []byte
	DeviceCertDER  []byte
	// ServerName is the SNI to send. Defaults to server.ServerSNI.
	ServerName string
}

// EnableTLS switches the client to TLS 1.3 with Ed25519 mutual
// authentication. It must be called before the first request.
func (c *Client) EnableTLS(cfg TLSConfig) error {
	if strings.TrimSpace(cfg.Pin) == "" {
		return errors.New("tls: server fingerprint is required")
	}
	pin, err := server.ParseFingerprint(cfg.Pin)
	if err != nil {
		return fmt.Errorf("tls: %w", err)
	}
	if len(cfg.DeviceKeyPKCS8) == 0 || len(cfg.DeviceCertDER) == 0 {
		return errors.New("tls: device key and certificate are required")
	}
	cert, err := server.ClientCertificateFromDER(cfg.DeviceKeyPKCS8, cfg.DeviceCertDER)
	if err != nil {
		return fmt.Errorf("tls: load device certificate: %w", err)
	}
	sni := cfg.ServerName
	if sni == "" {
		sni = server.ServerSNI
	}

	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
		ServerName:   sni,
		Certificates: []tls.Certificate{cert},
		// Self-signed servers are not in the system trust store; identity is
		// established by the SPKI pin below.
		InsecureSkipVerify: true, //nolint:gosec // pin check in VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return ErrNoServerCert
			}
			got := server.SPKIFingerprint(cs.PeerCertificates[0])
			if subtle.ConstantTimeCompare([]byte(got), []byte(pin)) != 1 {
				return fmt.Errorf("%w: got %s want %s", ErrFingerprintMismatch, got, pin)
			}
			return nil
		},
	}

	tr, ok := c.h.Transport.(*http.Transport)
	if !ok {
		return errors.New("tls: unexpected HTTP transport type")
	}
	tr.TLSClientConfig = tlsCfg
	dialTLS := func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := c.dialer(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(raw, tlsCfg)
		handshakeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := conn.HandshakeContext(handshakeCtx); err != nil {
			raw.Close()
			return nil, classifyTLSError(err)
		}
		return conn, nil
	}
	// Requests are sent to DummyHost with the "http" scheme (the transport is
	// only a carrier), so the TLS handshake has to live in DialContext; the
	// DialTLSContext copy covers callers that use an https URL.
	tr.DialContext = dialTLS
	tr.DialTLSContext = dialTLS
	c.h.Transport = tr
	return nil
}

// classifyTLSError maps Go TLS errors onto the sentinels callers act on.
// The server returns a generic "bad certificate" alert for every client
// rejection reason, so the only safe interpretation is "not paired (yet)".
func classifyTLSError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrFingerprintMismatch) || errors.Is(err, ErrNoServerCert) {
		return err
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "fingerprint mismatch"):
		return fmt.Errorf("%w: %v", ErrFingerprintMismatch, err)
	case strings.Contains(msg, "bad certificate"):
		return fmt.Errorf("%w: %v", ErrClientNotPaired, err)
	case strings.Contains(msg, "protocol version"):
		return fmt.Errorf("server does not support TLS 1.3: %w", err)
	case strings.Contains(msg, "first record does not look like a tls handshake"):
		return fmt.Errorf("%w: %v", ErrServerRequiresTLS, err)
	}
	return err
}

// Device is this client's long-lived identity: an Ed25519 key plus a
// self-signed clientAuth certificate. The fingerprint is what an operator
// approves on the server.
type Device struct {
	KeyPKCS8    []byte
	CertDER     []byte
	Fingerprint string
}

// DevicePaths returns the files backing a device identity in dir.
func DevicePaths(dir string) (keyPath, certPath string) {
	return filepath.Join(dir, "device.key"), filepath.Join(dir, "device.crt")
}

// LoadOrCreateDevice loads the identity in dir, creating it when missing and
// repairing a missing certificate from an intact key (the fingerprint, and
// therefore the pairing, survives).
func LoadOrCreateDevice(dir, name string) (*Device, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create device dir: %w", err)
	}
	keyPath, certPath := DevicePaths(dir)
	keyPKCS8, keyErr := os.ReadFile(keyPath)
	certDER, certErr := os.ReadFile(certPath)

	if keyErr == nil {
		dev, err := deviceFromKey(keyPKCS8, certDER, certErr == nil, name)
		if err == nil {
			if certErr != nil {
				if writeErr := os.WriteFile(certPath, dev.CertDER, 0o644); writeErr != nil {
					return nil, fmt.Errorf("write device certificate: %w", writeErr)
				}
			}
			return dev, nil
		}
		// Corrupt key: fall through and mint a new identity.
	}

	keyPKCS8, certDER, err := server.NewDeviceIdentity(name)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, keyPKCS8, 0o600); err != nil {
		return nil, fmt.Errorf("write device key: %w", err)
	}
	_ = os.Chmod(keyPath, 0o600)
	if err := os.WriteFile(certPath, certDER, 0o644); err != nil {
		return nil, fmt.Errorf("write device certificate: %w", err)
	}
	return deviceFromKey(keyPKCS8, certDER, true, name)
}

func deviceFromKey(keyPKCS8, certDER []byte, haveCert bool, name string) (*Device, error) {
	if !haveCert {
		cert, err := server.GenerateDeviceCertFromKeyPKCS8(keyPKCS8, name)
		if err != nil {
			return nil, err
		}
		certDER = cert
	}
	tlsCert, err := server.ClientCertificateFromDER(keyPKCS8, certDER)
	if err != nil {
		return nil, err
	}
	return &Device{
		KeyPKCS8:    keyPKCS8,
		CertDER:     certDER,
		Fingerprint: server.SPKIFingerprint(tlsCert.Leaf),
	}, nil
}
