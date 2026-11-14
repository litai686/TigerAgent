package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// TokensFile stores every issued bearer token inside the TLS directory.
	// Tokens are kept verbatim (not hashed) because the admin UI has to show
	// them again; the file is 0600, the same trust level as the TLS private
	// key. Anything able to read it could also read the process memory.
	TokensFile = "tokens.json"
	// legacyTokenFile is the single-token file written by v0.8. It is
	// migrated into TokensFile on first load and then removed.
	legacyTokenFile = "token"
	// authTokenBytes is the token entropy (base64url → 43 characters).
	authTokenBytes = 32
	// tokenIDBytes is the opaque record id used by the admin UI.
	tokenIDBytes = 8
	// lastSeenInterval throttles last_seen/last_addr persistence per token.
	lastSeenInterval = time.Minute
)

type tokensFile struct {
	Version int           `json:"version"`
	Tokens  []TokenRecord `json:"tokens"`
}

// TokenRecord is one issued bearer token. The token value itself is the
// credential; ID/Name exist so the admin UI can address a record without
// putting the secret in URLs.
type TokenRecord struct {
	ID        string    `json:"id"`
	Name      string    `json:"name,omitempty"`
	Token     string    `json:"token"`
	CreatedAt time.Time `json:"created_at"`
	LastSeen  time.Time `json:"last_seen,omitempty"`
	LastAddr  string    `json:"last_addr,omitempty"`
}

// AuthStore owns the issued bearer tokens plus the live-connection registry
// used by the admin UI ("is a client connected right now"). Safe for
// concurrent use.
type AuthStore struct {
	path string
	now  func() time.Time

	mu          sync.Mutex
	tokens      []TokenRecord
	conns       map[net.Conn]string
	lastPersist map[string]time.Time
	// mtime/checkedAt let a running server notice that another process
	// (e.g. `tigerAgent --rotate-token`) rewrote tokens.json.
	mtime     time.Time
	checkedAt time.Time
}

// NewAuthStore loads tokens.json from dir, creating a default token when the
// file is missing. A v0.8 single-token file is migrated first, so existing
// clients keep working after the upgrade.
func NewAuthStore(dir string) (*AuthStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create auth dir: %w", err)
	}
	a := &AuthStore{
		path:        filepath.Join(dir, TokensFile),
		now:         time.Now,
		conns:       map[net.Conn]string{},
		lastPersist: map[string]time.Time{},
	}
	if err := a.load(dir); err != nil {
		return nil, err
	}
	return a, nil
}

// Path returns the file backing the token list.
func (a *AuthStore) Path() string { return a.path }

func (a *AuthStore) load(dir string) error {
	raw, err := os.ReadFile(a.path)
	switch {
	case err == nil:
		var f tokensFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return fmt.Errorf("parse %s: %w", TokensFile, err)
		}
		a.tokens = f.Tokens
		if info, statErr := os.Stat(a.path); statErr == nil {
			a.mtime = info.ModTime()
		}
		if len(a.tokens) > 0 {
			return nil
		}
		// Empty list: fall through to create one below.
	case errors.Is(err, os.ErrNotExist):
		// Fall through; maybe a v0.8 token file exists.
	default:
		return fmt.Errorf("read %s: %w", TokensFile, err)
	}

	legacy, legacyErr := os.ReadFile(filepath.Join(dir, legacyTokenFile))
	if legacyErr == nil {
		if token := strings.TrimSpace(string(legacy)); token != "" {
			a.tokens = []TokenRecord{{
				ID:        "default",
				Name:      "default",
				Token:     token,
				CreatedAt: a.now().UTC(),
			}}
			// Best effort: the migrated value now lives in tokens.json.
			_ = os.Remove(filepath.Join(dir, legacyTokenFile))
		}
	}
	if len(a.tokens) == 0 {
		if _, err := a.Add("default"); err != nil {
			return err
		}
		return nil
	}
	return a.saveLocked()
}

// Tokens returns a copy of every token record, oldest first.
func (a *AuthStore) Tokens() []TokenRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refreshLocked()
	out := make([]TokenRecord, len(a.tokens))
	copy(out, a.tokens)
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// FirstToken returns the oldest token, or an empty record when none exist.
func (a *AuthStore) FirstToken() TokenRecord {
	list := a.Tokens()
	if len(list) == 0 {
		return TokenRecord{}
	}
	return list[0]
}

// HasID reports whether the record still exists (admin sessions are bound to
// the token that created them).
func (a *AuthStore) HasID(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refreshLocked()
	for _, tk := range a.tokens {
		if tk.ID == id {
			return true
		}
	}
	return false
}

// Verify returns the record matching candidate. The comparison is constant
// time so a timing side channel cannot be used to guess a token.
func (a *AuthStore) Verify(candidate string) (TokenRecord, bool) {
	if candidate == "" {
		return TokenRecord{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refreshLocked()
	for _, tk := range a.tokens {
		if subtle.ConstantTimeCompare([]byte(tk.Token), []byte(candidate)) == 1 {
			return tk, true
		}
	}
	return TokenRecord{}, false
}

// Add mints a new token and persists it.
func (a *AuthStore) Add(name string) (TokenRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.addLocked(name)
}

func (a *AuthStore) addLocked(name string) (TokenRecord, error) {
	a.refreshLocked()
	tokenBuf := make([]byte, authTokenBytes)
	if _, err := rand.Read(tokenBuf); err != nil {
		return TokenRecord{}, fmt.Errorf("generate token: %w", err)
	}
	idBuf := make([]byte, tokenIDBytes)
	if _, err := rand.Read(idBuf); err != nil {
		return TokenRecord{}, fmt.Errorf("generate token id: %w", err)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "token"
	}
	rec := TokenRecord{
		ID:        base64.RawURLEncoding.EncodeToString(idBuf),
		Name:      name,
		Token:     base64.RawURLEncoding.EncodeToString(tokenBuf),
		CreatedAt: a.now().UTC(),
	}
	a.tokens = append(a.tokens, rec)
	if err := a.saveLocked(); err != nil {
		a.tokens = a.tokens[:len(a.tokens)-1]
		return TokenRecord{}, err
	}
	return rec, nil
}

// Delete removes the record and drops its live connections. Deleting the last
// remaining token is refused: it would lock the admin UI out of its own
// server.
func (a *AuthStore) Delete(id string) (TokenRecord, error) {
	a.mu.Lock()
	a.refreshLocked()
	if len(a.tokens) <= 1 {
		a.mu.Unlock()
		return TokenRecord{}, errors.New("cannot delete the last token")
	}
	idx := -1
	for i, tk := range a.tokens {
		if tk.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		a.mu.Unlock()
		return TokenRecord{}, errors.New("token not found")
	}
	removed := a.tokens[idx]
	a.tokens = append(a.tokens[:idx], a.tokens[idx+1:]...)
	err := a.saveLocked()
	if err != nil {
		// Restore the removed record so memory and disk stay consistent.
		a.tokens = append(a.tokens, TokenRecord{})
		copy(a.tokens[idx+1:], a.tokens[idx:])
		a.tokens[idx] = removed
		a.mu.Unlock()
		return TokenRecord{}, err
	}
	victims := make([]net.Conn, 0, len(a.conns))
	for conn, tokenID := range a.conns {
		if tokenID == removed.ID {
			victims = append(victims, conn)
		}
	}
	delete(a.lastPersist, removed.ID)
	a.mu.Unlock()
	for _, conn := range victims {
		_ = conn.Close()
	}
	return removed, nil
}

// Rotate replaces every token with one new "default" token and returns it.
func (a *AuthStore) Rotate() (TokenRecord, error) {
	a.mu.Lock()
	a.refreshLocked()
	old := a.tokens
	a.tokens = nil
	rec, err := a.addLocked("default")
	if err != nil {
		a.tokens = old
		return TokenRecord{}, err
	}
	a.conns = map[net.Conn]string{}
	a.mu.Unlock()
	_ = old
	return rec, nil
}

// Touch records that token id was used from addr. Persistence is throttled so
// a busy client cannot turn every request into a disk write.
func (a *AuthStore) Touch(id, addr string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refreshLocked()
	now := a.now()
	changed := false
	for i := range a.tokens {
		if a.tokens[i].ID != id {
			continue
		}
		a.tokens[i].LastAddr = addr
		if now.Sub(a.lastPersist[id]) >= lastSeenInterval {
			a.tokens[i].LastSeen = now.UTC()
			a.lastPersist[id] = now
			changed = true
		}
		break
	}
	if changed {
		_ = a.saveLocked()
	}
}

// AttachConn records that conn authenticated with token id.
func (a *AuthStore) AttachConn(id string, conn net.Conn) {
	if conn == nil {
		return
	}
	a.mu.Lock()
	a.conns[conn] = id
	a.mu.Unlock()
}

// DetachConn forgets a closed connection.
func (a *AuthStore) DetachConn(conn net.Conn) {
	if conn == nil {
		return
	}
	a.mu.Lock()
	delete(a.conns, conn)
	a.mu.Unlock()
}

// ActiveConnections reports how many live connections used token id.
func (a *AuthStore) ActiveConnections(id string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, tokenID := range a.conns {
		if tokenID == id {
			n++
		}
	}
	return n
}

// TotalActiveConnections reports the number of authenticated connections.
func (a *AuthStore) TotalActiveConnections() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.conns)
}

func (a *AuthStore) saveLocked() error {
	out := tokensFile{Version: 1, Tokens: a.tokens}
	if out.Tokens == nil {
		out.Tokens = []TokenRecord{}
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", TokensFile, err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(a.path, raw, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", TokensFile, err)
	}
	// Enforce the mode even if the file already existed with wider bits.
	_ = os.Chmod(a.path, 0o600)
	if info, statErr := os.Stat(a.path); statErr == nil {
		a.mtime = info.ModTime()
		a.checkedAt = a.now()
	}
	return nil
}

// refreshLocked reloads tokens.json when another process rewrote it. The stat
// call is throttled to once per second so a busy server does not hit the disk
// on every request.
func (a *AuthStore) refreshLocked() {
	now := a.now()
	if !a.checkedAt.IsZero() && now.Sub(a.checkedAt) < time.Second {
		return
	}
	a.checkedAt = now
	info, err := os.Stat(a.path)
	if err != nil {
		return
	}
	if !a.mtime.IsZero() && !info.ModTime().After(a.mtime) {
		return
	}
	raw, err := os.ReadFile(a.path)
	if err != nil {
		return
	}
	var f tokensFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return
	}
	a.tokens = f.Tokens
	a.mtime = info.ModTime()
}

// ConnectionString is the single string a client pastes into its settings:
// listening address + server SPKI pin + bearer token. Values are not
// percent-encoded (host:port, "sha256:" + base64url and base64url are all
// safe), which keeps the string readable and identical across Go and Rust.
func ConnectionString(addr, fingerprint, token string) string {
	return "tigerAgent://" + addr + "?fp=" + fingerprint + "&token=" + token
}

// EnableAuth turns token authentication on. It must be called before
// ListenAndServe. Without it every route stays anonymous, which is only
// acceptable for unix sockets and named pipes (OS permissions apply).
func (s *Server) EnableAuth(store *AuthStore) {
	s.authStore = store
}

// AuthEnabled reports whether requests must carry a bearer token.
func (s *Server) AuthEnabled() bool { return s.authStore != nil }

// AuthMode returns "token" when bearer authentication is required, "none"
// otherwise. It is reported by /v1/version and /v1/tls/info.
func (s *Server) AuthMode() string {
	if s.authStore != nil {
		return "token"
	}
	return "none"
}

// authHandler rejects unauthenticated requests before they reach the router.
// Public endpoints stay open so a client can probe liveness and the pin
// without already knowing the token; /admin has its own cookie session.
func (s *Server) authHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.authStore == nil || isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		rec, ok := s.authStore.Verify(bearerToken(r.Header.Get("Authorization")))
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tigerAgent"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.authStore.Touch(rec.ID, r.RemoteAddr)
		if conn := connFromContext(r.Context()); conn != nil {
			s.authStore.AttachConn(rec.ID, conn)
		}
		next.ServeHTTP(w, r)
	})
}

// isPublicPath reports endpoints that do not require a bearer token.
func isPublicPath(path string) bool {
	switch path {
	case "/v1/health", "/v1/version", "/v1/tls/info":
		return true
	}
	// The admin UI authenticates itself with a cookie session; its token
	// never appears in a URL.
	return strings.HasPrefix(path, "/admin")
}

// bearerToken extracts the credential from an Authorization header, accepting
// any case for the scheme.
func bearerToken(header string) string {
	scheme, value, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(value)
}

type connCtxKey struct{}

// connContext stores the raw net.Conn so the auth handler can register it for
// the admin UI and a token deletion can drop it.
func (s *Server) connContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connCtxKey{}, c)
}

func connFromContext(ctx context.Context) net.Conn {
	conn, _ := ctx.Value(connCtxKey{}).(net.Conn)
	return conn
}

// connState forgets closed connections so the admin UI's live count is
// accurate.
func (s *Server) connState(c net.Conn, state http.ConnState) {
	switch state {
	case http.StateClosed, http.StateHijacked:
		if s.authStore != nil {
			s.authStore.DetachConn(c)
		}
	}
}
