package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

const maxSkillUploadBytes = 50 << 20

// skillInstallResponse mirrors the desktop InstallResult shape.
type skillInstallResponse struct {
	OK   bool   `json:"ok"`
	Dir  string `json:"dir"`
	Name string `json:"name,omitempty"`
}

// handlePostSkillsInstall downloads and installs a skill package on the
// server host. The package lives where the agent runs, not on the desktop.
//
//	@Summary		Install a skill from a URL
//	@Tags			skills
//	@Accept			json
//	@Param			request	body	object	true	"Install request"
//	@Success		200		{object}	skillInstallResponse
//	@Failure		400		{object}	proto.Error
//	@Router			/skills/install [post]
func (c *controllerV1) handlePostSkillsInstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL         string `json:"url"`
		Name        string `json:"name"`
		Scope       string `json:"scope"`
		WorkspaceID string `json:"workspace_id"`
		Overwrite   bool   `json:"overwrite"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		jsonError(w, http.StatusBadRequest, "url 不能为空")
		return
	}
	dir, name, err := c.backend.InstallSkillFromURL(
		r.Context(), req.WorkspaceID, req.Scope, strings.TrimSpace(req.URL), req.Name, req.Overwrite,
	)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, skillInstallResponse{OK: true, Dir: dir, Name: name})
}

// handlePostSkillsInstallZip installs (or only validates) an uploaded skill
// package. scope empty / validate_only=true runs the rules without writing.
//
//	@Summary		Install or validate an uploaded skill package
//	@Tags			skills
//	@Accept			json
//	@Param			request	body	object	true	"Upload request"
//	@Success		200		{object}	skillInstallResponse
//	@Failure		400		{object}	proto.Error
//	@Router			/skills/install-zip [post]
func (c *controllerV1) handlePostSkillsInstallZip(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZipBase64    string `json:"zip_base64"`
		Scope        string `json:"scope"`
		WorkspaceID  string `json:"workspace_id"`
		Overwrite    bool   `json:"overwrite"`
		ValidateOnly bool   `json:"validate_only"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSkillUploadBytes*4/3+4096)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	data, err := base64.StdEncoding.DecodeString(req.ZipBase64)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "[skill:invalid] 技能包编码无效")
		return
	}
	if len(data) > maxSkillUploadBytes {
		jsonError(w, http.StatusBadRequest, "[skill:invalid] 技能包过大（最大 50MB）")
		return
	}
	if req.ValidateOnly || strings.TrimSpace(req.Scope) == "" {
		name, err := c.backend.ValidateSkillZipData(data)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		jsonEncode(w, skillInstallResponse{OK: true, Name: name})
		return
	}
	dir, name, err := c.backend.InstallSkillFromZipData(
		r.Context(), req.WorkspaceID, req.Scope, data, req.Overwrite,
	)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, skillInstallResponse{OK: true, Dir: dir, Name: name})
}

// handlePostSkillsUninstall removes a skill from the server-side roots.
//
//	@Summary		Uninstall a skill
//	@Tags			skills
//	@Accept			json
//	@Success		200
//	@Failure		400	{object}	proto.Error
//	@Router			/skills/uninstall [post]
func (c *controllerV1) handlePostSkillsUninstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Scope       string `json:"scope"`
		WorkspaceID string `json:"workspace_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	if err := c.backend.UninstallSkill(req.WorkspaceID, req.Scope, req.Name); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

// handleGetSkillsInstalled lists skills installed on the server host.
//
//	@Summary		List installed skills
//	@Tags			skills
//	@Produce		json
//	@Success		200	{array}	object
//	@Failure		400	{object}	proto.Error
//	@Router			/skills/installed [get]
func (c *controllerV1) handleGetSkillsInstalled(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	list, err := c.backend.ListInstalledSkills(workspaceID, scope)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, list)
}
