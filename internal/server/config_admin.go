package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

type configMutationResult struct {
	Revision           uint64   `json:"revision"`
	Changed            bool     `json:"changed"`
	RestartRequired    bool     `json:"restart_required,omitempty"`
	Created            *bool    `json:"created,omitempty"`
	ActiveModelCleared bool     `json:"active_model_cleared,omitempty"`
	ReloadErrors       []string `json:"reload_errors,omitempty"`
}

func requireLocalConfigRequest(c *controllerV1, w http.ResponseWriter, r *http.Request) bool {
	if c.server.localRequest(r) || c.server.hasWebSession(r) {
		return true
	}
	jsonError(w, http.StatusForbidden, "[config:local_only] 配置管理接口只允许本地访问")
	return false
}

func writeConfigError(w http.ResponseWriter, r *http.Request, c *controllerV1, err error) {
	var adminErr *config.AdminError
	if errors.As(err, &adminErr) {
		if c != nil && c.server != nil {
			c.server.logError(r, "Config request rejected",
				"status", adminErr.Status, "code", adminErr.Code, "message", adminErr.Message)
		}
		jsonError(w, adminErr.Status, adminErr.Error())
		return
	}
	c.handleError(w, r, err)
}

func decodeConfigBody(w http.ResponseWriter, r *http.Request, c *controllerV1, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		c.server.logError(r, "Failed to decode request", "error", err)
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return false
	}
	return true
}

func (c *controllerV1) handleGetConfigDesktop(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	view, err := c.backend.Config().ReadDesktopConfig()
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, view)
}

func (c *controllerV1) handlePatchConfigDesktop(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	var patch config.DesktopPatch
	if !decodeConfigBody(w, r, c, &patch) {
		return
	}
	changed, reloadErrors, err := c.backend.ApplyDesktopConfigPatch(r.Context(), patch)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, configMutationResult{
		Revision:     c.backend.Config().Revision(),
		Changed:      changed,
		ReloadErrors: reloadErrors,
	})
}

func (c *controllerV1) handleGetConfigBrowser(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	jsonEncode(w, c.backend.Config().ReadBrowserConfig())
}

func (c *controllerV1) handlePatchConfigBrowser(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	var patch config.BrowserPatch
	if !decodeConfigBody(w, r, c, &patch) {
		return
	}
	changed, reloadErrors, err := c.backend.ApplyBrowserConfigPatch(r.Context(), patch)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, configMutationResult{
		Revision:     c.backend.Config().Revision(),
		Changed:      changed,
		ReloadErrors: reloadErrors,
	})
}

func (c *controllerV1) handlePutConfigModel(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	var req struct {
		Model config.SelectedModel `json:"model"`
	}
	if !decodeConfigBody(w, r, c, &req) {
		return
	}
	changed, revision, err := c.backend.UpdateGlobalPreferredModel(r.Context(), req.Model)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, configMutationResult{Revision: revision, Changed: changed})
}

func (c *controllerV1) handleGetConfigProviders(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	providers, err := c.backend.Config().ListProviders()
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, providers)
}

func (c *controllerV1) handlePutConfigProvider(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	var patch config.ProviderPatch
	if !decodeConfigBody(w, r, c, &patch) {
		return
	}
	key := r.PathValue("key")
	created, changed, err := c.backend.Config().UpsertProvider(key, patch)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	var reloadErrors []string
	if changed {
		reloadErrors = c.backend.ReloadAllWorkspaces(r.Context())
	}
	jsonEncode(w, configMutationResult{
		Revision:     c.backend.Config().Revision(),
		Changed:      changed,
		Created:      &created,
		ReloadErrors: reloadErrors,
	})
}

func (c *controllerV1) handleDeleteConfigProvider(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	key := r.PathValue("key")
	changed, activeCleared, err := c.backend.Config().DeleteProvider(key)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	var reloadErrors []string
	if changed {
		reloadErrors = c.backend.ReloadAllWorkspaces(r.Context())
	}
	jsonEncode(w, configMutationResult{
		Revision:           c.backend.Config().Revision(),
		Changed:            changed,
		ActiveModelCleared: activeCleared,
		ReloadErrors:       reloadErrors,
	})
}

func (c *controllerV1) handleGetConfigMCP(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	entries, err := c.backend.Config().ListMCP()
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	jsonEncode(w, entries)
}

func (c *controllerV1) handlePutConfigMCP(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	var patch config.MCPPatch
	if !decodeConfigBody(w, r, c, &patch) {
		return
	}
	changed, err := c.backend.Config().UpsertMCP(patch)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	var reloadErrors []string
	if changed {
		reloadErrors = c.backend.ReloadAllWorkspaces(r.Context())
	}
	jsonEncode(w, configMutationResult{
		Revision:        c.backend.Config().Revision(),
		Changed:         changed,
		RestartRequired: true,
		ReloadErrors:    reloadErrors,
	})
}

func (c *controllerV1) handlePostConfigMCPRemove(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !decodeConfigBody(w, r, c, &req) {
		return
	}
	changed, err := c.backend.Config().RemoveMCP(req.Name)
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	var reloadErrors []string
	if changed {
		reloadErrors = c.backend.ReloadAllWorkspaces(r.Context())
	}
	jsonEncode(w, configMutationResult{
		Revision:        c.backend.Config().Revision(),
		Changed:         changed,
		RestartRequired: true,
		ReloadErrors:    reloadErrors,
	})
}
