package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWebAssetsServeIndexAndNoDirectoryListing(t *testing.T) {
	s := &Server{}
	if err := s.EnableWebUI(); err != nil {
		t.Fatalf("EnableWebUI: %v", err)
	}

	index := httptest.NewRecorder()
	s.handleWebAsset(index, httptest.NewRequest(http.MethodGet, "/", nil))
	if index.Code != http.StatusOK {
		t.Fatalf("index status = %d", index.Code)
	}
	if got := index.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("index content type = %q", got)
	}
	if got := index.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("index cache = %q", got)
	}
	if index.Header().Get("ETag") == "" {
		t.Fatal("index missing etag")
	}

	script := httptest.NewRecorder()
	s.handleWebAsset(script, httptest.NewRequest(http.MethodGet, "/platform/web-ipc.js", nil))
	if script.Code != http.StatusOK {
		t.Fatalf("script status = %d", script.Code)
	}
	if got := script.Header().Get("Content-Type"); got != "text/javascript; charset=utf-8" {
		t.Fatalf("script content type = %q", got)
	}

	dir := httptest.NewRecorder()
	s.handleWebAsset(dir, httptest.NewRequest(http.MethodGet, "/views/", nil))
	if dir.Code != http.StatusNotFound {
		t.Fatalf("directory status = %d", dir.Code)
	}
}

func newWebAuthServer(t *testing.T) (*Server, string, TokenRecord) {
	t.Helper()
	store, err := NewAuthStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuthStore: %v", err)
	}
	token := store.FirstToken()
	s := &Server{
		authStore:   store,
		webSessions: map[string]webSession{},
	}
	const sid = "session-id"
	s.webSessions[sid] = webSession{tokenID: token.ID, expires: time.Now().Add(time.Hour)}
	return s, sid, token
}

func TestAuthHandlerAcceptsWebCookie(t *testing.T) {
	s, sid, _ := newWebAuthServer(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	req := httptest.NewRequest(http.MethodGet, "/v1/workspaces", nil)
	req.AddCookie(&http.Cookie{Name: webCookieName, Value: sid})
	rec := httptest.NewRecorder()
	s.authHandler(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("cookie GET status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/workspaces", nil)
	req.AddCookie(&http.Cookie{Name: webCookieName, Value: sid})
	rec = httptest.NewRecorder()
	s.authHandler(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cookie POST without csrf status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/workspaces", nil)
	req.AddCookie(&http.Cookie{Name: webCookieName, Value: sid})
	req.Header.Set(webCSRFHeader, webCSRFValue)
	rec = httptest.NewRecorder()
	s.authHandler(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("cookie POST with csrf status = %d", rec.Code)
	}
}

func TestAuthHandlerRejectsBearerToken(t *testing.T) {
	s, _, token := newWebAuthServer(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	req := httptest.NewRequest(http.MethodGet, "/v1/workspaces", nil)
	req.Header.Set("Authorization", "Bearer "+token.Token)
	rec := httptest.NewRecorder()
	s.authHandler(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bearer status = %d, want 401", rec.Code)
	}
}

func TestAuthHandlerPublicWebPaths(t *testing.T) {
	for _, path := range []string{"/", "/app", "/app/", "/app/platform/web-ipc.js", "/favicon.ico", "/web/api/login", "/v1/health", "/v1/version"} {
		if !isPublicPath(path) {
			t.Fatalf("expected public: %s", path)
		}
	}
	for _, path := range []string{"/v1/workspaces", "/web/api/session", "/web/api/logout"} {
		if isPublicPath(path) {
			t.Fatalf("expected protected: %s", path)
		}
	}
}

// TestAuthHandlerAnonymousHealth verifies the liveness probes documented as
// unauthenticated in docs/server-api.md reach the router without a cookie, so
// a reverse proxy can gate forwarding on the 200 response.
func TestAuthHandlerAnonymousHealth(t *testing.T) {
	s, _, _ := newWebAuthServer(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, path := range []string{"/v1/health", "/v1/version"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		s.authHandler(next).ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s without cookie status = %d, want 204", path, rec.Code)
		}
	}
}

func TestWebLoginCreatesCookieSession(t *testing.T) {
	store, err := NewAuthStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuthStore: %v", err)
	}
	token := store.FirstToken()
	s := &Server{
		authStore:   store,
		webSessions: map[string]webSession{},
	}
	body := `{"token":"` + token.Token + `"}`
	req := httptest.NewRequest(http.MethodPost, "/web/api/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(webCSRFHeader, webCSRFValue)
	rec := httptest.NewRecorder()
	s.handleWebLogin(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d body=%s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != webCookieName || !cookies[0].HttpOnly || cookies[0].Secure {
		t.Fatalf("unexpected cookies: %+v", cookies)
	}
	s.webMu.Lock()
	count := len(s.webSessions)
	s.webMu.Unlock()
	if count != 1 {
		t.Fatalf("session count = %d", count)
	}
}
