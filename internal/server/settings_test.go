package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/backend"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

type settingsHarness struct {
	srv          *Server
	store        *config.ConfigStore
	configPath   string
	shutdownHits *atomic.Int32
}

func newSettingsHarness(t *testing.T, initial string) *settingsHarness {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	globalDataDir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", globalDataDir)
	t.Setenv("TIGERAGENT_GLOBAL_CONFIG", t.TempDir())
	configPath := filepath.Join(globalDataDir, "tigerAgent.json")
	if initial != "" {
		require.NoError(t, os.WriteFile(configPath, []byte(initial), 0o600))
	}
	workDir := t.TempDir()
	store, err := config.Load(workDir, filepath.Join(workDir, ".tigerAgent"), false)
	require.NoError(t, err)
	hits := &atomic.Int32{}
	srv := &Server{}
	srv.backend = backend.New(t.Context(), store, func() { hits.Add(1) })
	srv.backend.SetAutoExitOnIdle(true)
	srv.installHandler()
	return &settingsHarness{srv: srv, store: store, configPath: configPath, shutdownHits: hits}
}

func (h *settingsHarness) request(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (h *settingsHarness) getSettings(t *testing.T) config.SettingsView {
	t.Helper()
	rec := h.request(t, http.MethodGet, "/v1/settings", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var view config.SettingsView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &view))
	return view
}

func TestSettingsHTTPInteropWithLegacyConfigAPI(t *testing.T) {
	initial := `{"providers": {"deepseek": {"type": "openai-compat", "base_url": "https://api.deepseek.com/v1", "api_key": "x", "models": [{"id": "deepseek-chat"}]}}}`
	h := newSettingsHarness(t, initial)

	view := h.getSettings(t)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.Equal(t, []config.DesktopWorkdir{{Path: home, IsDefault: true}}, view.Workdirs)
	require.Equal(t, 128000, view.LaunchParams.CtxSize)
	require.Equal(t, 5678, view.LaunchParams.Port)
	require.Equal(t, "127.0.0.1", view.LaunchParams.Host)
	require.Equal(t, "layer", view.LaunchParams.SplitMode)
	require.Equal(t, "vscode", view.UI.Theme)
	require.Equal(t, "zh", view.UI.Language)
	require.Equal(t, "tokens", view.UI.StatsSort)
	require.False(t, view.Debug.Logging)
	require.Equal(t, "tigerAgent/auto-model", view.Agent.VisionModel)
	require.False(t, view.Agent.LSPEnabled)
	require.True(t, view.Agent.ProjectMemorySync)
	require.True(t, view.Agent.BrowserHeadless)

	// PATCH /v1/settings -> visible through the legacy GET /v1/config/*.
	rec := h.request(t, http.MethodPatch, "/v1/settings", `{
      "ui": {"theme": "dracula"},
      "launch_params": {"ctx_size": 32768},
      "agent": {"allow_all_tools": true, "lsp_enabled": true, "browser_enabled": true, "browser_headless": false, "proxy": {"enabled": true, "url": "http://127.0.0.1:7890"}}
    }`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var mutation struct {
		Revision     uint64   `json:"revision"`
		Changed      bool     `json:"changed"`
		ReloadErrors []string `json:"reload_errors"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &mutation))
	require.True(t, mutation.Changed)
	require.NotNil(t, mutation.ReloadErrors)
	require.Empty(t, mutation.ReloadErrors)
	require.Greater(t, mutation.Revision, uint64(0))

	rec = h.request(t, http.MethodGet, "/v1/config/desktop", "")
	require.Equal(t, http.StatusOK, rec.Code)
	var desktopView config.DesktopConfigView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &desktopView))
	require.True(t, desktopView.Options.BashAllowAll)
	require.True(t, desktopView.Options.AutoLSP)
	require.Equal(t, config.AgentProxyConfig{Enabled: true, URL: "http://127.0.0.1:7890"}, desktopView.AgentProxy)

	rec = h.request(t, http.MethodGet, "/v1/config/browser", "")
	require.Equal(t, http.StatusOK, rec.Code)
	var browserView config.BrowserConfigView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &browserView))
	require.True(t, browserView.Browser.Enabled)

	// GET /v1/config includes the new desktop section.
	rec = h.request(t, http.MethodGet, "/v1/config", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"desktop"`)
	require.Contains(t, rec.Body.String(), "dracula")

	// Legacy PATCH /v1/config/desktop -> visible through GET /v1/settings.
	rec = h.request(t, http.MethodPatch, "/v1/config/desktop", `{"options": {"auto_lsp": false}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	view = h.getSettings(t)
	require.False(t, view.Agent.LSPEnabled)

	// Legacy PUT /v1/config/model -> visible through GET /v1/settings.
	rec = h.request(t, http.MethodPut, "/v1/config/model", `{"model": {"provider": "deepseek", "model": "deepseek-chat", "reasoning_effort": "high"}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	view = h.getSettings(t)
	require.NotNil(t, view.Agent.Model)
	require.Equal(t, "deepseek", view.Agent.Model.Provider)
	require.Equal(t, "deepseek-chat", view.Agent.Model.Model)
	require.Equal(t, "high", view.Agent.Model.ReasoningEffort)

	rec = h.request(t, http.MethodPatch, "/v1/settings", `{"agent": {"model": {"reasoning_effort": "low"}}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	view = h.getSettings(t)
	require.NotNil(t, view.Agent.Model)
	require.Equal(t, "deepseek", view.Agent.Model.Provider)
	require.Equal(t, "deepseek-chat", view.Agent.Model.Model)
	require.Equal(t, "low", view.Agent.Model.ReasoningEffort)

	rec = h.request(t, http.MethodPatch, "/v1/settings", `{"ui": {"theme": "dracula"}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &mutation))
	require.False(t, mutation.Changed)
	require.Equal(t, view.Revision, mutation.Revision)

	rec = h.request(t, http.MethodPatch, "/v1/config/desktop", `{"options": {"auto_lsp": true}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	view = h.getSettings(t)
	require.Equal(t, "dracula", view.UI.Theme)
	require.Equal(t, 32768, view.LaunchParams.CtxSize)
}

func TestSettingsHTTPErrorsAndLocalOnly(t *testing.T) {
	h := newSettingsHarness(t, `{}`)
	cases := []struct {
		body       string
		wantStatus int
		wantToken  string
	}{
		{`{"unknown": 1}`, 400, "[settings:invalid_field]"},
		{`{"workdirs": []}`, 400, "[settings:workdirs_endpoint]"},
		{`{"ui": {"language": "fr"}}`, 400, "[settings:invalid_language]"},
		{`{"launch_params": {"ctx_size": 0}}`, 400, "[settings:invalid_launch_params]"},
		{`{"agent": {"proxy": {"enabled": true, "url": "ftp://x"}}}`, 400, "[config:invalid_proxy]"},
		{`{"agent": {"model": {}}}`, 400, "[config:invalid_model]"},
		{`not-json`, 400, "[settings:invalid_field]"},
	}
	for _, tc := range cases {
		rec := h.request(t, http.MethodPatch, "/v1/settings", tc.body)
		require.Equal(t, tc.wantStatus, rec.Code, "body=%s resp=%s", tc.body, rec.Body.String())
		require.Contains(t, rec.Body.String(), tc.wantToken, "body=%s resp=%s", tc.body, rec.Body.String())
	}

	// Workdir POST bodies use the same [settings:invalid_field] token.
	for _, ep := range []string{"/v1/settings/workdirs", "/v1/settings/workdirs/remove", "/v1/settings/workdirs/default"} {
		rec := h.request(t, http.MethodPost, ep, "not-json")
		require.Equal(t, http.StatusBadRequest, rec.Code, "path=%s resp=%s", ep, rec.Body.String())
		require.Contains(t, rec.Body.String(), "[settings:invalid_field]", "path=%s resp=%s", ep, rec.Body.String())
	}

	// Non-local TCP access is rejected with [settings:local_only]; loopback is allowed.
	h.srv.network = "tcp"
	req := httptest.NewRequest(http.MethodPatch, "/v1/settings", nil)
	req.RemoteAddr = "10.1.2.3:12345"
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "[settings:local_only]")

	authStore, err := NewAuthStore(t.TempDir())
	require.NoError(t, err)
	h.srv.authStore = authStore
	h.srv.webSessions = map[string]webSession{}
	token := authStore.FirstToken()
	h.srv.webSessions["web-session"] = webSession{tokenID: token.ID, expires: time.Now().Add(time.Hour)}
	req = httptest.NewRequest(http.MethodPatch, "/v1/settings", strings.NewReader(`{"ui":{"language":"en"}}`))
	req.RemoteAddr = "10.1.2.3:12345"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(webCSRFHeader, webCSRFValue)
	req.AddCookie(&http.Cookie{Name: webCookieName, Value: "web-session"})
	rec = httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	h.srv.authStore = nil
	h.srv.webSessions = nil

	// GET /v1/settings remains the web-facing settings view (cookie auth)
	// and is not restricted to loopback.
	req = httptest.NewRequest(http.MethodGet, "/v1/settings", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rec = httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestSettingsHTTPWorkdirs(t *testing.T) {
	h := newSettingsHarness(t, `{}`)
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	rec := h.request(t, http.MethodGet, "/v1/settings/workdirs", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var rawView map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rawView))
	require.NotContains(t, rawView, "changed")
	var view config.SettingsWorkdirsView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &view))
	require.Equal(t, []config.DesktopWorkdir{{Path: home, IsDefault: true}}, view.Workdirs)

	decodeResult := func(rec *httptest.ResponseRecorder) config.SettingsWorkdirsResult {
		t.Helper()
		var res config.SettingsWorkdirsResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		return res
	}

	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs", fmt.Sprintf(`{"path": %q}`, filepath.Join(t.TempDir(), "missing")))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "[settings:workdir_missing]")

	dir1 := t.TempDir()
	normDir1 := config.NormalizeWorkdirPath(dir1)
	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs", fmt.Sprintf(`{"path": %q, "make_default": false}`, dir1))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	res := decodeResult(rec)
	require.True(t, res.Changed)
	require.Equal(t, []config.DesktopWorkdir{
		{Path: home, IsDefault: true},
		{Path: normDir1, IsDefault: false},
	}, res.Workdirs)

	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs", fmt.Sprintf(`{"path": %q}`, dir1))
	require.Equal(t, http.StatusOK, rec.Code)
	res = decodeResult(rec)
	require.False(t, res.Changed)
	require.Len(t, res.Workdirs, 2)

	dir2 := t.TempDir()
	normDir2 := config.NormalizeWorkdirPath(dir2)
	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs", fmt.Sprintf(`{"path": %q, "make_default": true}`, dir2))
	require.Equal(t, http.StatusOK, rec.Code)
	res = decodeResult(rec)
	require.True(t, res.Changed)
	require.Equal(t, normDir2, res.Workdirs[2].Path)
	require.True(t, res.Workdirs[2].IsDefault)
	require.False(t, res.Workdirs[0].IsDefault)

	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs/remove", fmt.Sprintf(`{"path": %q}`, dir2))
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), "[settings:workdir_default]")

	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs/remove", fmt.Sprintf(`{"path": %q}`, filepath.Join(t.TempDir(), "nope")))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "[settings:workdir_not_found]")

	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs/default", fmt.Sprintf(`{"path": %q}`, filepath.Join(t.TempDir(), "nope")))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "[settings:workdir_not_found]")

	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs/default", fmt.Sprintf(`{"path": %q}`, dir1))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	res = decodeResult(rec)
	require.True(t, res.Changed)
	require.Equal(t, normDir1, res.Workdirs[1].Path)
	require.True(t, res.Workdirs[1].IsDefault)

	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs/remove", fmt.Sprintf(`{"path": %q}`, dir2))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	res = decodeResult(rec)
	require.True(t, res.Changed)
	require.Len(t, res.Workdirs, 2)

	dir3 := t.TempDir()
	normDir3 := config.NormalizeWorkdirPath(dir3)
	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs", fmt.Sprintf(`{"path": %q}`, dir3))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, os.RemoveAll(dir3))
	rec = h.request(t, http.MethodPost, "/v1/settings/workdirs/validate", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var valRes config.SettingsWorkdirsValidateResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &valRes))
	require.Equal(t, []string{normDir3}, valRes.Removed)
	for _, d := range valRes.Workdirs {
		require.NotEqual(t, normDir3, d.Path)
	}

	rec = h.request(t, http.MethodGet, "/v1/settings/workdirs", "")
	require.Equal(t, http.StatusOK, rec.Code)
	view = config.SettingsWorkdirsView{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &view))
	require.Equal(t, valRes.Workdirs, view.Workdirs)
}

func TestSettingsHTTPImport(t *testing.T) {
	initial := `{"providers": {"deepseek": {"type": "openai-compat", "base_url": "https://api.deepseek.com/v1", "api_key": "x", "models": [{"id": "deepseek-chat"}]}}}`
	h := newSettingsHarness(t, initial)
	dir := t.TempDir()
	payload := fmt.Sprintf(`{"source": "adm", "config": {
      "agent_workdirs": [{"path": %q, "is_default": true}],
      "language": "en",
      "agent_live_reasoning": true,
      "debug_logging": true,
      "launch_params": {"ctx_size": 32768},
      "agent_default_provider": "deepseek",
      "agent_thinking_enabled": true,
      "agent_reasoning_effort": "high"
    }}`, dir)

	rec := h.request(t, http.MethodPost, "/v1/settings/import", payload)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var res config.SettingsImportResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
	require.True(t, res.Imported)
	require.True(t, res.Changed)
	rev := res.Revision

	rec = h.request(t, http.MethodPost, "/v1/settings/import", payload)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
	require.False(t, res.Imported)
	require.False(t, res.Changed)
	require.Equal(t, rev, res.Revision)

	view := h.getSettings(t)
	require.Equal(t, "en", view.UI.Language)
	require.True(t, view.UI.LiveReasoning)
	require.True(t, view.Debug.Logging)
	require.Equal(t, 32768, view.LaunchParams.CtxSize)
	require.Equal(t, []config.DesktopWorkdir{{Path: config.NormalizeWorkdirPath(dir), IsDefault: true}}, view.Workdirs)
	require.NotNil(t, view.Agent.Model)
	require.Equal(t, "deepseek", view.Agent.Model.Provider)
	require.Equal(t, "high", view.Agent.Model.ReasoningEffort)

	rec = h.request(t, http.MethodPost, "/v1/settings/import", `{"source": "nope", "config": {}}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "[settings:invalid_field]")

	rec = h.request(t, http.MethodPost, "/v1/settings/import", `{"source": "adm", "config": 5}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "[settings:invalid_field]")
}

func TestClientLeaseHTTPAndServerLifetime(t *testing.T) {
	h := newSettingsHarness(t, `{}`)
	cid := uuid.New().String()

	rec := h.request(t, http.MethodPut, "/v1/clients/"+cid+"/lease", `{}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var lease struct {
		ExpiresAt int64 `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &lease))
	require.WithinDuration(t, time.Now().Add(backend.DefaultLeaseTTL), time.Unix(lease.ExpiresAt, 0), 3*time.Second)
	require.Equal(t, 1, h.srv.backend.LeaseCount())

	rec = h.request(t, http.MethodPut, "/v1/clients/"+cid+"/lease", `{"ttl_sec": 9999}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &lease))
	require.WithinDuration(t, time.Now().Add(backend.MaxLeaseTTL), time.Unix(lease.ExpiresAt, 0), 3*time.Second)

	rec = h.request(t, http.MethodPut, "/v1/clients/not-a-uuid/lease", `{}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	ws := &backend.Workspace{ID: uuid.New().String(), Path: t.TempDir()}
	backend.SetWorkspaceShutdownFnForTest(ws, func() {})
	backend.InsertWorkspaceForTest(h.srv.backend, ws)
	other := uuid.New().String()
	require.NoError(t, backend.RegisterClientForTesting(h.srv.backend, ws, other))
	rec = h.request(t, http.MethodDelete, "/v1/workspaces/"+ws.ID+"?client_id="+other, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(0), h.shutdownHits.Load(), "lease must keep the server alive")

	rec = h.request(t, http.MethodDelete, "/v1/clients/"+cid, "")
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.Equal(t, 0, h.srv.backend.LeaseCount())
	require.Equal(t, int32(1), h.shutdownHits.Load())
}
