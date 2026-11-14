package client

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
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
	// ErrUnauthorized means the server rejected the request because the
	// bearer token is missing or wrong (HTTP 401).
	ErrUnauthorized = errors.New("unauthorized: missing or invalid token")
	// ErrServerRequiresTLS means we reached a TLS server with a plaintext
	// request (or an old client).
	ErrServerRequiresTLS = errors.New("server requires TLS")
)

// TLSConfig describes how to connect to a tcp:// server: pin the server's
// SPKI and present the bearer token the server printed in its connection
// string. TLS provides confidentiality, integrity and replay protection; the
// token only proves who is calling.
type TLSConfig struct {
	// Pin is the server SPKI fingerprint ("sha256:..."), taken from the
	// connection string (`tigerAgent --print-connection`) or the server log.
	Pin string
	// Token is the bearer credential from the same connection string. Empty
	// means the server does not enforce authentication.
	Token string
	// ServerName is the SNI to send. Defaults to server.ServerSNI.
	ServerName string
}

// EnableTLS switches the client to TLS 1.3 with SPKI pinning and installs the
// bearer token. It must be called before the first request.
func (c *Client) EnableTLS(cfg TLSConfig) error {
	if strings.TrimSpace(cfg.Pin) == "" {
		return errors.New("tls: server fingerprint is required")
	}
	pin, err := server.ParseFingerprint(cfg.Pin)
	if err != nil {
		return fmt.Errorf("tls: %w", err)
	}
	sni := cfg.ServerName
	if sni == "" {
		sni = server.ServerSNI
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		ServerName: sni,
		// Self-signed servers are not in the system trust store; identity is
		// established by the SPKI pin below. This is server-only
		// authentication: clients authenticate with the bearer token.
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
	c.token = strings.TrimSpace(cfg.Token)
	return nil
}

// SetToken installs the bearer token without changing the transport. TLS
// deployments normally pass Token to EnableTLS instead; this exists for
// plaintext tcp/unix callers.
func (c *Client) SetToken(token string) {
	c.token = strings.TrimSpace(token)
}

// classifyTLSError maps Go TLS errors onto the sentinels callers act on.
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
	case strings.Contains(msg, "protocol version"):
		return fmt.Errorf("server does not support TLS 1.3: %w", err)
	case strings.Contains(msg, "first record does not look like a tls handshake"):
		return fmt.Errorf("%w: %v", ErrServerRequiresTLS, err)
	}
	return err
}
