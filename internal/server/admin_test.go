package server

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const adminTestPin = "sha256:test-admin-pin"

// newAdminTestServer wires a Server with auth enabled and a TLS config so the
// admin login (which refuses to run without TLS) works.
func newAdminTestServer(t *testing.T) (*Server, *AuthStore, string) {
	t.Helper()
	store, err := NewAuthStore(t.TempDir())
	require.NoError(t, err)
	s := &Server{
		Addr:      "127.0.0.1:18471",
		tlsPin:    adminTestPin,
		tlsCfg:    &tls.Config{MinVersion: tls.VersionTLS13},
		authStore: store,
		startedAt: time.Now(),
	}
	s.installHandler()
	return s, store, store.FirstToken().Token
}

func adminRequest(s *Server, method, path string, body any, cookie *http.Cookie, csrf bool) *httptest.ResponseRecorder {
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if csrf {
		req.Header.Set(adminCSRFHeader, adminCSRFValue)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func adminLogin(t *testing.T, s *Server, fingerprint, token string) *http.Cookie {
	t.Helper()
	rec := adminRequest(s, http.MethodPost, "/admin/api/login", map[string]string{
		"fingerprint": fingerprint,
		"token":       token,
	}, nil, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminCookieName {
			return c
		}
	}
	t.Fatal("login response must set the admin cookie")
	return nil
}

func TestAdminLoginRequiresTLS(t *testing.T) {
	store, err := NewAuthStore(t.TempDir())
	require.NoError(t, err)
	s := &Server{authStore: store, tlsPin: adminTestPin, startedAt: time.Now()}
	s.installHandler()

	rec := adminRequest(s, http.MethodPost, "/admin/api/login", map[string]string{
		"fingerprint": adminTestPin,
		"token":       store.FirstToken().Token,
	}, nil, false)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "TLS")
}

func TestAdminLoginVerifiesFingerprintAndToken(t *testing.T) {
	s, _, token := newAdminTestServer(t)

	rec := adminRequest(s, http.MethodPost, "/admin/api/login", map[string]string{
		"fingerprint": adminTestPin,
		"token":       "wrong",
	}, nil, false)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	rec = adminRequest(s, http.MethodPost, "/admin/api/login", map[string]string{
		"fingerprint": "sha256:someone-else",
		"token":       token,
	}, nil, false)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	cookie := adminLogin(t, s, adminTestPin, token)
	require.True(t, cookie.HttpOnly)
	require.Equal(t, http.SameSiteStrictMode, cookie.SameSite)

	// State is session-only.
	require.Equal(t, http.StatusUnauthorized, adminRequest(s, http.MethodGet, "/admin/api/state", nil, nil, false).Code)

	rec = adminRequest(s, http.MethodGet, "/admin/api/state", nil, cookie, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var state adminStateResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&state))
	require.Equal(t, adminTestPin, state.Server.Fingerprint)
	require.True(t, state.Server.TLS)
	require.Len(t, state.Tokens, 1)
	require.Equal(t, token, state.Tokens[0].Token)
	require.Contains(t, state.Tokens[0].Connection, "token="+token)
	require.Contains(t, state.Tokens[0].Connection, "fp="+adminTestPin)
}

func TestAdminTokenLifecycle(t *testing.T) {
	s, store, token := newAdminTestServer(t)
	cookie := adminLogin(t, s, adminTestPin, token)

	// Mutations require the CSRF header.
	rec := adminRequest(s, http.MethodPost, "/admin/api/tokens", map[string]string{"name": "laptop"}, cookie, false)
	require.Equal(t, http.StatusForbidden, rec.Code)

	rec = adminRequest(s, http.MethodPost, "/admin/api/tokens", map[string]string{"name": "laptop"}, cookie, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var created adminTokenView
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	require.Equal(t, "laptop", created.Name)
	require.NotEmpty(t, created.Token)
	_, ok := store.Verify(created.Token)
	require.True(t, ok)

	// Delete the new token: it stops verifying immediately.
	rec = adminRequest(s, http.MethodDelete, "/admin/api/tokens/"+created.ID, nil, cookie, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, ok = store.Verify(created.Token)
	require.False(t, ok)

	// The last remaining token cannot be deleted.
	last := store.FirstToken()
	rec = adminRequest(s, http.MethodDelete, "/admin/api/tokens/"+last.ID, nil, cookie, true)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	if _, ok := store.Verify(last.Token); !ok {
		t.Fatal("refused deletion must keep the token valid")
	}
}

func TestAdminSessionEndsWhenItsTokenIsDeleted(t *testing.T) {
	s, store, token := newAdminTestServer(t)
	cookie := adminLogin(t, s, adminTestPin, token)

	// Add a second token so the login token is not the last one.
	_, err := store.Add("second")
	require.NoError(t, err)

	loginTokenID := store.FirstToken().ID
	rec := adminRequest(s, http.MethodDelete, "/admin/api/tokens/"+loginTokenID, nil, cookie, true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = adminRequest(s, http.MethodGet, "/admin/api/state", nil, cookie, false)
	require.Equal(t, http.StatusUnauthorized, rec.Code, "sessions bound to a deleted token must be dropped")
}

func TestAdminStaticAssets(t *testing.T) {
	s, _, token := newAdminTestServer(t)
	cookie := adminLogin(t, s, adminTestPin, token)

	rec := adminRequest(s, http.MethodGet, "/admin/", nil, cookie, false)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "tigerAgent")

	rec = adminRequest(s, http.MethodGet, "/admin/admin.js", nil, cookie, false)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "admin/api/state")

	rec = adminRequest(s, http.MethodGet, "/admin", nil, nil, false)
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
}

func TestAdminLogout(t *testing.T) {
	s, _, token := newAdminTestServer(t)
	cookie := adminLogin(t, s, adminTestPin, token)

	rec := adminRequest(s, http.MethodPost, "/admin/api/logout", nil, cookie, true)
	require.Equal(t, http.StatusOK, rec.Code)

	rec = adminRequest(s, http.MethodGet, "/admin/api/state", nil, cookie, false)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}
