package browser

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	admlog "github.com/tigerAgent/tigerAgent/internal/log"
)

type Manager struct {
	mu          sync.Mutex
	sessions    map[string]*Browser
	lastUsed    map[string]time.Time
	cleanupOnce sync.Once
}

const staleProfileAge = 24 * time.Hour

var (
	defaultManager = NewManager()
	reaperOnce     sync.Once
)

func NewManager() *Manager {
	return &Manager{
		sessions: make(map[string]*Browser),
		lastUsed: make(map[string]time.Time),
	}
}

func Default() *Manager {
	reaperOnce.Do(func() {
		go defaultManager.reapLoop()
	})
	return defaultManager
}

// Get returns the browser for a session, creating it on first use.
func (m *Manager) Get(ctx context.Context, store *config.ConfigStore, sessionID string) (*Browser, error) {
	if sessionID == "" {
		return nil, newError(ErrNotStarted, "session ID is missing from the tool context", "open a chat session and retry")
	}
	if store == nil {
		return nil, newError(ErrNotStarted, "browser tool is disabled", "set browser.enabled=true in tigerAgent.json")
	}
	base := store.Config()
	if base == nil || base.Browser == nil || !base.Browser.Enabled {
		return nil, newError(ErrNotStarted, "browser tool is disabled", "set browser.enabled=true in tigerAgent.json")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if base.Options != nil && base.Options.DataDirectory != "" {
		m.cleanupOnce.Do(func() { m.cleanupStaleProfiles(base.Options.DataDirectory) })
	}

	key := sessionKey(store.WorkingDir(), sessionID)
	now := time.Now()
	cfg := base.Browser

	m.mu.Lock()
	if existing, ok := m.sessions[key]; ok {
		m.lastUsed[key] = now
		m.mu.Unlock()
		emitBrowserEvent(slog.LevelDebug, "browser.session.reuse", "Browser session reused", sessionID, map[string]any{"headless": true})
		return existing, nil
	}
	m.mu.Unlock()

	profileDir, ephemeral, err := profileDirFor(store, sessionID, cfg)
	if err != nil {
		return nil, newError(ErrLaunchFailed, "failed to prepare the browser profile: "+err.Error(), "check data_directory permissions")
	}

	created, err := newBrowser(store, sessionID, profileDir, ephemeral)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if existing, ok := m.sessions[key]; ok {
		m.lastUsed[key] = now
		m.mu.Unlock()
		_ = created.Close()
		emitBrowserEvent(slog.LevelDebug, "browser.session.discard", "Browser session discarded after a concurrent start", sessionID, nil)
		return existing, nil
	}
	victims := m.evictLRULocked(cfg.MaxSessions)
	m.sessions[key] = created
	m.lastUsed[key] = now
	m.mu.Unlock()

	emitBrowserEvent(slog.LevelInfo, "browser.session.start", "Browser session started", sessionID, map[string]any{
		"headless":   true,
		"executable": filepath.Base(created.executable),
		"ephemeral":  created.ephemeral,
	})
	closeSessions(victims, "lru")
	return created, nil
}

func (m *Manager) Existing(store *config.ConfigStore, sessionID string) (*Browser, bool) {
	if store == nil || store.Config() == nil || sessionID == "" {
		return nil, false
	}
	key := sessionKey(store.WorkingDir(), sessionID)
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.sessions[key]
	if ok {
		m.lastUsed[key] = time.Now()
	}
	return b, ok
}

func (m *Manager) CloseSession(sessionID string) {
	suffix := "\x00" + sessionID
	m.mu.Lock()
	var entries []sessionEntry
	for key, b := range m.sessions {
		if len(key) >= len(suffix) && key[len(key)-len(suffix):] == suffix {
			entries = append(entries, sessionEntry{key: key, browser: b})
			delete(m.sessions, key)
			delete(m.lastUsed, key)
		}
	}
	m.mu.Unlock()
	closeSessions(entries, "action")
}

func (m *Manager) CloseWorkspace(workspace string) {
	prefix := workspace + "\x00"
	m.mu.Lock()
	var entries []sessionEntry
	for key, b := range m.sessions {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			entries = append(entries, sessionEntry{key: key, browser: b})
			delete(m.sessions, key)
			delete(m.lastUsed, key)
		}
	}
	m.mu.Unlock()
	closeSessions(entries, "workspace")
}

func (m *Manager) CloseAll() {
	m.mu.Lock()
	entries := make([]sessionEntry, 0, len(m.sessions))
	for key, b := range m.sessions {
		entries = append(entries, sessionEntry{key: key, browser: b})
	}
	m.sessions = make(map[string]*Browser)
	m.lastUsed = make(map[string]time.Time)
	m.mu.Unlock()
	closeSessions(entries, "shutdown")
}

func (m *Manager) Reap(now time.Time) {
	m.mu.Lock()
	var entries []sessionEntry
	for key, b := range m.sessions {
		if b.idleTimeout > 0 && now.Sub(m.lastUsed[key]) >= b.idleTimeout {
			entries = append(entries, sessionEntry{key: key, browser: b})
			delete(m.sessions, key)
			delete(m.lastUsed, key)
		}
	}
	m.mu.Unlock()
	closeSessions(entries, "idle")
}

func (m *Manager) evictLRULocked(maxSessions int) []sessionEntry {
	if maxSessions <= 0 {
		maxSessions = 3
	}
	var victims []sessionEntry
	for len(m.sessions) >= maxSessions {
		oldestKey := ""
		var oldest time.Time
		for key := range m.sessions {
			used := m.lastUsed[key]
			if oldestKey == "" || used.Before(oldest) {
				oldestKey = key
				oldest = used
			}
		}
		if oldestKey == "" {
			return victims
		}
		victims = append(victims, sessionEntry{key: oldestKey, browser: m.sessions[oldestKey]})
		delete(m.sessions, oldestKey)
		delete(m.lastUsed, oldestKey)
	}
	return victims
}

func (m *Manager) reapLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for now := range ticker.C {
		m.Reap(now)
	}
}

func (m *Manager) cleanupStaleProfiles(dataDir string) {
	base := filepath.Join(dataDir, "browser", "profiles")
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}

	m.mu.Lock()
	active := make(map[string]struct{}, len(m.sessions))
	for _, b := range m.sessions {
		if b != nil && b.profileDir != "" {
			active[filepath.Clean(b.profileDir)] = struct{}{}
		}
	}
	m.mu.Unlock()

	now := time.Now()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(base, entry.Name())
		if _, ok := active[filepath.Clean(path)]; ok {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < staleProfileAge {
			continue
		}
		_ = os.RemoveAll(path)
	}
}

func sessionKey(workspace, sessionID string) string {
	return workspace + "\x00" + sessionID
}

type sessionEntry struct {
	key     string
	browser *Browser
}

func closeSessions(entries []sessionEntry, reason string) {
	for _, entry := range entries {
		_ = entry.browser.Close()
		emitBrowserEvent(slog.LevelInfo, "browser.session.close", "Browser session closed", sessionFromKey(entry.key), map[string]any{"reason": reason})
	}
}

func emitBrowserEvent(level slog.Level, evt, msg, sessionID string, attrs map[string]any) {
	if attrs == nil {
		attrs = map[string]any{}
	}
	attrs["session"] = sessionID
	admlog.Emit(level, "browser", evt, msg, attrs, admlog.Trace{})
}

func sessionFromKey(key string) string {
	if i := strings.LastIndexByte(key, 0); i >= 0 {
		return key[i+1:]
	}
	return key
}

func sessionHash(workspace, sessionID string) string {
	sum := sha1.Sum([]byte(sessionKey(workspace, sessionID)))
	return hex.EncodeToString(sum[:])[:12]
}

func profileDirFor(store *config.ConfigStore, sessionID string, cfg *config.BrowserConfig) (string, bool, error) {
	if cfg.ProfileDir != "" {
		dir := cfg.ProfileDir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(store.WorkingDir(), dir)
		}
		// Chromium hands off to an instance already holding the same profile
		// and exits without opening a new debug port, so each session gets its
		// own subdirectory even when the profile root is shared.
		dir = filepath.Join(dir, sessionHash(store.WorkingDir(), sessionID))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", false, err
		}
		return dir, false, nil
	}
	base := filepath.Join(store.Config().Options.DataDirectory, "browser", "profiles")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", false, err
	}
	dir, err := os.MkdirTemp(base, sessionHash(store.WorkingDir(), sessionID)+"-")
	if err != nil {
		return "", false, err
	}
	return dir, true, nil
}
