package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/tigerAgent/tigerAgent/internal/proto"
	"github.com/tigerAgent/tigerAgent/internal/terminal"
)

// handleGetWorkspaceTerminals lists the workspace's terminal sessions.
//
//	@Summary		List terminal sessions
//	@Tags			terminal
//	@Produce		json
//	@Param			id	path		string	true	"Workspace ID"
//	@Success		200	{object}	proto.TerminalList
//	@Failure		403	{object}	proto.Error
//	@Failure		404	{object}	proto.Error
//	@Router			/workspaces/{id}/terminals [get]
func (c *controllerV1) handleGetWorkspaceTerminals(w http.ResponseWriter, r *http.Request) {
	list, err := c.backend.ListTerminals(r.PathValue("id"), r.URL.Query().Get("kind"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, list)
}

// handlePostWorkspaceTerminals creates a terminal session.
//
//	@Summary		Create terminal session
//	@Tags			terminal
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string							true	"Workspace ID"
//	@Param			request	body		proto.TerminalCreateRequest		false	"Create options"
//	@Success		201		{object}	proto.TerminalCreateResponse
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		409		{object}	proto.Error
//	@Router			/workspaces/{id}/terminals [post]
func (c *controllerV1) handlePostWorkspaceTerminals(w http.ResponseWriter, r *http.Request) {
	var req proto.TerminalCreateRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	info, err := c.backend.CreateTerminal(r.PathValue("id"), req)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(proto.TerminalCreateResponse{Terminal: info})
}

// handleGetTerminalTargets lists the redacted SSH targets.
//
//	@Summary		List SSH targets
//	@Tags			terminal
//	@Produce		json
//	@Success		200	{object}	proto.TerminalTargetList
//	@Failure		403	{object}	proto.Error
//	@Router			/terminal-targets [get]
func (c *controllerV1) handleGetTerminalTargets(w http.ResponseWriter, r *http.Request) {
	list, err := c.backend.ListTerminalTargets()
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, list)
}

// handlePostWorkspaceTerminalInput writes raw bytes to an SSH session.
//
//	@Summary		Write terminal input
//	@Tags			terminal
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string						true	"Workspace ID"
//	@Param			tid		path		string						true	"Terminal ID"
//	@Param			request	body		proto.TerminalInputRequest	true	"Input"
//	@Success		202		{object}	proto.TerminalInputResponse
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		409		{object}	proto.Error
//	@Failure		413		{object}	proto.Error
//	@Failure		429		{object}	proto.Error
//	@Router			/workspaces/{id}/terminals/{tid}/input [post]
func (c *controllerV1) handlePostWorkspaceTerminalInput(w http.ResponseWriter, r *http.Request) {
	var req proto.TerminalInputRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	resp, err := c.backend.InputTerminal(r.PathValue("id"), r.PathValue("tid"), req)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(resp)
}

// handlePostWorkspaceTerminalResize applies a PTY window size.
//
//	@Summary		Resize terminal
//	@Tags			terminal
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string						true	"Workspace ID"
//	@Param			tid		path		string						true	"Terminal ID"
//	@Param			request	body		proto.TerminalResizeRequest	true	"Size"
//	@Success		202		{object}	proto.TerminalResizeResponse
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		409		{object}	proto.Error
//	@Router			/workspaces/{id}/terminals/{tid}/resize [post]
func (c *controllerV1) handlePostWorkspaceTerminalResize(w http.ResponseWriter, r *http.Request) {
	var req proto.TerminalResizeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	resp, err := c.backend.ResizeTerminal(r.PathValue("id"), r.PathValue("tid"), req)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(resp)
}

// handlePostWorkspaceTerminalAttach acquires or renews the controller lease.
//
//	@Summary		Attach terminal
//	@Tags			terminal
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string						true	"Workspace ID"
//	@Param			tid		path		string						true	"Terminal ID"
//	@Param			request	body		proto.TerminalAttachRequest	true	"Client"
//	@Success		200		{object}	proto.TerminalAttachResponse
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		409		{object}	proto.Error
//	@Router			/workspaces/{id}/terminals/{tid}/attach [post]
func (c *controllerV1) handlePostWorkspaceTerminalAttach(w http.ResponseWriter, r *http.Request) {
	var req proto.TerminalAttachRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	resp, err := c.backend.AttachTerminal(r.PathValue("id"), r.PathValue("tid"), req)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, resp)
}

// handleDeleteWorkspaceTerminalAttach releases the controller lease.
//
//	@Summary		Detach terminal
//	@Tags			terminal
//	@Param			id			path	string	true	"Workspace ID"
//	@Param			tid			path	string	true	"Terminal ID"
//	@Param			client_id	query	string	true	"Client ID"
//	@Success		204
//	@Failure		403	{object}	proto.Error
//	@Failure		404	{object}	proto.Error
//	@Router			/workspaces/{id}/terminals/{tid}/attach [delete]
func (c *controllerV1) handleDeleteWorkspaceTerminalAttach(w http.ResponseWriter, r *http.Request) {
	clientID := r.URL.Query().Get("client_id")
	if err := c.backend.ReleaseTerminal(r.PathValue("id"), r.PathValue("tid"), clientID); err != nil {
		c.handleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleGetWorkspaceTerminalOutput returns incremental output.
//
//	@Summary		Read terminal output
//	@Tags			terminal
//	@Produce		json
//	@Param			id				path		string	true	"Workspace ID"
//	@Param			tid				path		string	true	"Terminal ID"
//	@Param			after			query		int		false	"Only return chunks with seq > after"
//	@Param			limit_bytes		query		int		false	"Response byte budget (whole chunks)"
//	@Success		200				{object}	proto.TerminalOutput
//	@Failure		403				{object}	proto.Error
//	@Failure		404				{object}	proto.Error
//	@Router			/workspaces/{id}/terminals/{tid}/output [get]
func (c *controllerV1) handleGetWorkspaceTerminalOutput(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	after, _ := strconv.ParseInt(query.Get("after"), 10, 64)
	limitBytes, _ := strconv.Atoi(query.Get("limit_bytes"))

	out, err := c.backend.TerminalOutput(r.PathValue("id"), r.PathValue("tid"), after, limitBytes)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, out)
}

// handleDeleteWorkspaceTerminal closes a session (idempotent).
//
//	@Summary		Close terminal session
//	@Tags			terminal
//	@Param			id	path	string	true	"Workspace ID"
//	@Param			tid	path	string	true	"Terminal ID"
//	@Success		204
//	@Failure		403	{object}	proto.Error
//	@Failure		404	{object}	proto.Error
//	@Router			/workspaces/{id}/terminals/{tid} [delete]
func (c *controllerV1) handleDeleteWorkspaceTerminal(w http.ResponseWriter, r *http.Request) {
	if err := c.backend.DeleteTerminal(r.Context(), r.PathValue("id"), r.PathValue("tid")); err != nil {
		c.handleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleGetWorkspaceShellJobs lists agent background jobs owned by the
// workspace.
//
//	@Summary		List background shell jobs
//	@Tags			terminal
//	@Produce		json
//	@Param			id	path		string	true	"Workspace ID"
//	@Success		200	{object}	proto.ShellJobList
//	@Failure		403	{object}	proto.Error
//	@Failure		404	{object}	proto.Error
//	@Router			/workspaces/{id}/shell-jobs [get]
func (c *controllerV1) handleGetWorkspaceShellJobs(w http.ResponseWriter, r *http.Request) {
	list, err := c.backend.ListShellJobs(r.PathValue("id"))
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, list)
}

// handleGetWorkspaceShellJobOutput returns the tail of a job's output.
//
//	@Summary		Read background shell job output
//	@Tags			terminal
//	@Produce		json
//	@Param			id			path		string	true	"Workspace ID"
//	@Param			jid			path		string	true	"Job ID"
//	@Param			tail_bytes	query		int		false	"Tail size per stream"
//	@Success		200			{object}	proto.ShellJobOutput
//	@Failure		403			{object}	proto.Error
//	@Failure		404			{object}	proto.Error
//	@Router			/workspaces/{id}/shell-jobs/{jid} [get]
func (c *controllerV1) handleGetWorkspaceShellJobOutput(w http.ResponseWriter, r *http.Request) {
	tailBytes, _ := strconv.Atoi(r.URL.Query().Get("tail_bytes"))
	out, err := c.backend.ShellJobOutput(r.PathValue("id"), r.PathValue("jid"), tailBytes)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, out)
}

// handleDeleteWorkspaceShellJob terminates a background job (idempotent).
//
//	@Summary		Kill background shell job
//	@Tags			terminal
//	@Param			id	path	string	true	"Workspace ID"
//	@Param			jid	path	string	true	"Job ID"
//	@Success		204
//	@Failure		403	{object}	proto.Error
//	@Failure		404	{object}	proto.Error
//	@Router			/workspaces/{id}/shell-jobs/{jid} [delete]
func (c *controllerV1) handleDeleteWorkspaceShellJob(w http.ResponseWriter, r *http.Request) {
	err := c.backend.KillShellJob(r.PathValue("id"), r.PathValue("jid"))
	if err != nil && !errors.Is(err, terminal.ErrJobNotFound) {
		c.handleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodeOptionalJSON decodes a JSON body, treating an empty body as an empty
// request (POST /terminals with no options).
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
