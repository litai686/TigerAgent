package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

type AdminError struct {
	Status  int
	Code    string
	Message string
}

func (e *AdminError) Error() string {
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

func adminError(status int, code, format string, args ...any) error {
	return &AdminError{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

type DesktopOptionsView struct {
	BashAllowAll      bool `json:"bash_allow_all"`
	ProjectMemorySync bool `json:"project_memory_sync"`
	AutoLSP           bool `json:"auto_lsp"`
}

type LocalModelView struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	CtxSize        int    `json:"ctx_size"`
	OutputTokens   int    `json:"output_tokens"`
	SupportsImages bool   `json:"supports_images"`
	CanReason      bool   `json:"can_reason"`
}

type LocalProviderView struct {
	BaseURL string         `json:"base_url"`
	Model   LocalModelView `json:"model"`
}

type DesktopConfigView struct {
	Revision         uint64             `json:"revision"`
	AgentVisionModel SelectedModel      `json:"agent_vision_model"`
	AgentProxy       AgentProxyConfig   `json:"agent_proxy"`
	Options          DesktopOptionsView `json:"options"`
	LocalProvider    *LocalProviderView `json:"local_provider"`
}

type DesktopOptionsPatch struct {
	BashAllowAll      *bool `json:"bash_allow_all,omitempty"`
	ProjectMemorySync *bool `json:"project_memory_sync,omitempty"`
	AutoLSP           *bool `json:"auto_lsp,omitempty"`
}

type LocalModelPatch struct {
	CtxSize        *int  `json:"ctx_size,omitempty"`
	OutputTokens   *int  `json:"output_tokens,omitempty"`
	SupportsImages *bool `json:"supports_images,omitempty"`
	CanReason      *bool `json:"can_reason,omitempty"`
}

type LocalProviderPatch struct {
	BaseURL *string          `json:"base_url,omitempty"`
	Model   *LocalModelPatch `json:"model,omitempty"`
}

type DesktopPatch struct {
	AgentVisionModel *SelectedModel       `json:"agent_vision_model,omitempty"`
	AgentProxy       *AgentProxyConfig    `json:"agent_proxy,omitempty"`
	Options          *DesktopOptionsPatch `json:"options,omitempty"`
	LocalProvider    *LocalProviderPatch  `json:"local_provider,omitempty"`
}

type ProviderView struct {
	Key            string `json:"key"`
	Name           string `json:"name"`
	BaseURL        string `json:"base_url"`
	APIKey         string `json:"api_key"`
	CtxSize        int    `json:"ctx_size"`
	ModelID        string `json:"model_id"`
	SupportsImages bool   `json:"supports_images"`
	CanReason      bool   `json:"can_reason"`
}

type ProviderPatch struct {
	Name           string `json:"name"`
	BaseURL        string `json:"base_url"`
	APIKey         string `json:"api_key"`
	ModelID        string `json:"model_id"`
	CtxSize        int    `json:"ctx_size"`
	SupportsImages bool   `json:"supports_images"`
	CanReason      bool   `json:"can_reason"`
}

type BrowserConfigView struct {
	Revision uint64        `json:"revision"`
	Browser  BrowserConfig `json:"browser"`
}

type BrowserPatch struct {
	Enabled           *bool     `json:"enabled,omitempty"`
	Headless          *bool     `json:"headless,omitempty"`
	Executable        *string   `json:"executable,omitempty"`
	AllowedHosts      *[]string `json:"allowed_hosts,omitempty"`
	AllowFile         *bool     `json:"allow_file,omitempty"`
	IdleTimeoutSec    *int      `json:"idle_timeout_sec,omitempty"`
	MaxSessions       *int      `json:"max_sessions,omitempty"`
	NoSandbox         *bool     `json:"no_sandbox,omitempty"`
	MaxConsoleEntries *int      `json:"max_console_entries,omitempty"`
	MaxNetworkEntries *int      `json:"max_network_entries,omitempty"`
	ProfileDir        *string   `json:"profile_dir,omitempty"`
	ManagedDownload   *string   `json:"managed_download,omitempty"`
	ManagedDeps       *string   `json:"managed_deps,omitempty"`
}

func (s *ConfigStore) ReadBrowserConfig() BrowserConfigView {
	view := BrowserConfigView{Revision: s.Revision()}
	if cfg := s.Config(); cfg != nil && cfg.Browser != nil {
		view.Browser = *cfg.Browser
		view.Browser.AllowedHosts = append([]string(nil), cfg.Browser.AllowedHosts...)
	}
	view.Browser.applyDefaults()
	return view
}

func (s *ConfigStore) ApplyBrowserPatch(p BrowserPatch) (bool, error) {
	if p.ManagedDownload != nil && !validManagedPolicy(*p.ManagedDownload) {
		return false, adminError(http.StatusBadRequest, "config:browser_invalid", "managed_download must be ask, auto, or off")
	}
	if p.ManagedDeps != nil && !validManagedPolicy(*p.ManagedDeps) {
		return false, adminError(http.StatusBadRequest, "config:browser_invalid", "managed_deps must be ask, auto, or off")
	}
	if p.MaxSessions != nil && (*p.MaxSessions < 1 || *p.MaxSessions > 10) {
		return false, adminError(http.StatusBadRequest, "config:browser_invalid", "max_sessions must be between 1 and 10")
	}
	hasChange := p.Enabled != nil || p.Headless != nil || p.Executable != nil || p.AllowedHosts != nil ||
		p.AllowFile != nil || p.IdleTimeoutSec != nil || p.MaxSessions != nil || p.NoSandbox != nil ||
		p.MaxConsoleEntries != nil || p.MaxNetworkEntries != nil || p.ProfileDir != nil ||
		p.ManagedDownload != nil || p.ManagedDeps != nil
	if !hasChange {
		return false, nil
	}

	_, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		browserMap, _ := root["browser"].(map[string]any)
		if browserMap == nil {
			browserMap = make(map[string]any)
		}
		set := func(key string, value any) { browserMap[key] = value }
		if p.Enabled != nil {
			set("enabled", *p.Enabled)
		}
		if p.Headless != nil {
			set("headless", *p.Headless)
		}
		if p.Executable != nil {
			set("executable", *p.Executable)
		}
		if p.AllowedHosts != nil {
			set("allowed_hosts", *p.AllowedHosts)
		}
		if p.AllowFile != nil {
			set("allow_file", *p.AllowFile)
		}
		if p.IdleTimeoutSec != nil {
			set("idle_timeout_sec", *p.IdleTimeoutSec)
		}
		if p.MaxSessions != nil {
			set("max_sessions", *p.MaxSessions)
		}
		if p.NoSandbox != nil {
			set("no_sandbox", *p.NoSandbox)
		}
		if p.MaxConsoleEntries != nil {
			set("max_console_entries", *p.MaxConsoleEntries)
		}
		if p.MaxNetworkEntries != nil {
			set("max_network_entries", *p.MaxNetworkEntries)
		}
		if p.ProfileDir != nil {
			set("profile_dir", *p.ProfileDir)
		}
		if p.ManagedDownload != nil {
			set("managed_download", *p.ManagedDownload)
		}
		if p.ManagedDeps != nil {
			set("managed_deps", *p.ManagedDeps)
		}
		root["browser"] = browserMap
		return true, nil
	})
	return changed, err
}

func validManagedPolicy(value string) bool {
	switch value {
	case "ask", "auto", "off":
		return true
	default:
		return false
	}
}

type MCPPatch struct {
	OriginalName string            `json:"original_name,omitempty"`
	Name         string            `json:"name"`
	Type         string            `json:"type"`
	Command      string            `json:"command,omitempty"`
	Args         []string          `json:"args,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	URL          string            `json:"url,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Timeout      int               `json:"timeout,omitempty"`
	Disabled     bool              `json:"disabled,omitempty"`
}

const (
	builtinVisionProvider    = "tigerAgent"
	builtinVisionModel       = DisplayModelName
	legacyVisionModel        = "admImage-model"
	defaultLocalOutputTokens = 7680
	defaultLocalModelID      = "localModel"
	defaultLocalModelName    = "Local Model"
)

const defaultLocalCtx = SettingsDefaultCtxSize

var defaultLocalBaseURL = fmt.Sprintf("http://%s:%d/v1", SettingsDefaultHost, SettingsDefaultPort)

func defaultLocalModelMap() map[string]any {
	return map[string]any{
		"id":                 defaultLocalModelID,
		"name":               defaultLocalModelName,
		"ctx_size":           defaultLocalCtx,
		"context_window":     defaultLocalCtx,
		"output_tokens":      defaultLocalOutputTokens,
		"default_max_tokens": defaultLocalOutputTokens,
		"supports_images":    false,
		"can_reason":         false,
	}
}

func defaultLocalProviderMap() map[string]any {
	return map[string]any{
		"type":     "openai-compat",
		"name":     "Local",
		"base_url": defaultLocalBaseURL,
		"models":   []any{defaultLocalModelMap()},
	}
}

var providerKeyRE = regexp.MustCompile(`^[a-z0-9]+$`)

func (s *ConfigStore) GlobalRaw() (map[string]any, error) {
	path := s.globalDataPath
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("read config file: %w", err)
	}
	root, err := decodeConfigObject(data)
	if err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	return root, nil
}

func (s *ConfigStore) UpdateGlobalRaw(fn func(root map[string]any) (bool, error)) (revision uint64, changed bool, err error) {
	unlock, err := s.lockConfig(ScopeGlobal)
	if err != nil {
		return s.Revision(), false, err
	}
	path, err := s.configPath(ScopeGlobal)
	if err != nil {
		unlock()
		return s.Revision(), false, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			unlock()
			return s.Revision(), false, fmt.Errorf("read config file: %w", err)
		}
		data = []byte("{}")
	}
	root, err := decodeConfigObject(data)
	if err != nil {
		unlock()
		return s.Revision(), false, fmt.Errorf("config file %s: %w", path, err)
	}
	before, _ := json.Marshal(root)

	shouldWrite, err := fn(root)
	if err != nil {
		unlock()
		return s.Revision(), false, err
	}
	if !shouldWrite {
		unlock()
		return s.Revision(), false, nil
	}

	after, err := json.Marshal(root)
	if err != nil {
		unlock()
		return s.Revision(), false, fmt.Errorf("encode config: %w", err)
	}
	if bytes.Equal(before, after) {
		unlock()
		return s.Revision(), false, nil
	}

	buf, err := encodeConfigRoot(root)
	if err != nil {
		unlock()
		return s.Revision(), false, fmt.Errorf("encode config: %w", err)
	}
	if err := writeConfigFile(path, buf); err != nil {
		unlock()
		return s.Revision(), false, err
	}
	unlock()

	if err := s.autoReload(context.Background()); err != nil {
		return s.Revision(), true, adminError(http.StatusInternalServerError, "config:reload_failed", "配置已写入，但重新加载失败: %v", err)
	}
	return s.Revision(), true, nil
}

// withGlobalConfigLock runs fn while holding the same cross-process lock as
// ConfigStore.atomicWrite, so CLI repair/migration cannot race server writes.
func withGlobalConfigLock(fn func() error) error {
	store := &ConfigStore{globalDataPath: GlobalConfigData()}
	unlock, err := store.lockConfig(ScopeGlobal)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

func (s *ConfigStore) ReadDesktopConfig() (DesktopConfigView, error) {
	root, err := s.GlobalRaw()
	if err != nil {
		return DesktopConfigView{}, err
	}
	view := desktopView(root)
	view.Revision = s.Revision()
	return view, nil
}

func desktopView(root map[string]any) DesktopConfigView {
	vision := SelectedModel{Provider: builtinVisionProvider, Model: builtinVisionModel}
	if m, ok := object(root["agent_vision_model"]); ok {
		v := SelectedModel{Provider: stringValue(m["provider"]), Model: stringValue(m["model"])}
		vision = normalizeVision(root, v)
	}
	proxy := AgentProxyConfig{}
	if m, ok := object(root["agent_proxy"]); ok {
		proxy.Enabled = boolValue(m["enabled"])
		proxy.URL = stringValue(m["url"])
	}
	options := DesktopOptionsView{BashAllowAll: false, ProjectMemorySync: true, AutoLSP: false}
	if m, ok := object(root["options"]); ok {
		if v, ok := boolOK(m["bash_allow_all"]); ok {
			options.BashAllowAll = v
		}
		if v, ok := boolOK(m["project_memory_sync"]); ok {
			options.ProjectMemorySync = v
		}
		if v, ok := boolOK(m["auto_lsp"]); ok {
			options.AutoLSP = v
		}
	}
	var local *LocalProviderView
	if providers, ok := object(root["providers"]); ok {
		if m, ok := object(providers["local"]); ok {
			local = localProviderView(m)
		}
	}
	return DesktopConfigView{
		AgentVisionModel: vision,
		AgentProxy:       proxy,
		Options:          options,
		LocalProvider:    local,
	}
}

func (s *ConfigStore) ApplyDesktopPatch(p DesktopPatch) (bool, error) {
	_, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		if p.AgentVisionModel != nil {
			if err := validateVision(root, *p.AgentVisionModel); err != nil {
				return false, err
			}
			vision := normalizeVision(root, *p.AgentVisionModel)
			root["agent_vision_model"] = map[string]any{
				"provider": vision.Provider,
				"model":    vision.Model,
			}
		}
		if p.AgentProxy != nil {
			if err := validateProxy(*p.AgentProxy); err != nil {
				return false, err
			}
			root["agent_proxy"] = map[string]any{
				"enabled": p.AgentProxy.Enabled,
				"url":     p.AgentProxy.URL,
			}
		}
		if p.Options != nil {
			opts, err := ensureObject(root, "options")
			if err != nil {
				return false, err
			}
			if p.Options.BashAllowAll != nil {
				opts["bash_allow_all"] = *p.Options.BashAllowAll
			}
			if p.Options.ProjectMemorySync != nil {
				opts["project_memory_sync"] = *p.Options.ProjectMemorySync
			}
			if p.Options.AutoLSP != nil {
				opts["auto_lsp"] = *p.Options.AutoLSP
			}
		}
		if p.LocalProvider != nil {
			if err := applyLocalProvider(root, *p.LocalProvider); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return changed, err
}

func applyLocalProvider(root map[string]any, p LocalProviderPatch) error {
	local, err := ensureLocalProvider(root)
	if err != nil {
		return err
	}
	if p.BaseURL != nil {
		if err := validateBaseURL(*p.BaseURL); err != nil {
			return err
		}
		local["base_url"] = *p.BaseURL
	}
	models, ok := array(local["models"])
	if !ok || models == nil {
		models = []any{}
	}
	var model map[string]any
	if len(models) > 0 {
		model, _ = object(models[0])
	}
	if model == nil {
		model = map[string]any{}
	}
	if p.Model != nil {
		ctx := intValue(model["ctx_size"])
		if ctx == 0 {
			ctx = intValue(model["context_window"])
		}
		if p.Model.CtxSize != nil {
			ctx = *p.Model.CtxSize
		}
		if ctx <= 0 {
			ctx = defaultLocalCtx
		}
		output := intValue(model["output_tokens"])
		if output == 0 {
			output = intValue(model["default_max_tokens"])
		}
		if p.Model.OutputTokens != nil {
			output = *p.Model.OutputTokens
		}
		if output <= 0 {
			output = int(float64(ctx)*0.3 + 0.5)
		}
		supports := boolValue(model["supports_images"])
		if p.Model.SupportsImages != nil {
			supports = *p.Model.SupportsImages
		}
		canReason := boolValue(model["can_reason"])
		if p.Model.CanReason != nil {
			canReason = *p.Model.CanReason
		}
		model["id"] = "localModel"
		model["name"] = "Local Model"
		model["ctx_size"] = ctx
		model["context_window"] = ctx
		model["output_tokens"] = output
		model["default_max_tokens"] = output
		model["supports_images"] = supports
		setCanReason(model, canReason)
	}
	if len(models) == 0 {
		models = append(models, defaultLocalModelMap())
	} else {
		models[0] = model
	}
	local["models"] = models
	local["type"] = "openai-compat"
	local["name"] = "Local"
	if stringValue(local["base_url"]) == "" {
		local["base_url"] = defaultLocalBaseURL
	}
	return nil
}

func localProviderView(m map[string]any) *LocalProviderView {
	view := &LocalProviderView{
		BaseURL: stringValue(m["base_url"]),
		Model: LocalModelView{
			ID:   "localModel",
			Name: "Local Model",
		},
	}
	models, _ := array(m["models"])
	if len(models) == 0 {
		return view
	}
	model, _ := object(models[0])
	if model == nil {
		return view
	}
	if id := stringValue(model["id"]); id != "" {
		view.Model.ID = id
	}
	if name := stringValue(model["name"]); name != "" {
		view.Model.Name = name
	}
	view.Model.CtxSize = intValue(model["ctx_size"])
	if view.Model.CtxSize == 0 {
		view.Model.CtxSize = intValue(model["context_window"])
	}
	view.Model.OutputTokens = intValue(model["output_tokens"])
	if view.Model.OutputTokens == 0 {
		view.Model.OutputTokens = intValue(model["default_max_tokens"])
	}
	view.Model.SupportsImages = boolValue(model["supports_images"])
	view.Model.CanReason = boolValue(model["can_reason"])
	return view
}

func (s *ConfigStore) ListProviders() ([]ProviderView, error) {
	root, err := s.GlobalRaw()
	if err != nil {
		return nil, err
	}
	var out []ProviderView
	providers, _ := object(root["providers"])
	for key, value := range providers {
		if key == "local" {
			continue
		}
		m, ok := object(value)
		if !ok {
			continue
		}
		out = append(out, providerView(key, m))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if out == nil {
		out = []ProviderView{}
	}
	return out, nil
}

func providerView(key string, m map[string]any) ProviderView {
	view := ProviderView{
		Key:     key,
		Name:    stringValue(m["name"]),
		BaseURL: stringValue(m["base_url"]),
		APIKey:  stringValue(m["api_key"]),
	}
	models, _ := array(m["models"])
	if len(models) > 0 {
		if model, ok := object(models[0]); ok {
			view.ModelID = stringValue(model["id"])
			view.CtxSize = intValue(model["ctx_size"])
			if view.CtxSize == 0 {
				view.CtxSize = intValue(model["context_window"])
			}
			view.SupportsImages = boolValue(model["supports_images"])
			view.CanReason = boolValue(model["can_reason"])
		}
	}
	return view
}

func (s *ConfigStore) UpsertProvider(key string, p ProviderPatch) (created bool, changed bool, err error) {
	if !providerKeyRE.MatchString(key) {
		return false, false, adminError(http.StatusBadRequest, "config:invalid_provider", "provider key %q 非法", key)
	}
	if strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.APIKey) == "" || strings.TrimSpace(p.ModelID) == "" {
		return false, false, adminError(http.StatusBadRequest, "config:invalid_provider", "name/api_key/model_id 不能为空")
	}
	if err := validateBaseURL(p.BaseURL); err != nil {
		return false, false, err
	}
	if p.CtxSize <= 0 {
		return false, false, adminError(http.StatusBadRequest, "config:invalid_provider", "ctx_size 必须大于 0")
	}
	_, changed, err = s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		providers, err := ensureObject(root, "providers")
		if err != nil {
			return false, err
		}
		if _, err := ensureLocalProvider(root); err != nil {
			return false, err
		}
		raw, exists := object(providers[key])
		if !exists || raw == nil {
			created = true
			raw = map[string]any{"type": "openai-compat"}
			providers[key] = raw
		}
		raw["name"] = p.Name
		raw["base_url"] = p.BaseURL
		raw["api_key"] = p.APIKey
		if stringValue(raw["type"]) == "" {
			raw["type"] = "openai-compat"
		}
		models, _ := array(raw["models"])
		if models == nil {
			models = []any{}
		}
		var model map[string]any
		if len(models) > 0 {
			model, _ = object(models[0])
		}
		if model == nil {
			model = map[string]any{}
		}
		model["id"] = p.ModelID
		model["name"] = p.Name
		model["ctx_size"] = p.CtxSize
		model["context_window"] = p.CtxSize
		model["supports_images"] = p.SupportsImages
		setCanReason(model, p.CanReason)
		if len(models) == 0 {
			models = append(models, model)
		} else {
			models[0] = model
		}
		raw["models"] = models
		return true, nil
	})
	return created, changed, err
}

func (s *ConfigStore) DeleteProvider(key string) (changed bool, activeModelCleared bool, err error) {
	if !providerKeyRE.MatchString(key) {
		return false, false, adminError(http.StatusBadRequest, "config:invalid_provider", "provider key %q 非法", key)
	}
	_, changed, err = s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		providers, err := ensureObject(root, "providers")
		if err != nil {
			return false, err
		}
		if _, ok := providers[key]; !ok {
			return false, adminError(http.StatusNotFound, "config:provider_not_found", "未找到 provider %q", key)
		}
		delete(providers, key)
		recent, _ := array(root["recent_models"])
		filtered := make([]any, 0, len(recent))
		for _, item := range recent {
			m, _ := object(item)
			if m != nil && stringValue(m["provider"]) == key {
				continue
			}
			filtered = append(filtered, item)
		}
		if len(filtered) != len(recent) {
			root["recent_models"] = filtered
		}
		if model, ok := object(root["model"]); ok && stringValue(model["provider"]) == key {
			delete(root, "model")
			activeModelCleared = true
			if _, err := ensureLocalProvider(root); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return changed, activeModelCleared, err
}

func (s *ConfigStore) ListMCP() ([]map[string]any, error) {
	root, err := s.GlobalRaw()
	if err != nil {
		return nil, err
	}
	mcp, _ := object(root["mcp"])
	out := make([]map[string]any, 0, len(mcp))
	for name, value := range mcp {
		m, ok := object(value)
		if !ok {
			continue
		}
		entry := make(map[string]any, len(m)+1)
		for k, v := range m {
			entry[k] = v
		}
		entry["name"] = name
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		return stringValue(out[i]["name"]) < stringValue(out[j]["name"])
	})
	return out, nil
}

func (s *ConfigStore) UpsertMCP(p MCPPatch) (bool, error) {
	p.Name = strings.TrimSpace(p.Name)
	p.OriginalName = strings.TrimSpace(p.OriginalName)
	if p.Name == "" {
		return false, adminError(http.StatusBadRequest, "config:invalid_mcp", "name 不能为空")
	}
	if err := validateMCP(p); err != nil {
		return false, err
	}
	_, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		mcp, err := ensureObject(root, "mcp")
		if err != nil {
			return false, err
		}
		original := p.OriginalName
		if original == "" {
			if _, exists := mcp[p.Name]; exists {
				return false, adminError(http.StatusConflict, "config:mcp_exists", "MCP %q 已存在", p.Name)
			}
			mcp[p.Name] = mcpEntry(p)
			return true, nil
		}
		existing, ok := object(mcp[original])
		if !ok || existing == nil {
			return false, adminError(http.StatusNotFound, "config:mcp_not_found", "未找到 MCP %q", original)
		}
		if original != p.Name {
			if _, exists := mcp[p.Name]; exists {
				return false, adminError(http.StatusConflict, "config:mcp_exists", "MCP %q 已存在", p.Name)
			}
		}
		entry := make(map[string]any, len(existing))
		for k, v := range existing {
			entry[k] = v
		}
		applyMCPPatch(entry, p)
		if original != p.Name {
			delete(mcp, original)
		}
		mcp[p.Name] = entry
		return true, nil
	})
	return changed, err
}

func (s *ConfigStore) RemoveMCP(name string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, adminError(http.StatusBadRequest, "config:invalid_mcp", "name 不能为空")
	}
	_, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		mcp, err := ensureObject(root, "mcp")
		if err != nil {
			return false, err
		}
		if _, ok := mcp[name]; !ok {
			return false, adminError(http.StatusNotFound, "config:mcp_not_found", "未找到 MCP %q", name)
		}
		delete(mcp, name)
		return true, nil
	})
	return changed, err
}

func (s *ConfigStore) SetGlobalModel(model SelectedModel) (bool, error) {
	if strings.TrimSpace(model.Provider) == "" || strings.TrimSpace(model.Model) == "" {
		return false, adminError(http.StatusBadRequest, "config:invalid_model", "provider/model 不能为空")
	}
	model = normalizeBuiltinSelection(model)
	_, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		if model.Provider == "local" {
			if _, err := ensureLocalProvider(root); err != nil {
				return false, err
			}
		}
		current, _ := object(root["model"])
		if current != nil &&
			stringValue(current["provider"]) == model.Provider &&
			stringValue(current["model"]) == model.Model {
			return false, nil
		}
		root["model"] = map[string]any{
			"provider":          model.Provider,
			"model":             model.Model,
			"reasoning_effort":  model.ReasoningEffort,
			"think":             model.Think,
			"thinking":          model.Thinking,
			"temperature":       model.Temperature,
			"top_p":             model.TopP,
			"top_k":             model.TopK,
			"frequency_penalty": model.FrequencyPenalty,
			"presence_penalty":  model.PresencePenalty,
			"provider_options":  model.ProviderOptions,
		}
		updateRecentModelsRaw(root, model)
		return true, nil
	})
	return changed, err
}

func updateRecentModelsRaw(root map[string]any, model SelectedModel) {
	recent, _ := array(root["recent_models"])
	out := []any{map[string]any{"provider": model.Provider, "model": model.Model}}
	for _, item := range recent {
		m, _ := object(item)
		if m != nil && stringValue(m["provider"]) == model.Provider && stringValue(m["model"]) == model.Model {
			continue
		}
		out = append(out, item)
	}
	if len(out) > 5 {
		out = out[:5]
	}
	root["recent_models"] = out
}

func ensureLocalProvider(root map[string]any) (map[string]any, error) {
	providers, err := ensureObject(root, "providers")
	if err != nil {
		return nil, err
	}
	local, ok := object(providers["local"])
	if !ok || local == nil {
		local = defaultLocalProviderMap()
		providers["local"] = local
	}
	if stringValue(local["type"]) == "" {
		local["type"] = "openai-compat"
	}
	if stringValue(local["name"]) == "" {
		local["name"] = "Local"
	}
	if stringValue(local["base_url"]) == "" {
		local["base_url"] = defaultLocalBaseURL
	}
	if models, ok := array(local["models"]); !ok || len(models) == 0 {
		local["models"] = []any{defaultLocalModelMap()}
	}
	return local, nil
}

func mcpEntry(p MCPPatch) map[string]any {
	entry := map[string]any{"type": p.Type}
	applyMCPPatch(entry, p)
	return entry
}

func applyMCPPatch(entry map[string]any, p MCPPatch) {
	entry["type"] = p.Type
	entry["command"] = p.Command
	entry["args"] = p.Args
	entry["env"] = p.Env
	entry["url"] = p.URL
	entry["headers"] = p.Headers
	entry["timeout"] = p.Timeout
	entry["disabled"] = p.Disabled
}

func validateMCP(p MCPPatch) error {
	switch p.Type {
	case "stdio":
		if strings.TrimSpace(p.Command) == "" {
			return adminError(http.StatusBadRequest, "config:invalid_mcp", "stdio MCP 必须提供 command")
		}
	case "http", "sse":
		if _, err := url.ParseRequestURI(strings.TrimSpace(p.URL)); err != nil || strings.TrimSpace(p.URL) == "" {
			return adminError(http.StatusBadRequest, "config:invalid_mcp", "%s MCP 必须提供合法 url", p.Type)
		}
	default:
		return adminError(http.StatusBadRequest, "config:invalid_mcp", "MCP type 必须是 stdio/http/sse")
	}
	return nil
}

func validateProxy(proxy AgentProxyConfig) error {
	if !proxy.Enabled {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(proxy.URL))
	if err != nil || u.Host == "" {
		return adminError(http.StatusBadRequest, "config:invalid_proxy", "代理地址非法")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return nil
	default:
		return adminError(http.StatusBadRequest, "config:invalid_proxy", "代理协议不支持: %s", u.Scheme)
	}
}

func validateBaseURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return adminError(http.StatusBadRequest, "config:invalid_provider", "base_url 非法")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return adminError(http.StatusBadRequest, "config:invalid_provider", "base_url 只支持 http/https")
	}
	return nil
}

func isLegacyBuiltinModel(model string) bool {
	return model == legacyDisplayModelName || model == legacyVisionModel
}

func normalizeBuiltinSelection(m SelectedModel) SelectedModel {
	if m.Provider == builtinVisionProvider && isLegacyBuiltinModel(m.Model) {
		m.Model = builtinVisionModel
	}
	return m
}

func normalizeLegacyBuiltinModels(cfg *Config) {
	cfg.ActiveModel = normalizeBuiltinSelection(cfg.ActiveModel)
	if cfg.AgentVisionModel != nil {
		v := normalizeBuiltinSelection(*cfg.AgentVisionModel)
		cfg.AgentVisionModel = &v
	}
	for i := range cfg.RecentModels {
		cfg.RecentModels[i] = normalizeBuiltinSelection(cfg.RecentModels[i])
	}
}

func normalizeVision(root map[string]any, v SelectedModel) SelectedModel {
	if v.Provider == "" || v.Model == "" {
		return SelectedModel{Provider: builtinVisionProvider, Model: builtinVisionModel}
	}
	v = normalizeBuiltinSelection(v)
	if v.Provider == builtinVisionProvider && v.Model == builtinVisionModel {
		return v
	}
	providers, _ := object(root["providers"])
	if p, ok := object(providers[v.Provider]); ok {
		models, _ := array(p["models"])
		for _, item := range models {
			m, _ := object(item)
			if m != nil && stringValue(m["id"]) == v.Model && boolValue(m["supports_images"]) {
				return v
			}
		}
	}
	return SelectedModel{Provider: builtinVisionProvider, Model: builtinVisionModel}
}

func validateVision(root map[string]any, v SelectedModel) error {
	if v.Provider == "" || v.Model == "" {
		return nil
	}
	if v.Provider == builtinVisionProvider && (v.Model == builtinVisionModel || isLegacyBuiltinModel(v.Model)) {
		return nil
	}
	providers, _ := object(root["providers"])
	if p, ok := object(providers[v.Provider]); ok {
		models, _ := array(p["models"])
		for _, item := range models {
			m, _ := object(item)
			if m != nil && stringValue(m["id"]) == v.Model && boolValue(m["supports_images"]) {
				return nil
			}
		}
	}
	return adminError(http.StatusBadRequest, "config:invalid_vision_model", "视觉模型 %s/%s 未配置或不支持图片", v.Provider, v.Model)
}

func setCanReason(model map[string]any, canReason bool) {
	model["can_reason"] = canReason
	if canReason {
		model["reasoning_levels"] = []any{"low", "medium", "high"}
		model["default_reasoning_effort"] = "medium"
	} else {
		delete(model, "reasoning_levels")
		delete(model, "default_reasoning_effort")
	}
}

func ensureObject(root map[string]any, key string) (map[string]any, error) {
	if existing, ok := object(root[key]); ok && existing != nil {
		return existing, nil
	}
	created := map[string]any{}
	root[key] = created
	return created, nil
}

func object(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

func array(v any) ([]any, bool) {
	a, ok := v.([]any)
	return a, ok
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func boolValue(v any) bool {
	b, _ := boolOK(v)
	return b
}

func boolOK(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

func intValue(v any) int {
	switch n := v.(type) {
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case string:
		var out int
		_, _ = fmt.Sscanf(n, "%d", &out)
		return out
	default:
		return 0
	}
}

type FileStatus struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Valid  bool   `json:"valid"`
	Error  string `json:"error,omitempty"`
}

type GlobalConfigStatus struct {
	Main   FileStatus `json:"main"`
	Backup FileStatus `json:"backup"`
	Action string     `json:"action"`
}

func fileStatus(path string) FileStatus {
	status := FileStatus{Path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			status.Error = err.Error()
		}
		return status
	}
	status.Exists = true
	if _, err := decodeConfigObject(data); err != nil {
		status.Error = err.Error()
		return status
	}
	status.Valid = true
	return status
}

func CheckGlobalConfig() GlobalConfigStatus {
	main := GlobalConfigData()
	status := GlobalConfigStatus{
		Main:   fileStatus(main),
		Backup: fileStatus(main + ".bak"),
	}
	switch {
	case status.Main.Valid:
		status.Action = "none"
	case status.Backup.Valid:
		status.Action = "restore"
	default:
		status.Action = "manual"
	}
	return status
}

func RestoreGlobalFromBackup() error {
	return withGlobalConfigLock(restoreGlobalFromBackupLocked)
}

func restoreGlobalFromBackupLocked() error {
	main := GlobalConfigData()
	backup := main + ".bak"
	data, err := os.ReadFile(backup)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(data)
	if _, err := decodeConfigObject(trimmed); err != nil {
		return fmt.Errorf("backup %s: %w", backup, err)
	}
	if err := atomicWriteFile(main, trimmed, 0o600); err != nil {
		return err
	}
	return nil
}

func MigrateLegacyGlobalConfig() error {
	if runtime.GOOS != "windows" {
		return nil
	}
	return withGlobalConfigLock(migrateLegacyGlobalConfigLocked)
}

func migrateLegacyGlobalConfigLocked() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	legacy := filepath.Join(home, ".config", "admAgent", "admAgent.json")
	main := GlobalConfigData()
	if legacy == main {
		return nil
	}
	legacyData, err := os.ReadFile(legacy)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	legacyRoot, err := decodeConfigObject(legacyData)
	if err != nil {
		return err
	}
	if boolValue(legacyRoot["migrated_to_localappdata"]) {
		return nil
	}
	mainRoot := map[string]any{}
	if mainData, err := os.ReadFile(main); err == nil {
		mainRoot, err = decodeConfigObject(mainData)
		if err != nil {
			return err
		}
	}
	mergeMissing(mainRoot, legacyRoot)
	buf, err := encodeConfigRoot(mainRoot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(main), 0o755); err != nil {
		return err
	}
	if err := atomicWriteFile(main, buf, 0o600); err != nil {
		return err
	}
	backup := filepath.Join(filepath.Dir(legacy), "admAgent.json.migrated.bak")
	if _, err := os.Stat(backup); os.IsNotExist(err) {
		if err := os.WriteFile(backup, legacyData, 0o600); err != nil {
			return err
		}
	}
	return os.WriteFile(legacy, []byte("{\"migrated_to_localappdata\": true}\n"), 0o600)
}

func decodeConfigObject(data []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("config file is empty")
	}
	if !json.Valid(trimmed) {
		return nil, fmt.Errorf("config file contains invalid JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("decode config file: %w", err)
	}
	if root == nil {
		return nil, fmt.Errorf("config root must be a JSON object")
	}
	return root, nil
}

func mergeMissing(dst, src map[string]any) {
	for k, v := range src {
		if k == "migrated_to_localappdata" {
			continue
		}
		existing, ok := dst[k]
		if !ok {
			dst[k] = v
			continue
		}
		dm, dok := existing.(map[string]any)
		sm, sok := v.(map[string]any)
		if dok && sok {
			mergeMissing(dm, sm)
		}
	}
}
