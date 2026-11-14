package server

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/version"
)

// adminAssetsFS embeds the browser UI served at /admin/.
//
//go:embed adminui
var adminAssetsFS embed.FS

const (
	adminCookieName = "tiger_admin"
	adminSessionTTL = 8 * time.Hour
	// adminCSRFHeader must be present on mutating requests: the browser UI
	// sends it, a cross-site form post cannot.
	adminCSRFHeader = "X-Requested-With"
	adminCSRFValue  = "tigerAgent-admin"
	// adminMaxFailures caps failed logins per client IP per minute.
	adminMaxFailures = 8
	// adminFailureDelay slows online guessing without affecting the happy
	// path.
	adminFailureDelay = 150 * time.Millisecond
)

type adminSession struct {
	tokenID string
	expires time.Time
}

type adminServerView struct {
	Addr              string `json:"addr"`
	Fingerprint       string `json:"fingerprint"`
	Version           string `json:"version"`
	TLS               bool   `json:"tls"`
	UptimeSeconds     int64  `json:"uptime_seconds"`
	ActiveConnections int    `json:"active_connections"`
	AdminURL          string `json:"admin_url"`
}

type adminTokenView struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Token             string `json:"token"`
	CreatedAt         string `json:"created_at"`
	LastSeen          string `json:"last_seen"`
	LastAddr          string `json:"last_addr"`
	ActiveConnections int    `json:"active_connections"`
	Connection        string `json:"connection"`
}

type adminStateResponse struct {
	Server adminServerView  `json:"server"`
	Tokens []adminTokenView `json:"tokens"`
}

func (s *Server) adminAssets() http.Handler {
	sub, err := fs.Sub(adminAssetsFS, "adminui")
	if err != nil {
		return http.NotFoundHandler()
	}
	// No directory listing: the embedded tree only contains the three files
	// the UI needs.
	return http.FileServerFS(sub)
}

// handleAdminIndex redirects /admin to /admin/ so relative asset paths work.
func (s *Server) handleAdminIndex(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/admin/", http.StatusTemporaryRedirect)
}

type adminLoginRequest struct {
	Fingerprint string `json:"fingerprint"`
	Token       string `json:"token"`
}

// handleAdminLogin verifies two factors:
//
//   - the server fingerprint, so the operator confirms they are talking to
//     the right server;
//   - any currently valid bearer token.
//
// The fingerprint alone is not a secret (GET /v1/tls/info is anonymous), so
// it cannot be the only gate: that would let any reachable host read every
// token. TLS is required for the same reason (the cookie and the token must
// not travel in plaintext).
func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if !s.TLSEnabled() {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{
			"error": "管理界面需要 TLS：请用 --host tcp://… 启动服务端（不要关闭 TLS）",
		})
		return
	}
	if !s.allowAdminAttempt(r) {
		writeAdminJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": "尝试过于频繁，请稍后再试",
		})
		return
	}

	var req adminLoginRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	if err := dec.Decode(&req); err != nil {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式无效"})
		return
	}

	fp, err := ParseFingerprint(req.Fingerprint)
	if err != nil || subtle.ConstantTimeCompare([]byte(fp), []byte(s.tlsPin)) != 1 {
		s.recordAdminFailure(r)
		time.Sleep(adminFailureDelay)
		writeAdminJSON(w, http.StatusUnauthorized, map[string]string{"error": "服务端指纹不正确"})
		return
	}
	if s.authStore == nil {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "token 认证未启用"})
		return
	}
	rec, ok := s.authStore.Verify(strings.TrimSpace(req.Token))
	if !ok {
		s.recordAdminFailure(r)
		time.Sleep(adminFailureDelay)
		writeAdminJSON(w, http.StatusUnauthorized, map[string]string{"error": "token 不正确或已被删除"})
		return
	}

	sid, err := newAdminSessionID()
	if err != nil {
		writeAdminJSON(w, http.StatusInternalServerError, map[string]string{"error": "会话创建失败"})
		return
	}
	expires := time.Now().Add(adminSessionTTL)
	s.adminMu.Lock()
	if s.adminSessions == nil {
		s.adminSessions = map[string]adminSession{}
	}
	// Opportunistically drop expired sessions so the table cannot grow
	// without bound.
	for other, sess := range s.adminSessions {
		if time.Now().After(sess.expires) {
			delete(s.adminSessions, other)
		}
	}
	s.adminSessions[sid] = adminSession{tokenID: rec.ID, expires: expires}
	s.adminMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
		Expires:  expires,
		MaxAge:   int(adminSessionTTL / time.Second),
	})
	writeAdminJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(adminCookieName); err == nil {
		s.adminMu.Lock()
		delete(s.adminSessions, c.Value)
		s.adminMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	writeAdminJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// adminSessionFor returns the live session bound to the request cookie.
func (s *Server) adminSessionFor(r *http.Request) (adminSession, bool) {
	cookie, err := r.Cookie(adminCookieName)
	if err != nil || cookie.Value == "" {
		return adminSession{}, false
	}
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	sess, ok := s.adminSessions[cookie.Value]
	if !ok {
		return adminSession{}, false
	}
	if time.Now().After(sess.expires) || s.authStore == nil || !s.authStore.HasID(sess.tokenID) {
		delete(s.adminSessions, cookie.Value)
		return adminSession{}, false
	}
	return sess, true
}

func (s *Server) handleAdminState(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.adminSessionFor(r); !ok {
		writeAdminJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
		return
	}
	writeAdminJSON(w, http.StatusOK, s.adminState(r))
}

func (s *Server) adminState(r *http.Request) adminStateResponse {
	host := r.Host
	scheme := "https"
	if !s.TLSEnabled() {
		scheme = "http"
	}
	out := adminStateResponse{
		Server: adminServerView{
			Addr:              s.Addr,
			Fingerprint:       s.tlsPin,
			Version:           version.Version,
			TLS:               s.TLSEnabled(),
			UptimeSeconds:     int64(time.Since(s.startedAt).Seconds()),
			ActiveConnections: s.authStore.TotalActiveConnections(),
			AdminURL:          scheme + "://" + host + "/admin/",
		},
		Tokens: []adminTokenView{},
	}
	for _, tk := range s.authStore.Tokens() {
		out.Tokens = append(out.Tokens, adminTokenView{
			ID:                tk.ID,
			Name:              tk.Name,
			Token:             tk.Token,
			CreatedAt:         formatAdminTime(tk.CreatedAt),
			LastSeen:          formatAdminTime(tk.LastSeen),
			LastAddr:          tk.LastAddr,
			ActiveConnections: s.authStore.ActiveConnections(tk.ID),
			Connection:        ConnectionString(host, s.tlsPin, tk.Token),
		})
	}
	return out
}

func (s *Server) handleAdminCreateToken(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.adminSessionFor(r); !ok {
		writeAdminJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
		return
	}
	if !requireAdminCSRF(w, r) {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式无效"})
		return
	}
	rec, err := s.authStore.Add(req.Name)
	if err != nil {
		writeAdminJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeAdminJSON(w, http.StatusOK, adminTokenView{
		ID:         rec.ID,
		Name:       rec.Name,
		Token:      rec.Token,
		CreatedAt:  formatAdminTime(rec.CreatedAt),
		Connection: ConnectionString(r.Host, s.tlsPin, rec.Token),
	})
}

func (s *Server) handleAdminDeleteToken(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.adminSessionFor(r); !ok {
		writeAdminJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
		return
	}
	if !requireAdminCSRF(w, r) {
		return
	}
	removed, err := s.authStore.Delete(r.PathValue("id"))
	if err != nil {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Drop admin sessions that logged in with the deleted token.
	s.adminMu.Lock()
	for sid, sess := range s.adminSessions {
		if sess.tokenID == removed.ID {
			delete(s.adminSessions, sid)
		}
	}
	s.adminMu.Unlock()
	writeAdminJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// allowAdminAttempt implements a per-IP failure cap.
func (s *Server) allowAdminAttempt(r *http.Request) bool {
	ip := clientIP(r)
	now := time.Now()
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	if s.adminFails == nil {
		s.adminFails = map[string][]time.Time{}
	}
	kept := s.adminFails[ip][:0]
	for _, ts := range s.adminFails[ip] {
		if now.Sub(ts) < time.Minute {
			kept = append(kept, ts)
		}
	}
	s.adminFails[ip] = kept
	return len(kept) < adminMaxFailures
}

func (s *Server) recordAdminFailure(r *http.Request) {
	ip := clientIP(r)
	s.adminMu.Lock()
	if s.adminFails == nil {
		s.adminFails = map[string][]time.Time{}
	}
	s.adminFails[ip] = append(s.adminFails[ip], time.Now())
	s.adminMu.Unlock()
}

// requireAdminCSRF rejects mutating requests that a cross-site page could
// forge: a custom header plus a same-origin check.
func requireAdminCSRF(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get(adminCSRFHeader) != adminCSRFValue {
		writeAdminJSON(w, http.StatusForbidden, map[string]string{"error": "缺少 CSRF 头"})
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			writeAdminJSON(w, http.StatusForbidden, map[string]string{"error": "跨站请求被拒绝"})
			return false
		}
	}
	return true
}

func writeAdminJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newAdminSessionID() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate admin session id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func formatAdminTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// clientIP strips the port from RemoteAddr.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
