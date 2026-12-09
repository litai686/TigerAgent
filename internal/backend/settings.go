package backend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/httpproxy"
)

// Settings-related errors. The HTTP layer maps them to 400 so a client can
// tell "your value is wrong" from "the write failed" (500).
var (
	ErrSettingsInvalid      = errors.New("invalid settings")
	ErrConfigKeyNotAllowed  = errors.New("config key not allowed")
	ErrSettingsNotSupported = errors.New("unsupported settings field")
)

// defaultProxyProbeTarget is a tiny, cacheable endpoint used to verify that
// the configured proxy can actually reach the public internet.
const defaultProxyProbeTarget = "https://www.gstatic.com/generate_204"

// SettingsView is the redacted configuration view returned by GET
// /v1/settings. It never carries provider API keys, MCP env/header values or
// hook commands: the desktop only needs enough to render the forms.
type SettingsView struct {
	AgentProxy          *config.AgentProxyConfig `json:"agent_proxy,omitempty"`
	AgentProxyEffective bool                     `json:"agent_proxy_effective"`
	AgentVisionModel    *config.SelectedModel    `json:"agent_vision_model,omitempty"`
	Options             SettingsOptionsView      `json:"options"`
	Providers           []SettingsProviderView   `json:"providers"`
	MCP                 []SettingsMCPView        `json:"mcp"`
	WorkDirectories     []config.WorkDirEntry    `json:"work_directories"`
	Server              SettingsServerView       `json:"server"`
	Browser             *config.BrowserConfig    `json:"browser,omitempty"`
}

// SettingsOptionsView carries the agent behaviour switches the desktop can
// toggle.
type SettingsOptionsView struct {
	BashAllowAll      bool `json:"bash_allow_all"`
	ProjectMemorySync bool `json:"project_memory_sync"`
}

// SettingsModelView is one model inside a provider, reduced to the fields the
// desktop renders.
type SettingsModelView struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	ContextWindow  int64  `json:"context_window"`
	SupportsImages bool   `json:"supports_images"`
	CanReason      bool   `json:"can_reason"`
}

// SettingsProviderView is a provider with its API key replaced by a
// presence flag plus a mask.
type SettingsProviderView struct {
	Key          string              `json:"key"`
	Name         string              `json:"name"`
	BaseURL      string              `json:"base_url"`
	Type         string              `json:"type,omitempty"`
	Disabled     bool                `json:"disabled"`
	HasKey       bool                `json:"has_key"`
	APIKeyMasked string              `json:"api_key_masked,omitempty"`
	Models       []SettingsModelView `json:"models"`
}

// SettingsMCPView is an MCP server entry with env/header values replaced by
// empty strings: the keys survive so the desktop can render the form, the
// secrets never leave the server.
type SettingsMCPView struct {
	Name       string            `json:"name"`
	Type       string            `json:"type"`
	Command    string            `json:"command,omitempty"`
	Args       []string          `json:"args,omitempty"`
	URL        string            `json:"url,omitempty"`
	Timeout    int               `json:"timeout,omitempty"`
	Disabled   bool              `json:"disabled"`
	Env        map[string]string `json:"env,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	EnvKeys    []string          `json:"env_keys,omitempty"`
	HeaderKeys []string          `json:"header_keys,omitempty"`
}

// SettingsServerView identifies the machine the settings belong to, so the
// desktop can label the panel as "server".
type SettingsServerView struct {
	Version  string `json:"version"`
	Commit   string `json:"commit"`
	Platform string `json:"platform"`
	OS       string `json:"os"`
	Hostname string `json:"hostname"`
}

// SettingsPatch is a partial update. Only non-nil fields are applied; the
// whole patch lands in a single config write followed by one reload.
type SettingsPatch struct {
	AgentProxy       *config.AgentProxyConfig         `json:"agent_proxy,omitempty"`
	AgentVisionModel *config.SelectedModel            `json:"agent_vision_model,omitempty"`
	Options          *SettingsOptionsPatch            `json:"options,omitempty"`
	Providers        map[string]config.ProviderConfig `json:"providers,omitempty"`
	RemoveProviders  []string                         `json:"remove_providers,omitempty"`
	MCP              map[string]config.MCPConfig      `json:"mcp,omitempty"`
	RemoveMCP        []string                         `json:"remove_mcp,omitempty"`
	WorkDirectories  *[]config.WorkDirEntry           `json:"work_directories,omitempty"`
	Browser          *config.BrowserConfig            `json:"browser,omitempty"`
}

// SettingsOptionsPatch carries the optional boolean switches.
type SettingsOptionsPatch struct {
	BashAllowAll      *bool `json:"bash_allow_all,omitempty"`
	ProjectMemorySync *bool `json:"project_memory_sync,omitempty"`
}

// ProxyTestResult is the outcome of POST /v1/settings/proxy/test.
type ProxyTestResult struct {
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms"`
	Via       string `json:"via"`
	Target    string `json:"target"`
	Error     string `json:"error,omitempty"`
}

// SettingsView builds the redacted view for the server's global config.
// It returns an empty view when the backend has no config store (unit tests).
func (b *Backend) SettingsView() SettingsView {
	if b.cfg == nil {
		return SettingsView{Providers: []SettingsProviderView{}, MCP: []SettingsMCPView{}, WorkDirectories: []config.WorkDirEntry{}}
	}
	cfg := b.cfg.Config()
	view := SettingsView{
		AgentVisionModel: cfg.AgentVisionModel,
		Options: SettingsOptionsView{
			BashAllowAll:      cfg.Options != nil && cfg.Options.BashAllowAll,
			ProjectMemorySync: cfg.Options == nil || cfg.Options.ProjectMemorySync == nil || *cfg.Options.ProjectMemorySync,
		},
		WorkDirectories: cfg.WorkDirectories,
		Providers:       []SettingsProviderView{},
		MCP:             []SettingsMCPView{},
		Browser:         cfg.Browser.CloneWithDefaults(),
	}
	if cfg.AgentProxy != nil {
		proxy := *cfg.AgentProxy
		view.AgentProxy = &proxy
	}
	enabled, _, effective := httpproxy.Snapshot()
	view.AgentProxyEffective = enabled && effective

	if cfg.Providers != nil {
		for key, provider := range cfg.Providers.Seq2() {
			view.Providers = append(view.Providers, providerSettingsView(key, provider))
		}
		sort.Slice(view.Providers, func(i, j int) bool { return view.Providers[i].Key < view.Providers[j].Key })
	}
	for name, mcp := range cfg.MCP {
		view.MCP = append(view.MCP, mcpSettingsView(name, mcp))
	}
	sort.Slice(view.MCP, func(i, j int) bool { return view.MCP[i].Name < view.MCP[j].Name })

	hostname, _ := os.Hostname()
	info := b.VersionInfo()
	view.Server = SettingsServerView{
		Version:  info.Version,
		Commit:   info.Commit,
		Platform: info.Platform,
		OS:       runtime.GOOS,
		Hostname: hostname,
	}
	if view.WorkDirectories == nil {
		view.WorkDirectories = []config.WorkDirEntry{}
	}
	return view
}

func providerSettingsView(key string, provider config.ProviderConfig) SettingsProviderView {
	out := SettingsProviderView{
		Key:          key,
		Name:         provider.Name,
		BaseURL:      provider.BaseURL,
		Type:         string(provider.Protocol),
		Disabled:     provider.Disable,
		HasKey:       provider.APIKey != "",
		APIKeyMasked: maskSecret(provider.APIKey),
		Models:       make([]SettingsModelView, 0, len(provider.Models)),
	}
	if out.Name == "" {
		out.Name = key
	}
	for _, model := range provider.Models {
		out.Models = append(out.Models, SettingsModelView{
			ID:             model.ID,
			Name:           model.Name,
			ContextWindow:  model.ContextWindow,
			SupportsImages: model.SupportsImages,
			CanReason:      model.CanReason,
		})
	}
	return out
}

func mcpSettingsView(name string, mcp config.MCPConfig) SettingsMCPView {
	out := SettingsMCPView{
		Name:     name,
		Type:     string(mcp.Type),
		Command:  mcp.Command,
		Args:     mcp.Args,
		URL:      mcp.URL,
		Timeout:  mcp.Timeout,
		Disabled: mcp.Disabled,
	}
	if len(mcp.Env) > 0 {
		out.Env = make(map[string]string, len(mcp.Env))
		for key := range mcp.Env {
			out.Env[key] = ""
			out.EnvKeys = append(out.EnvKeys, key)
		}
		sort.Strings(out.EnvKeys)
	}
	if len(mcp.Headers) > 0 {
		out.Headers = make(map[string]string, len(mcp.Headers))
		for key := range mcp.Headers {
			out.Headers[key] = ""
			out.HeaderKeys = append(out.HeaderKeys, key)
		}
		sort.Strings(out.HeaderKeys)
	}
	return out
}

// maskSecret returns a non-reversible hint for a stored secret.
func maskSecret(secret string) string {
	if secret == "" {
		return ""
	}
	if len(secret) <= 8 {
		return "••••"
	}
	return "••••" + secret[len(secret)-4:]
}

// ApplySettings validates and persists a patch on the global config, then
// returns the refreshed view. Every setting lands in one write and one
// reload; on validation failure nothing is written.
func (b *Backend) ApplySettings(patch SettingsPatch) (SettingsView, error) {
	if b.cfg == nil {
		return SettingsView{}, fmt.Errorf("server config store unavailable")
	}
	cfg := b.cfg.Config()
	kv := map[string]any{}
	var removals []string
	wasBrowserEnabled := cfg.BrowserToolsEnabled()

	if patch.AgentProxy != nil {
		proxy := *patch.AgentProxy
		proxy.URL = strings.TrimSpace(proxy.URL)
		if proxy.Enabled {
			if err := validateProxyURL(proxy.URL); err != nil {
				return SettingsView{}, err
			}
		} else if proxy.URL != "" {
			if err := validateProxyURL(proxy.URL); err != nil {
				return SettingsView{}, err
			}
		}
		kv["agent_proxy"] = proxy
	}

	if patch.AgentVisionModel != nil {
		model := *patch.AgentVisionModel
		if model.Provider == "" || model.Model == "" {
			return SettingsView{}, fmt.Errorf("%w: agent_vision_model 需要 provider 与 model", ErrSettingsInvalid)
		}
		if !cfg.ModelSupportsImages(model.Provider, model.Model) &&
			!patchProvidersSupportImages(patch.Providers, model.Provider, model.Model) {
			return SettingsView{}, fmt.Errorf("%w: 模型 %s/%s 未声明 supports_images", ErrSettingsInvalid, model.Provider, model.Model)
		}
		kv["agent_vision_model"] = model
	}

	if patch.Options != nil {
		if patch.Options.BashAllowAll != nil {
			kv["options.bash_allow_all"] = *patch.Options.BashAllowAll
		}
		if patch.Options.ProjectMemorySync != nil {
			kv["options.project_memory_sync"] = *patch.Options.ProjectMemorySync
		}
	}

	for key, provider := range patch.Providers {
		if err := validateProviderKey(key); err != nil {
			return SettingsView{}, err
		}
		merged, err := mergeProvider(cfg, key, provider)
		if err != nil {
			return SettingsView{}, err
		}
		kv["providers."+key] = merged
	}

	for _, key := range patch.RemoveProviders {
		if err := validateProviderKey(key); err != nil {
			return SettingsView{}, err
		}
		removals = append(removals, "providers."+key)
	}

	// 删除 provider 时顺带清掉 recent_models 里指向它的历史条目，避免配置长期
	// 残留已失效的模型（TUI / 桌面端下拉都会读到它）。
	if len(patch.RemoveProviders) > 0 && len(cfg.RecentModels) > 0 {
		removed := make(map[string]bool, len(patch.RemoveProviders))
		for _, key := range patch.RemoveProviders {
			removed[key] = true
		}
		kept := make([]config.SelectedModel, 0, len(cfg.RecentModels))
		for _, model := range cfg.RecentModels {
			if !removed[model.Provider] {
				kept = append(kept, model)
			}
		}
		if len(kept) != len(cfg.RecentModels) {
			kv["recent_models"] = kept
		}
	}

	for name, mcp := range patch.MCP {
		if err := validateMCPName(name); err != nil {
			return SettingsView{}, err
		}
		if err := validateMCPConfig(name, mcp); err != nil {
			return SettingsView{}, err
		}
		kv["mcp."+name] = mergeMCPConfig(cfg, name, mcp)
	}

	for _, name := range patch.RemoveMCP {
		if err := validateMCPName(name); err != nil {
			return SettingsView{}, err
		}
		removals = append(removals, "mcp."+name)
	}

	if patch.WorkDirectories != nil {
		dirs, err := normalizeWorkDirectories(*patch.WorkDirectories)
		if err != nil {
			return SettingsView{}, err
		}
		kv["work_directories"] = dirs
	}

	if patch.Browser != nil {
		if err := patch.Browser.Validate(); err != nil {
			return SettingsView{}, fmt.Errorf("%w: %v", ErrSettingsInvalid, err)
		}
		kv["browser"] = patch.Browser.CloneWithDefaults()
	}

	// Reject unknown/hostile keys even though this handler builds the map
	// itself: the whitelist is the single source of truth for what a remote
	// client may write.
	for key := range kv {
		if !configKeyAllowed(key) {
			return SettingsView{}, fmt.Errorf("%w: %s", ErrConfigKeyNotAllowed, key)
		}
	}
	for _, key := range removals {
		if !configKeyAllowed(key) {
			return SettingsView{}, fmt.Errorf("%w: %s", ErrConfigKeyNotAllowed, key)
		}
	}

	if len(kv) > 0 {
		if err := b.cfg.SetConfigFields(config.ScopeGlobal, kv); err != nil {
			return SettingsView{}, err
		}
	}
	if len(removals) > 0 {
		if err := b.cfg.RemoveConfigFields(config.ScopeGlobal, removals); err != nil {
			return SettingsView{}, err
		}
	}

	// 每个 workspace 持有独立的 ConfigStore 快照（CreateWorkspace 时各读一次盘），
	// 写入 b.cfg 不会刷新它们，只能在各 store 自己的写方法后 autoReload。不显式
	// 重载的话，新增/修改的 provider 在运行中的 workspace 里始终不可见
	// （/providers 快照与 agent 模型构建读的都是 ws.Cfg），桌面端只能提示
	// 「重启 Agent 后生效」。这里一次性刷新所有存活 workspace。
	b.reloadLiveWorkspaceConfigs()

	// Toggling the browser tool changes the tool catalogue, which agents cache
	// in their coordinator; rebuild them so the tool appears/disappears without
	// a server restart.
	if patch.Browser != nil && b.cfg.Config().BrowserToolsEnabled() != wasBrowserEnabled {
		for _, ws := range b.ListWorkspaces() {
			if err := b.UpdateAgent(context.Background(), ws.ID); err != nil {
				slog.Warn("browser config: failed to rebuild agent tools", "workspace", ws.ID, "error", err)
			}
		}
	}

	b.publishAllConfigChanged()
	return b.SettingsView(), nil
}

// reloadLiveWorkspaceConfigs re-reads the global config file in every live
// workspace. Workspaces own independent ConfigStore snapshots and nothing
// propagates writes between stores, so a settings patch that only went through
// b.cfg stays invisible to running workspaces (GET /providers, agent model
// building) until they reload.
//
// The reloads run concurrently: each one may spend up to the provider model
// discovery timeout, and a serial loop pushed the response past the desktop
// client's 15s request timeout on multi-workspace servers. ConfigStore itself
// guards the process-global TIGERAGENT_* env window (PushPopTigerAgentEnv) so
// overlapping reloads restore the original environment exactly once.
//
// Failures are logged instead of returned: the patch is already on disk, and
// one workspace with an unreadable config must not fail the whole settings
// response.
func (b *Backend) reloadLiveWorkspaceConfigs() {
	if b.workspaces == nil {
		return
	}
	type workspaceStore struct {
		id    string
		store *config.ConfigStore
	}
	var targets []workspaceStore
	for id, ws := range b.workspaces.Seq2() {
		if ws == nil || ws.Cfg == nil {
			continue
		}
		targets = append(targets, workspaceStore{id: id, store: ws.Cfg})
	}
	var wg sync.WaitGroup
	wg.Add(len(targets))
	for _, target := range targets {
		go func(target workspaceStore) {
			defer wg.Done()
			if err := target.store.ReloadFromDisk(context.Background()); err != nil {
				slog.Warn("settings: failed to reload workspace config", "workspace", target.id, "error", err)
			}
		}(target)
	}
	wg.Wait()
}

// ProbeProxy verifies that rawURL can reach the public internet from the
// server host. An empty rawURL falls back to the currently configured proxy.
func (b *Backend) ProbeProxy(ctx context.Context, rawURL, target string) (ProxyTestResult, error) {
	if strings.TrimSpace(rawURL) == "" && b.cfg != nil {
		if cfg := b.cfg.Config().AgentProxy; cfg != nil {
			rawURL = cfg.URL
		}
	}
	rawURL = strings.TrimSpace(rawURL)
	if err := validateProxyURL(rawURL); err != nil {
		return ProxyTestResult{}, err
	}
	if strings.TrimSpace(target) == "" {
		target = defaultProxyProbeTarget
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	start := time.Now()
	latency, err := httpproxy.Probe(ctx, rawURL, target, 5*time.Second)
	if err != nil {
		return ProxyTestResult{OK: false, Via: rawURL, Target: target, Error: err.Error()}, nil
	}
	if latency <= 0 {
		latency = time.Since(start)
	}
	return ProxyTestResult{OK: true, LatencyMS: latency.Milliseconds(), Via: rawURL, Target: target}, nil
}

// publishAllConfigChanged notifies every live workspace that the global
// config changed, so each ConfigStore's cached snapshot is refreshed on the
// next request and connected clients reload their settings view.
func (b *Backend) publishAllConfigChanged() {
	if b.workspaces == nil {
		return
	}
	for _, ws := range b.workspaces.Seq2() {
		publishConfigChanged(ws)
	}
}

// patchProvidersSupportImages lets a single POST /v1/settings add a provider
// and select one of its image models in the same request (the migration
// import does exactly that).
func patchProvidersSupportImages(providers map[string]config.ProviderConfig, providerID, modelID string) bool {
	provider, ok := providers[providerID]
	if !ok {
		return false
	}
	for _, model := range provider.Models {
		if model.ID == modelID {
			return model.SupportsImages
		}
	}
	return false
}

// mergeMCPConfig keeps secrets and tool filters the desktop never sees. The
// view only exposes env/header keys with empty values, so an update that
// leaves those blank must not wipe the stored value; DisabledTools /
// EnabledTools are not editable in the desktop at all and always survive.
func mergeMCPConfig(cfg *config.Config, name string, patch config.MCPConfig) config.MCPConfig {
	existing, ok := cfg.MCP[name]
	if !ok {
		return patch
	}
	merged := existing
	merged.Type = patch.Type
	merged.Command = patch.Command
	merged.URL = patch.URL
	merged.Timeout = patch.Timeout
	merged.Disabled = patch.Disabled
	if len(patch.Args) > 0 {
		merged.Args = patch.Args
	}
	if len(patch.Env) > 0 {
		env := make(map[string]string, len(existing.Env)+len(patch.Env))
		for key, value := range existing.Env {
			env[key] = value
		}
		for key, value := range patch.Env {
			if value != "" {
				env[key] = value
			}
		}
		merged.Env = env
	}
	if len(patch.Headers) > 0 {
		headers := make(map[string]string, len(existing.Headers)+len(patch.Headers))
		for key, value := range existing.Headers {
			headers[key] = value
		}
		for key, value := range patch.Headers {
			if value != "" {
				headers[key] = value
			}
		}
		merged.Headers = headers
	}
	return merged
}

func validateProxyURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: 启用代理时必须填写代理地址", ErrSettingsInvalid)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: 代理地址解析失败: %v", ErrSettingsInvalid, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("%w: 代理地址需以 http://、https:// 或 socks5:// 开头", ErrSettingsInvalid)
	}
	if u.Host == "" {
		return fmt.Errorf("%w: 代理地址缺少主机", ErrSettingsInvalid)
	}
	if len(raw) > 2048 {
		return fmt.Errorf("%w: 代理地址过长", ErrSettingsInvalid)
	}
	return nil
}

func validateProviderKey(key string) error {
	if key == "" || strings.Contains(key, ".") {
		return fmt.Errorf("%w: 非法 provider key %q", ErrSettingsInvalid, key)
	}
	for _, r := range key {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return fmt.Errorf("%w: provider key %q 只能包含字母、数字、下划线与连字符", ErrSettingsInvalid, key)
	}
	return nil
}

func validateMCPName(name string) error {
	if name == "" || strings.Contains(name, ".") {
		return fmt.Errorf("%w: 非法 MCP 名称 %q", ErrSettingsInvalid, name)
	}
	return nil
}

func validateMCPConfig(name string, mcp config.MCPConfig) error {
	switch mcp.Type {
	case config.MCPStdio:
		if strings.TrimSpace(mcp.Command) == "" {
			return fmt.Errorf("%w: MCP %s 为 stdio 时必须填写 command", ErrSettingsInvalid, name)
		}
	case config.MCPHttp, config.MCPSSE:
		if strings.TrimSpace(mcp.URL) == "" {
			return fmt.Errorf("%w: MCP %s 为 %s 时必须填写 url", ErrSettingsInvalid, name, mcp.Type)
		}
	default:
		return fmt.Errorf("%w: MCP %s 的 type 必须是 stdio、http 或 sse", ErrSettingsInvalid, name)
	}
	return nil
}

// mergeProvider keeps the stored API key when the patch omits it, so the
// desktop can edit a provider without ever reading the secret back.
func mergeProvider(cfg *config.Config, key string, provider config.ProviderConfig) (config.ProviderConfig, error) {
	if cfg.Providers != nil {
		if existing, ok := cfg.Providers.Get(key); ok && provider.APIKey == "" {
			provider.APIKey = existing.APIKey
		}
	}
	if strings.TrimSpace(provider.BaseURL) == "" {
		return config.ProviderConfig{}, fmt.Errorf("%w: provider %s 缺少 base_url", ErrSettingsInvalid, key)
	}
	if len(provider.Models) == 0 {
		return config.ProviderConfig{}, fmt.Errorf("%w: provider %s 至少需要一个模型", ErrSettingsInvalid, key)
	}
	for i := range provider.Models {
		provider.Models[i].ID = strings.TrimSpace(provider.Models[i].ID)
		if provider.Models[i].ID == "" {
			return config.ProviderConfig{}, fmt.Errorf("%w: provider %s 的模型缺少 id", ErrSettingsInvalid, key)
		}
	}
	return provider, nil
}

// normalizeWorkDirectories validates paths on the server host, drops blanks,
// de-duplicates and guarantees exactly one default entry.
func normalizeWorkDirectories(in []config.WorkDirEntry) ([]config.WorkDirEntry, error) {
	out := make([]config.WorkDirEntry, 0, len(in))
	seen := map[string]bool{}
	for _, entry := range in {
		path := strings.TrimSpace(entry.Path)
		if path == "" {
			continue
		}
		abs, err := filepath.Abs(path)
		if err == nil {
			path = abs
		}
		// Dedupe on the symlink-resolved path (when it resolves) and, on
		// Windows, case-insensitively: "C:\Work" and "c:\work" are the same
		// directory there. The stored path keeps the caller's spelling.
		key := path
		if resolved, resolveErr := filepath.EvalSymlinks(path); resolveErr == nil {
			key = resolved
		}
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if seen[key] {
			continue
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			return nil, fmt.Errorf("%w: 工作目录在服务端不可用: %s", ErrSettingsInvalid, path)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: 工作目录不是目录: %s", ErrSettingsInvalid, path)
		}
		seen[key] = true
		out = append(out, config.WorkDirEntry{Path: path, IsDefault: entry.IsDefault})
	}
	if len(out) > 0 && !hasDefaultWorkDir(out) {
		out[0].IsDefault = true
	}
	if len(out) > 1 {
		count := 0
		for i := range out {
			if out[i].IsDefault {
				count++
				if count > 1 {
					out[i].IsDefault = false
				}
			}
		}
	}
	return out, nil
}

func hasDefaultWorkDir(dirs []config.WorkDirEntry) bool {
	for _, dir := range dirs {
		if dir.IsDefault {
			return true
		}
	}
	return false
}
