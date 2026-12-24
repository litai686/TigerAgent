package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

type settingsMutationResult struct {
	Revision     uint64   `json:"revision"`
	Changed      bool     `json:"changed"`
	ReloadErrors []string `json:"reload_errors"`
}

func requireLocalSettingsRequest(c *controllerV1, w http.ResponseWriter, r *http.Request) bool {
	if c.server.localRequest(r) || c.server.hasWebSession(r) {
		return true
	}
	jsonError(w, http.StatusForbidden, "[settings:local_only] 设置接口只允许本地访问")
	return false
}

func (c *controllerV1) settingsStore(w http.ResponseWriter, r *http.Request) (*config.ConfigStore, bool) {
	store := c.backend.Config()
	if store == nil {
		jsonError(w, http.StatusInternalServerError, "[settings:read_failed] 配置存储不可用")
		return nil, false
	}
	return store, true
}

// decodeSettingsBody decodes a /v1/settings body and reports malformed JSON
// with the [settings:invalid_field] token required by the settings error
// contract instead of the legacy config decode message.
func (c *controllerV1) decodeSettingsBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		c.server.logError(r, "Failed to decode request", "error", err)
		jsonError(w, http.StatusBadRequest, "[settings:invalid_field] 请求体解析失败")
		return false
	}
	return true
}

func (c *controllerV1) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	if !requireLocalSettingsRequest(c, w, r) {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		c.server.logError(r, "Failed to read request", "error", err)
		jsonError(w, http.StatusBadRequest, "[settings:invalid_field] 读取请求体失败")
		return
	}
	patch, err := config.ParseSettingsPatch(body)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	result, err := c.backend.ApplySettingsPatch(r.Context(), patch)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	reloadErrors := result.ReloadErrors
	if reloadErrors == nil {
		reloadErrors = []string{}
	}
	jsonEncode(w, settingsMutationResult{
		Revision:     result.Revision,
		Changed:      result.Changed,
		ReloadErrors: reloadErrors,
	})
}

func (c *controllerV1) handlePostSettingsImport(w http.ResponseWriter, r *http.Request) {
	if !requireLocalSettingsRequest(c, w, r) {
		return
	}
	var req struct {
		Source string          `json:"source"`
		Config json.RawMessage `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		c.server.logError(r, "Failed to decode request", "error", err)
		jsonError(w, http.StatusBadRequest, "[settings:invalid_field] 请求体解析失败")
		return
	}
	legacy := map[string]any{}
	if trimmed := bytes.TrimSpace(req.Config); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&legacy); err != nil {
			jsonError(w, http.StatusBadRequest, "[settings:invalid_field] config 必须是 JSON 对象")
			return
		}
	}
	result, err := c.backend.ImportLegacyDesktopSettings(r.Context(), req.Source, legacy)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, result)
}

func (c *controllerV1) handleGetSettingsWorkdirs(w http.ResponseWriter, r *http.Request) {
	if !requireLocalSettingsRequest(c, w, r) {
		return
	}
	store, ok := c.settingsStore(w, r)
	if !ok {
		return
	}
	result, err := store.ReadDesktopWorkdirs()
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, result)
}

func (c *controllerV1) handlePostSettingsWorkdir(w http.ResponseWriter, r *http.Request) {
	if !requireLocalSettingsRequest(c, w, r) {
		return
	}
	store, ok := c.settingsStore(w, r)
	if !ok {
		return
	}
	var req struct {
		Path        string `json:"path"`
		MakeDefault bool   `json:"make_default"`
	}
	if !c.decodeSettingsBody(w, r, &req) {
		return
	}
	result, err := store.AddDesktopWorkdir(req.Path, req.MakeDefault)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, result)
}

func (c *controllerV1) handlePostSettingsWorkdirRemove(w http.ResponseWriter, r *http.Request) {
	if !requireLocalSettingsRequest(c, w, r) {
		return
	}
	store, ok := c.settingsStore(w, r)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if !c.decodeSettingsBody(w, r, &req) {
		return
	}
	result, err := store.RemoveDesktopWorkdir(req.Path)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, result)
}

func (c *controllerV1) handlePostSettingsWorkdirDefault(w http.ResponseWriter, r *http.Request) {
	if !requireLocalSettingsRequest(c, w, r) {
		return
	}
	store, ok := c.settingsStore(w, r)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if !c.decodeSettingsBody(w, r, &req) {
		return
	}
	result, err := store.SetDefaultDesktopWorkdir(req.Path)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, result)
}

func (c *controllerV1) handlePostSettingsWorkdirsValidate(w http.ResponseWriter, r *http.Request) {
	if !requireLocalSettingsRequest(c, w, r) {
		return
	}
	store, ok := c.settingsStore(w, r)
	if !ok {
		return
	}
	result, err := store.ValidateDesktopWorkdirs()
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, result)
}
