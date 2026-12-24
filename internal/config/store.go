package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/tigerAgent/tigerAgent/internal/env"
	"github.com/tigerAgent/tigerAgent/internal/httpproxy"
	"github.com/tigerAgent/tigerAgent/internal/lock"
)

// configLockDeadline bounds how long lockConfig waits for the
// cross-process flock before giving up. A few seconds is plenty for
// honest contention; longer suggests something is wedged.
const configLockDeadline = 5 * time.Second

// fileSnapshot captures metadata about a config file at a point in time.
type fileSnapshot struct {
	Path    string
	Exists  bool
	Size    int64
	ModTime int64 // UnixNano
}

// ConfigStore is the single entry point for all config access. It owns the
// pure-data Config, runtime state (working directory, resolver, known
// providers), and persistence to both global and workspace config files.
//
// mu serialises all config file mutations (SetConfigFields,
// RemoveConfigField) to prevent both in-process
// goroutine races and, together with the shared lock.File, cross-process
// races on the config file.
//
// writeMu serialises every operation that produces a new in-memory Config:
// the typed copy-on-write mutators (SetCompactMode, UpdatePreferredModel,
// ...) and ReloadFromDisk. Typed mutators take Lock; autoReload takes
// TryLock so a write triggered re-entrantly during a reload (e.g.
// configureProviders calling RemoveConfigField) skips the nested reload
// instead of deadlocking. This is what lets published Configs be treated
// as immutable: a mutator clones, mutates the clone, and swaps it in under
// writeMu rather than mutating the live Config in place.
type ConfigStore struct {
	config             *Config
	workingDir         string
	resolver           VariableResolver
	globalDataPath     string                  // ~/.local/share/tigerAgent/tigerAgent.json
	workspacePath      string                  // .tigerAgent/tigerAgent.json
	loadedPaths        []string                // config files that were successfully loaded
	trackedConfigPaths []string                // unique, normalized config file paths
	snapshots          map[string]fileSnapshot // path -> snapshot at last capture
	reloadFingerprint  string

	// configMu guards the config pointer field against concurrent
	// readers (Config) and the writeMu-serialised swap (setConfig). It
	// protects the pointer word only; the pointed-to Config is treated
	// as immutable once published, since both reloads and typed mutators
	// build a fresh Config rather than mutating the live one.
	configMu sync.RWMutex

	// revision is bumped on every published Config (typed mutators,
	// in-memory overrides, disk reloads). Consumers that cache work derived
	// from the config (e.g. the agent's tool catalogue) compare it to decide
	// whether a rebuild is actually needed.
	revision atomic.Uint64

	mu      sync.Mutex // serialises config file writes
	writeMu sync.Mutex // serialises in-memory config production (mutators + reload)
}

// Revision returns a monotonically increasing counter that changes whenever a
// new Config snapshot is published. It is a cheap change detector for cached
// derivatives of the config (tool catalogues, sub-agents, prompts).
func (s *ConfigStore) Revision() uint64 {
	return s.revision.Load()
}

// Config returns the pure-data config struct (read-only after load).
//
// The pointer read is guarded by configMu so it can never tear against
// the reload swap in reloadFromDiskLocked. Reloads build a brand-new
// Config and swap it in rather than mutating the live one, so holding the
// returned pointer stays safe even across a concurrent reload — the reader
// keeps reading its (now immutable) snapshot.
func (s *ConfigStore) Config() *Config {
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	return s.config
}

// setConfig atomically swaps the active config pointer under configMu.
// Used by the reload path; in-place field mutators leave the pointer
// untouched and run under mu instead.
func (s *ConfigStore) setConfig(cfg *Config) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.config = cfg
	// Bump after the pointer swap: readers that observe a revision are
	// guaranteed to read a Config at least as new as that revision.
	s.revision.Add(1)
	// 同步代理配置到全局 httpproxy，供所有 HTTP 客户端的 Transport.Proxy 回调读取
	if cfg != nil && cfg.AgentProxy != nil {
		httpproxy.Set(cfg.AgentProxy.Enabled, cfg.AgentProxy.URL)
	} else {
		httpproxy.Set(false, "")
	}
}

func (s *ConfigStore) WorkingDir() string {
	return s.workingDir
}

func (s *ConfigStore) Resolver() VariableResolver {
	return s.resolver
}

func (s *ConfigStore) Resolve(key string) (string, error) {
	if s.resolver == nil {
		return "", fmt.Errorf("no variable resolver configured")
	}
	return s.resolver.ResolveValue(key)
}

func (s *ConfigStore) SetupAgents() {
	s.Config().SetupAgents()
}

func (s *ConfigStore) LoadedPaths() []string {
	return slices.Clone(s.loadedPaths)
}

func (s *ConfigStore) lockConfig(scope Scope) (func(), error) {
	s.mu.Lock()
	path, err := s.configPath(scope)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("create config directory: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), configLockDeadline)
	defer cancel()
	release, err := lock.File(ctx, path+".lock")
	if err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("acquire config lock: %w", err)
	}
	return func() {
		release()
		s.mu.Unlock()
	}, nil
}

func (s *ConfigStore) atomicWrite(scope Scope, fn func(current []byte) ([]byte, error)) error {
	unlock, err := s.lockConfig(scope)
	if err != nil {
		return err
	}
	defer unlock()

	path, err := s.configPath(scope)
	if err != nil {
		return err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			data = []byte("{}")
		} else {
			return fmt.Errorf("read config file: %w", err)
		}
	}

	// 空文件或非法 JSON 一律拒绝写入。sjson.Set 会把空文档当成一张新表，
	// 写回后整份配置只剩本次设置的字段——历史上 tigerAgent.json 的 providers
	// 被清空就是这个路径：桌面端（Rust）用非原子的 std::fs::write 先截断
	// 文件，本进程正好读到 0 字节，随后把只有 model/recent_models 的内容
	// 原子落盘，云端 provider 与 agent_proxy 全部丢失。
	// 宁可让这一次写入失败，也不能用残片覆盖用户的完整配置。
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return fmt.Errorf("config file %s is empty; refusing to write (possible concurrent truncation)", path)
	}
	if !json.Valid(trimmed) {
		return fmt.Errorf("config file %s contains invalid JSON; refusing to write", path)
	}

	newData, err := fn(data)
	if err != nil {
		return err
	}

	return writeConfigFile(path, newData)
}

func encodeConfigRoot(root map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeConfigFile(path string, data []byte) error {
	if fi, err := os.Stat(path); err == nil && fi.Size() > 0 {
		if bErr := copyFile(path, path+".bak"); bErr != nil {
			slog.Warn("Failed to back up config before write", "path", path, "error", bErr)
		}
	}
	return atomicWriteFile(path, data, 0o600)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	fi, err := in.Stat()
	if err != nil {
		return err
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (s *ConfigStore) configPath(scope Scope) (string, error) {
	switch scope {
	case ScopeWorkspace:
		if s.workspacePath == "" {
			return "", ErrNoWorkspaceConfig
		}
		return s.workspacePath, nil
	default:
		return s.globalDataPath, nil
	}
}

func (s *ConfigStore) HasConfigField(scope Scope, key string) bool {
	path, err := s.configPath(scope)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return gjson.Get(string(data), key).Exists()
}

func (s *ConfigStore) SetConfigField(scope Scope, key string, value any) error {
	return s.SetConfigFields(scope, map[string]any{key: value})
}

func (s *ConfigStore) SetConfigFields(scope Scope, kv map[string]any) error {
	if err := s.writeConfigFields(scope, kv); err != nil {
		return err
	}
	if err := s.autoReload(context.Background()); err != nil {
		slog.Warn("Config file updated but failed to reload in-memory state", "error", err)
	}
	return nil
}

func (s *ConfigStore) writeConfigFields(scope Scope, kv map[string]any) error {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	return s.atomicWrite(scope, func(data []byte) ([]byte, error) {
		v := string(data)
		for _, key := range keys {
			var sErr error
			if v, sErr = sjson.Set(v, key, kv[key]); sErr != nil {
				return nil, fmt.Errorf("failed to set config field %s: %w", key, sErr)
			}
		}
		var buf bytes.Buffer
		if err := json.Indent(&buf, []byte(v), "", "  "); err != nil {
			return nil, fmt.Errorf("failed to reformat config: %w", err)
		}
		return append(buf.Bytes(), '\n'), nil
	})
}

func (s *ConfigStore) mutateInMemory(mutate func(*Config)) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	nc := s.Config().cloneForWrite()
	mutate(nc)
	s.setConfig(nc)
}

func (s *ConfigStore) update(scope Scope, mutate func(*Config) map[string]any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.updateLocked(scope, mutate)
}

func (s *ConfigStore) updateLocked(scope Scope, mutate func(*Config) map[string]any) error {
	nc := s.Config().cloneForWrite()
	fields := mutate(nc)
	s.setConfig(nc)
	if len(fields) == 0 {
		return nil
	}
	if err := s.writeConfigFields(scope, fields); err != nil {
		return err
	}
	// Refresh the staleness snapshot so the file watcher does not treat
	// our own write as an external change. Safe to touch the snapshot map
	// here because we hold writeMu.
	if path, err := s.configPath(scope); err == nil {
		s.CaptureStalenessSnapshot(append(slices.Clone(s.loadedPaths), path))
	}
	return nil
}

// OverridePreferredModel sets the preferred model for the given type in
// memory only, without persisting. It is for per-run overrides that must
// not be written to the user's config file.
func (s *ConfigStore) OverridePreferredModel(model SelectedModel) {
	s.mutateInMemory(func(c *Config) {
		c.ActiveModel = model
	})
}

// RemoveConfigField removes a key from the config file for the given scope.
// After a successful write, it automatically reloads config to keep in-memory
// state fresh.
//
// The write is protected by an in-process mutex and a cross-process flock.
func (s *ConfigStore) RemoveConfigField(scope Scope, key string) error {
	return s.RemoveConfigFields(scope, []string{key})
}

// RemoveConfigFields removes several keys from the config file in a single
// atomic write, then reloads once. Callers that apply a batch of settings
// (e.g. POST /v1/settings removing providers and MCP servers together) use
// this to avoid one reload per key.
func (s *ConfigStore) RemoveConfigFields(scope Scope, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	err := s.atomicWrite(scope, func(data []byte) ([]byte, error) {
		v := string(data)
		for _, key := range keys {
			nv, sErr := sjson.Delete(v, key)
			if sErr != nil {
				return nil, fmt.Errorf("failed to delete config field %s: %w", key, sErr)
			}
			v = nv
		}
		return []byte(v), nil
	})
	if err != nil {
		return err
	}

	if err := s.autoReload(context.Background()); err != nil {
		slog.Warn("Config file updated but failed to reload in-memory state", "error", err)
	}

	return nil
}

func (s *ConfigStore) UpdatePreferredModel(scope Scope, model SelectedModel) error {
	model = normalizeBuiltinSelection(model)
	return s.update(scope, func(c *Config) map[string]any {
		return s.updateActiveModelFields(c, model)
	})
}

func (s *ConfigStore) updateActiveModelFields(c *Config, model SelectedModel) map[string]any {
	c.ActiveModel = model

	fields := map[string]any{
		"model": model,
	}
	if updated, changed := nextRecentModels(c, model); changed {
		c.RecentModels = updated
		fields["recent_models"] = updated
	}
	return fields
}

func (s *ConfigStore) SetCompactMode(scope Scope, enabled bool) error {
	current := false
	if cur := s.Config(); cur != nil && cur.Options != nil && cur.Options.TUI != nil {
		current = cur.Options.TUI.CompactMode
	}
	if current == enabled {
		return nil
	}
	return s.update(scope, func(c *Config) map[string]any {
		c.ensureTUI().CompactMode = enabled
		return map[string]any{"options.tui.compact_mode": enabled}
	})
}

func (s *ConfigStore) SetTransparentBackground(scope Scope, enabled bool) error {
	return s.update(scope, func(c *Config) map[string]any {
		c.ensureTUI().Transparent = &enabled
		return map[string]any{"options.tui.transparent": enabled}
	})
}

func (s *ConfigStore) SetProviderAPIKey(scope Scope, providerID string, apiKey any) error {
	v, ok := apiKey.(string)
	if !ok {
		return fmt.Errorf("unsupported API key type %T", apiKey)
	}
	if err := s.SetConfigField(scope, fmt.Sprintf("providers.%s.api_key", providerID), v); err != nil {
		return fmt.Errorf("failed to save api key to config file: %w", err)
	}

	cfg := s.Config()
	providerConfig, exists := cfg.Providers.Get(providerID)
	if !exists {
		providerConfig = ProviderConfig{
			ID:           providerID,
			Disable:      false,
			ExtraHeaders: make(map[string]string),
			ExtraParams:  make(map[string]string),
		}
	}
	providerConfig.APIKey = v
	cfg.Providers.Set(providerID, providerConfig)
	return nil
}

func nextRecentModels(cfg *Config, model SelectedModel) ([]SelectedModel, bool) {
	if model.Provider == "" || model.Model == "" {
		return nil, false
	}

	eq := func(a, b SelectedModel) bool {
		return a.Provider == b.Provider && a.Model == b.Model
	}

	entry := SelectedModel{
		Provider: model.Provider,
		Model:    model.Model,
	}

	current := cfg.RecentModels
	withoutCurrent := slices.DeleteFunc(slices.Clone(current), func(existing SelectedModel) bool {
		return eq(existing, entry)
	})

	updated := append([]SelectedModel{entry}, withoutCurrent...)
	if len(updated) > maxRecentModelsPerType {
		updated = updated[:maxRecentModelsPerType]
	}

	if slices.EqualFunc(current, updated, eq) {
		return current, false
	}

	return updated, true
}

func NewTestStore(cfg *Config, loadedPaths ...string) *ConfigStore {
	return &ConfigStore{
		config:      cfg,
		loadedPaths: loadedPaths,
	}
}

type StalenessResult struct {
	Dirty   bool
	Changed []string
	Missing []string
	Errors  map[string]error
}

func (s *ConfigStore) ConfigStaleness() StalenessResult {
	var result StalenessResult
	result.Errors = make(map[string]error)

	for _, path := range s.trackedConfigPaths {
		snapshot, hadSnapshot := s.snapshots[path]

		info, err := os.Stat(path)
		exists := err == nil && !info.IsDir()

		if err != nil && !os.IsNotExist(err) {
			result.Errors[path] = err
			result.Dirty = true
		}

		if !exists {
			if hadSnapshot && snapshot.Exists {
				result.Missing = append(result.Missing, path)
				result.Dirty = true
			}
			continue
		}

		if !hadSnapshot || !snapshot.Exists {
			result.Changed = append(result.Changed, path)
			result.Dirty = true
			continue
		}

		if snapshot.Size != info.Size() || snapshot.ModTime != info.ModTime().UnixNano() {
			result.Changed = append(result.Changed, path)
			result.Dirty = true
		}
	}

	slices.Sort(result.Changed)
	slices.Sort(result.Missing)

	return result
}

func (s *ConfigStore) RefreshStalenessSnapshot() error {
	if s.snapshots == nil {
		s.snapshots = make(map[string]fileSnapshot)
	}

	for _, path := range s.trackedConfigPaths {
		info, err := os.Stat(path)
		exists := err == nil && !info.IsDir()

		snapshot := fileSnapshot{
			Path:   path,
			Exists: exists,
		}

		if exists {
			snapshot.Size = info.Size()
			snapshot.ModTime = info.ModTime().UnixNano()
		}

		s.snapshots[path] = snapshot
	}

	return nil
}

func (s *ConfigStore) CaptureStalenessSnapshot(paths []string) {
	seen := make(map[string]struct{})
	for _, p := range paths {
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		seen[abs] = struct{}{}
	}

	if s.workspacePath != "" {
		abs, err := filepath.Abs(s.workspacePath)
		if err == nil {
			seen[abs] = struct{}{}
		}
	}
	if s.globalDataPath != "" {
		abs, err := filepath.Abs(s.globalDataPath)
		if err == nil {
			seen[abs] = struct{}{}
		}
	}

	s.trackedConfigPaths = make([]string, 0, len(seen))
	for p := range seen {
		s.trackedConfigPaths = append(s.trackedConfigPaths, p)
	}
	slices.Sort(s.trackedConfigPaths)

	s.RefreshStalenessSnapshot()
}

func (s *ConfigStore) hasConfigField(scope Scope, key string) bool {
	path, err := s.configPath(scope)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return gjson.GetBytes(data, key).Exists()
}

func (s *ConfigStore) ReloadFromDisk(ctx context.Context) error {
	if s.workingDir == "" {
		return fmt.Errorf("cannot reload: working directory not set")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	start := time.Now()
	rebuilt, err := s.reloadFromDiskLocked(ctx)
	if err != nil {
		slog.Error("Config reload failed", "evt", "config.error", "comp", "config", "stage", "reload", "err", err)
	} else if rebuilt {
		slog.Info("Config reloaded", "evt", "config.reload", "comp", "config", "ok", true, "agent_rebuilt", true, "dur_ms", time.Since(start).Milliseconds(), "fingerprint", configFingerprint(GlobalConfig()))
	} else {
		slog.Debug("Config reload skipped: sources unchanged", "evt", "config.reload.skip", "comp", "config", "dur_ms", time.Since(start).Milliseconds())
	}
	return err
}

// reloadFromDiskLocked performs the actual reload. Caller must hold writeMu.
func (s *ConfigStore) reloadFromDiskLocked(ctx context.Context) (bool, error) {
	// Migrate deprecated disable_notifications before reloading config.
	migrateDisableNotifications()

	configEntries := snapshotConfigPaths(lookupConfigs(s.workingDir))
	dataDir := ""
	if cur := s.Config(); cur != nil && cur.Options != nil {
		dataDir = cur.Options.DataDirectory
	}
	initialWorkspacePath := ""
	var initialWorkspaceEntry configSourceEntry
	if dataDir != "" {
		initialWorkspacePath = filepath.Join(dataDir, fmt.Sprintf("%s.json", appName))
		initialWorkspaceEntry = readConfigSource(initialWorkspacePath)
	}
	fingerprintEntries := slices.Clone(configEntries)
	if dataDir != "" {
		fingerprintEntries = append(fingerprintEntries, initialWorkspaceEntry)
	}
	fingerprint := configSourceFingerprint(fingerprintEntries)
	if s.reloadFingerprint != "" && fingerprint == s.reloadFingerprint {
		return false, nil
	}
	cfg, loadedPaths, err := loadFromConfigEntries(configEntries)
	if err != nil {
		return false, fmt.Errorf("failed to reload config: %w", err)
	}

	// Apply defaults (using existing data directory if set)
	cfg.setDefaults(s.workingDir, dataDir)

	// Merge workspace config if present
	workspacePath := filepath.Join(cfg.Options.DataDirectory, fmt.Sprintf("%s.json", appName))
	workspaceEntry := initialWorkspaceEntry
	if cfg.Options.DataDirectory == "" || workspacePath != initialWorkspacePath {
		workspaceEntry = readConfigSource(workspacePath)
	}
	if wsData := workspaceEntry.data; workspaceEntry.err == nil && len(wsData) > 0 {
		if !json.Valid(wsData) {
			return false, fmt.Errorf("invalid JSON in config file %s", workspacePath)
		}
		// The desktop section lives only in the global admAgent.json; a
		// workspace config must not override it.
		wsData = stripDesktopSection(wsData)
		merged, mergeErr := loadFromBytes(append([][]byte{mustMarshalConfig(cfg)}, wsData))
		if mergeErr == nil {
			dataDir := cfg.Options.DataDirectory
			*cfg = *merged
			cfg.setDefaults(s.workingDir, dataDir)
			loadedPaths = append(loadedPaths, workspacePath)
		}
	}

	if err := cfg.ValidateHooks(); err != nil {
		return false, fmt.Errorf("invalid hook configuration on reload: %w", err)
	}

	env := env.New()
	resolver := NewShellVariableResolver(env)

	if err := cfg.configureProviders(ctx, s, env, resolver); err != nil {
		return false, fmt.Errorf("failed to configure providers during reload: %w", err)
	}

	cfg.injectCustomProviders(s)
	normalizeLegacyBuiltinModels(cfg)

	oldConfig := s.Config()
	oldLoadedPaths := s.loadedPaths
	oldResolver := s.resolver
	oldWorkspacePath := s.workspacePath

	s.setConfig(cfg)
	s.loadedPaths = loadedPaths
	s.resolver = resolver
	s.workspacePath = workspacePath

	var setupErr error
	if !cfg.IsConfigured() {
		slog.Warn("No providers configured after reload")
	} else {
		resolved, _, resolveErr := resolveActiveModel(cfg)
		if resolveErr != nil {
			setupErr = fmt.Errorf("failed to configure selected model during reload: %w", resolveErr)
		} else {
			cfg.ActiveModel = resolved
			s.SetupAgents()
		}
	}

	if setupErr != nil {
		s.setConfig(oldConfig)
		s.loadedPaths = oldLoadedPaths
		s.resolver = oldResolver
		s.workspacePath = oldWorkspacePath
		return false, setupErr
	}

	// Rebuild staleness tracking
	s.CaptureStalenessSnapshot(loadedPaths)
	finalFingerprintEntries := slices.Clone(configEntries)
	if dataDir := cfg.Options.DataDirectory; dataDir != "" {
		effectiveWorkspacePath := filepath.Join(dataDir, fmt.Sprintf("%s.json", appName))
		if effectiveWorkspacePath != workspacePath {
			workspaceEntry = readConfigSource(effectiveWorkspacePath)
		}
		finalFingerprintEntries = append(finalFingerprintEntries, workspaceEntry)
	}
	s.reloadFingerprint = configSourceFingerprint(finalFingerprintEntries)

	return true, nil
}

// autoReload conditionally reloads config from disk after writes.
// It returns nil (no error) for expected skip cases: when auto-reload is
// disabled during load/reload flows, or when working directory is not set
// (e.g., during testing). Only actual reload failures return an error.
func (s *ConfigStore) autoReload(ctx context.Context) error {
	if s.workingDir == "" {
		return nil // Expected skip: working directory not set
	}
	// Skip if a reload is already in progress. This handles both
	// concurrent auto-reloads after parallel writes and re-entrant
	// calls from configureProviders during a reload.
	//
	// Note: if a write completes after the in-progress reload has
	// already read the config file, that write won't be reflected in
	// memory until the next reload. This is acceptable because writes
	// are rare and the next user action or file-watch tick will pick
	// up the change. Callers that need guaranteed fresh state after a
	// write should call ReloadFromDisk explicitly.
	if !s.writeMu.TryLock() {
		return nil
	}
	defer s.writeMu.Unlock()
	_, err := s.reloadFromDiskLocked(ctx)
	return err
}
