package server

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"
)

type connTrackCtxKey struct{}

// connTrack remembers the device identity behind a live connection so a
// revocation can close it. The fingerprint is filled in on the first request,
// because ConnContext runs before the TLS handshake completes.
type connTrack struct {
	conn net.Conn

	mu   sync.Mutex
	fp   string
	addr string
}

func (t *connTrack) setFingerprint(fp, addr string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fp == "" {
		t.fp = fp
	}
	if addr != "" {
		t.addr = addr
	}
}

func (t *connTrack) fingerprint() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fp
}

func (s *Server) connContext(ctx context.Context, c net.Conn) context.Context {
	if s.tlsCfg == nil {
		return ctx
	}
	track := &connTrack{conn: c, addr: c.RemoteAddr().String()}
	s.connMu.Lock()
	if s.conns == nil {
		s.conns = make(map[net.Conn]*connTrack)
	}
	s.conns[c] = track
	s.connMu.Unlock()
	return context.WithValue(ctx, connTrackCtxKey{}, track)
}

func (s *Server) connState(c net.Conn, state http.ConnState) {
	switch state {
	case http.StateClosed, http.StateHijacked:
		s.connMu.Lock()
		delete(s.conns, c)
		s.connMu.Unlock()
	}
}

func connTrackFrom(ctx context.Context) *connTrack {
	track, _ := ctx.Value(connTrackCtxKey{}).(*connTrack)
	return track
}

// identityHandler records the client certificate fingerprint from a TLS
// handshake into the connection registry and refreshes last_seen. Running
// before the body limit means even rejected oversized requests identify the
// device in the logs.
func (s *Server) identityHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			fp := SPKIFingerprint(r.TLS.PeerCertificates[0])
			if track := connTrackFrom(r.Context()); track != nil {
				track.setFingerprint(fp, r.RemoteAddr)
			}
			if s.clientStore != nil {
				s.clientStore.Touch(fp, r.RemoteAddr)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// clientFingerprint returns the fingerprint of the request's client
// certificate, or "" when the connection is plaintext or unauthenticated.
func clientFingerprint(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	return SPKIFingerprint(r.TLS.PeerCertificates[0])
}

// DropConnections closes every live connection whose client fingerprint
// matches fp and reports how many were closed. Used by revocation: a device
// removed from clients.json must not keep an established SSE stream.
func (s *Server) DropConnections(fp string) int {
	if fp == "" {
		return 0
	}
	s.connMu.Lock()
	var victims []net.Conn
	for conn, track := range s.conns {
		if track.fingerprint() == fp {
			victims = append(victims, conn)
		}
	}
	s.connMu.Unlock()
	for _, conn := range victims {
		conn.Close()
	}
	return len(victims)
}

// startRevocationWatcher polls clients.json so `tigerAgent pair --revoke`
// executed in another process takes effect on live connections too. Session
// tickets are disabled under mTLS (see ServerTLSConfig), so a closed
// connection cannot be resumed without re-verifying the certificate.
func (s *Server) startRevocationWatcher() {
	if s.clientStore == nil || s.tlsCfg == nil {
		return
	}
	s.watchMu.Lock()
	if s.watchOff != nil {
		s.watchMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.watchOff = cancel
	s.watchMu.Unlock()
	go s.clientStore.Watch(ctx, 2*time.Second, func(fp string) {
		if closed := s.DropConnections(fp); closed > 0 && s.logger != nil {
			s.logger.Info("Dropped connections for revoked client", "client", fp, "connections", closed)
		}
	})
}

func (s *Server) stopRevocationWatcher() {
	s.watchMu.Lock()
	cancel := s.watchOff
	s.watchOff = nil
	s.watchMu.Unlock()
	if cancel != nil {
		cancel()
	}
}
