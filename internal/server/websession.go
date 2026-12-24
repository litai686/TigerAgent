package server

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/version"
)

const (
	webCookieName = "tiger_web"
	webSessionTTL = 365 * 24 * time.Hour
	webCSRFHeader = "X-Requested-With"
	webCSRFValue  = "tigerAgent-web"
	// webMaxFailures caps failed logins per client IP per minute.
	webMaxFailures = 8
	// webFailureDelay slows online guessing without affecting the happy path.
	webFailureDelay = 150 * time.Millisecond
)

type webSession struct {
	tokenID string
	expires time.Time
}

type webSessionView struct {
	Authenticated bool   `json:"authenticated"`
	TokenID       string `json:"token_id,omitempty"`
	TokenName     string `json:"token_name,omitempty"`
	ExpiresAt     string `json:"expires_at,omitempty"`
	Version       string `json:"version,omitempty"`
}

type webLoginRequest struct {
	Token string `json:"token"`
}

// webSessionFor returns the live browser session bound to the request cookie.
func (s *Server) webSessionFor(r *http.Request) (webSession, bool) {
	cookie, err := r.Cookie(webCookieName)
	if err != nil || cookie.Value == "" {
		return webSession{}, false
	}
	s.webMu.Lock()
	defer s.webMu.Unlock()
	sess, ok := s.webSessions[cookie.Value]
	if !ok {
		return webSession{}, false
	}
	if time.Now().After(sess.expires) || s.authStore == nil || !s.authStore.HasID(sess.tokenID) {
		delete(s.webSessions, cookie.Value)
		return webSession{}, false
	}
	return sess, true
}

func (s *Server) hasWebSession(r *http.Request) bool {
	_, ok := s.webSessionFor(r)
	return ok
}

func (s *Server) setWebCookie(w http.ResponseWriter, sid string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     webCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		Secure:   false,
		SameSite: http.SameSiteStrictMode,
		Expires:  expires,
		MaxAge:   int(webSessionTTL / time.Second),
	})
}

func (s *Server) clearWebCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     webCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   false,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

// requireWebCSRF rejects cookie-authenticated mutations a cross-site page
// could forge. Login uses the same check even though no cookie exists yet:
// the custom header cannot be sent by a cross-origin form.
func requireWebCSRF(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get(webCSRFHeader) != webCSRFValue {
		writeWebJSON(w, http.StatusForbidden, map[string]string{"error": "缺少 CSRF 头"})
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			writeWebJSON(w, http.StatusForbidden, map[string]string{"error": "跨站请求被拒绝"})
			return false
		}
	}
	return true
}

func (s *Server) handleWebLogin(w http.ResponseWriter, r *http.Request) {
	if !requireWebCSRF(w, r) {
		return
	}
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		writeWebJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式无效"})
		return
	}
	if !s.allowWebAttempt(r) {
		writeWebJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": "尝试过于频繁，请稍后再试",
		})
		return
	}

	var req webLoginRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	if err := dec.Decode(&req); err != nil {
		writeWebJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式无效"})
		return
	}
	if s.authStore == nil {
		writeWebJSON(w, http.StatusBadRequest, map[string]string{"error": "token 认证未启用"})
		return
	}
	rec, ok := s.authStore.Verify(strings.TrimSpace(req.Token))
	if !ok {
		s.recordWebFailure(r)
		time.Sleep(webFailureDelay)
		writeWebJSON(w, http.StatusUnauthorized, map[string]string{"error": "token 不正确或已被删除"})
		return
	}

	sid, err := newWebSessionID()
	if err != nil {
		writeWebJSON(w, http.StatusInternalServerError, map[string]string{"error": "会话创建失败"})
		return
	}
	expires := time.Now().Add(webSessionTTL)
	s.webMu.Lock()
	if s.webSessions == nil {
		s.webSessions = map[string]webSession{}
	}
	for other, sess := range s.webSessions {
		if time.Now().After(sess.expires) {
			delete(s.webSessions, other)
		}
	}
	s.webSessions[sid] = webSession{tokenID: rec.ID, expires: expires}
	s.webMu.Unlock()

	s.setWebCookie(w, sid, expires)
	writeWebJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"token":      map[string]string{"id": rec.ID, "name": rec.Name},
		"expires_at": expires.UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleWebSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.webSessionFor(r)
	if !ok {
		writeWebJSON(w, http.StatusUnauthorized, webSessionView{Authenticated: false})
		return
	}
	rec, ok := s.authStore.ByID(sess.tokenID)
	view := webSessionView{
		Authenticated: true,
		TokenID:       sess.tokenID,
		ExpiresAt:     sess.expires.UTC().Format(time.RFC3339),
		Version:       version.Version,
	}
	if ok {
		view.TokenName = rec.Name
	}
	writeWebJSON(w, http.StatusOK, view)
}

func (s *Server) handleWebLogout(w http.ResponseWriter, r *http.Request) {
	if !requireWebCSRF(w, r) {
		return
	}
	if cookie, err := r.Cookie(webCookieName); err == nil {
		s.webMu.Lock()
		delete(s.webSessions, cookie.Value)
		s.webMu.Unlock()
	}
	s.clearWebCookie(w)
	writeWebJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// allowWebAttempt implements a per-IP failure cap.
func (s *Server) allowWebAttempt(r *http.Request) bool {
	ip := clientIP(r)
	now := time.Now()
	s.webMu.Lock()
	defer s.webMu.Unlock()
	if s.webFails == nil {
		s.webFails = map[string][]time.Time{}
	}
	kept := s.webFails[ip][:0]
	for _, ts := range s.webFails[ip] {
		if now.Sub(ts) < time.Minute {
			kept = append(kept, ts)
		}
	}
	s.webFails[ip] = kept
	return len(kept) < webMaxFailures
}

func (s *Server) recordWebFailure(r *http.Request) {
	ip := clientIP(r)
	s.webMu.Lock()
	if s.webFails == nil {
		s.webFails = map[string][]time.Time{}
	}
	s.webFails[ip] = append(s.webFails[ip], time.Now())
	s.webMu.Unlock()
}

func writeWebJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newWebSessionID() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate web session id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// clientIP strips the port from RemoteAddr.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
