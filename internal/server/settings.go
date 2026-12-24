package server

import (
	"encoding/json"
	"net/http"

	"github.com/tigerAgent/tigerAgent/internal/backend"
	"github.com/tigerAgent/tigerAgent/internal/sysinfo"
)

// handleGetSettings returns the redacted settings view.
//
//	@Summary		Get settings
//	@Tags			settings
//	@Produce		json
//	@Success		200	{object}	backend.SettingsView
//	@Router			/settings [get]
func (c *controllerV1) handleGetSettings(w http.ResponseWriter, _ *http.Request) {
	local := c.backend.SettingsView()
	raw, err := json.Marshal(local)
	if err != nil {
		jsonEncode(w, local)
		return
	}
	combined := map[string]any{}
	if json.Unmarshal(raw, &combined) != nil {
		jsonEncode(w, local)
		return
	}
	if c.backend.Config() != nil {
		if desktop, err := c.backend.Config().ReadDesktopSettingsView(); err == nil {
			if desktopRaw, err := json.Marshal(desktop); err == nil {
				var desktopMap map[string]any
				if json.Unmarshal(desktopRaw, &desktopMap) == nil {
					for k, v := range desktopMap {
						if _, exists := combined[k]; !exists {
							combined[k] = v
						}
					}
				}
			}
		}
	}
	jsonEncode(w, combined)
}

// handlePostSettings applies a validated partial settings update.
//
//	@Summary		Update settings
//	@Tags			settings
//	@Accept			json
//	@Param			request	body	backend.SettingsPatch	true	"Settings patch"
//	@Success		200		{object}	backend.SettingsView
//	@Failure		400		{object}	proto.Error
//	@Failure		500		{object}	proto.Error
//	@Router			/settings [post]
func (c *controllerV1) handlePostSettings(w http.ResponseWriter, r *http.Request) {
	var patch backend.SettingsPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		c.server.logError(r, "Failed to decode settings patch", "error", err)
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	view, err := c.backend.ApplySettings(patch)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, view)
}

// handlePostSettingsProxyTest verifies that a proxy address works from the
// server host. The desktop cannot test this itself: its own network stack is
// irrelevant to the server's outbound requests.
//
//	@Summary		Test proxy connectivity
//	@Tags			settings
//	@Accept			json
//	@Param			request	body	object	true	"Proxy test request"
//	@Success		200		{object}	backend.ProxyTestResult
//	@Failure		400		{object}	proto.Error
//	@Router			/settings/proxy/test [post]
func (c *controllerV1) handlePostSettingsProxyTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL    string `json:"url"`
		Target string `json:"target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		c.server.logError(r, "Failed to decode proxy test request", "error", err)
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	result, err := c.backend.ProbeProxy(r.Context(), req.URL, req.Target)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, result)
}

// handleGetSystemInfo returns the server host's hardware snapshot.
//
//	@Summary		Get server hardware info
//	@Tags			system
//	@Produce		json
//	@Success		200	{object}	sysinfo.Info
//	@Router			/system/info [get]
func (c *controllerV1) handleGetSystemInfo(w http.ResponseWriter, _ *http.Request) {
	jsonEncode(w, sysinfo.Get())
}
