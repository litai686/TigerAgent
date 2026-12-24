package server

import (
	"net/http"

	"github.com/tigerAgent/tigerAgent/internal/stats"
)

func (c *controllerV1) handleGetStatsOverview(w http.ResponseWriter, r *http.Request) {
	if !requireLocalConfigRequest(c, w, r) {
		return
	}
	store := c.backend.Config()
	if store == nil {
		jsonError(w, http.StatusInternalServerError, "[stats:read_failed] 配置存储不可用")
		return
	}
	view, err := store.ReadDesktopSettingsView()
	if err != nil {
		writeConfigError(w, r, c, err)
		return
	}
	force := false
	switch r.URL.Query().Get("force") {
	case "true", "1":
		force = true
	}
	svc := c.stats
	if svc == nil {
		svc = stats.NewService()
		c.stats = svc
	}
	overview, err := svc.Overview(r.Context(), view.Workdirs, stats.Options{Force: force})
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, overview)
}
