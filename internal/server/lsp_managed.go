package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/admAgent/admAgent/internal/lsp/managed"
)

func (c *controllerV1) handleGetLSPCatalog(w http.ResponseWriter, r *http.Request) {
	mgr, err := c.backend.LSPManagedManager(r.URL.Query().Get("workspace_id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, map[string]any{"servers": mgr.CatalogEntries()})
}

func (c *controllerV1) handlePostLSPDoctor(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorkspaceID string `json:"workspace_id"`
	}
	_ = decodeOptionalJSON(r, &req)
	report, err := c.backend.LSPManagedDoctor(r.Context(), req.WorkspaceID)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, report)
}

func (c *controllerV1) handlePostLSPInstall(w http.ResponseWriter, r *http.Request) {
	var req managed.InstallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	plan, job, err := c.backend.LSPManagedInstall(r.Context(), req.WorkspaceID, req)
	if err != nil {
		c.handleManagedError(w, r, err)
		return
	}
	if plan != nil {
		jsonEncode(w, plan)
		return
	}
	jsonEncodeStatus(w, http.StatusAccepted, job)
}

func (c *controllerV1) handlePostLSPFix(w http.ResponseWriter, r *http.Request) {
	var req managed.FixRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	plan, job, err := c.backend.LSPManagedFix(r.Context(), req.WorkspaceID, req)
	if err != nil {
		c.handleManagedError(w, r, err)
		return
	}
	if plan != nil {
		jsonEncode(w, plan)
		return
	}
	jsonEncodeStatus(w, http.StatusAccepted, job)
}

func (c *controllerV1) handlePostLSPUninstall(w http.ResponseWriter, r *http.Request) {
	var req managed.UninstallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	plan, job, err := c.backend.LSPManagedUninstall(r.Context(), req.WorkspaceID, req)
	if err != nil {
		c.handleManagedError(w, r, err)
		return
	}
	if plan != nil {
		jsonEncode(w, plan)
		return
	}
	jsonEncodeStatus(w, http.StatusAccepted, job)
}

func (c *controllerV1) handleGetLSPJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := c.backend.LSPManagedJobs(r.URL.Query().Get("workspace_id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, map[string]any{"jobs": jobs})
}

func (c *controllerV1) handleGetLSPJob(w http.ResponseWriter, r *http.Request) {
	job, err := c.backend.LSPManagedJob(r.URL.Query().Get("workspace_id"), r.PathValue("job_id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, job)
}

func (c *controllerV1) handlePostLSPJobCancel(w http.ResponseWriter, r *http.Request) {
	ok, err := c.backend.LSPManagedCancelJob(r.URL.Query().Get("workspace_id"), r.PathValue("job_id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	if !ok {
		jsonError(w, http.StatusNotFound, "job not found or already finished")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *controllerV1) handlePostWorkspaceLSPStartByName(w http.ResponseWriter, r *http.Request) {
	if err := c.backend.LSPStartByName(r.Context(), r.PathValue("id"), r.PathValue("lsp")); err != nil {
		c.handleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *controllerV1) handlePostWorkspaceLSPRestartByName(w http.ResponseWriter, r *http.Request) {
	if err := c.backend.LSPRestartByName(r.Context(), r.PathValue("id"), r.PathValue("lsp")); err != nil {
		c.handleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *controllerV1) handleManagedError(w http.ResponseWriter, r *http.Request, err error) {
	var conflict *managed.ConflictError
	switch {
	case errors.As(err, &conflict):
		w.Header().Set("X-Existing-Job", conflict.ExistingJobID)
		jsonError(w, http.StatusConflict, err.Error())
	case errors.Is(err, managed.ErrUnknownServer):
		jsonError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, managed.ErrPlanExpired):
		jsonError(w, http.StatusConflict, err.Error())
	case errors.Is(err, managed.ErrRuntimeInstallUnsupported), errors.Is(err, managed.ErrManagedRuntimeDisabled):
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, managed.ErrInvalidVersion):
		jsonError(w, http.StatusBadRequest, err.Error())
	default:
		c.handleError(w, r, err)
	}
}

func decodeOptionalJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	err := json.NewDecoder(r.Body).Decode(v)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func jsonEncodeStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
