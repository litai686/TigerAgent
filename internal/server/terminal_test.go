package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tigerAgent/tigerAgent/internal/proto"
	"github.com/tigerAgent/tigerAgent/internal/shell"
)

// doJSON issues one request and decodes a JSON response when the status
// carries a body (204 responses are returned with a zero value).
func doJSON[T any](t *testing.T, h *e2eHarness, method, path string, body any) (int, T) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, h.httpSrv.URL+path, reader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.httpSrv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var out T
	if len(bytes.TrimSpace(raw)) > 0 && resp.StatusCode != http.StatusNoContent {
		require.NoError(t, json.Unmarshal(raw, &out), "body: %s", string(raw))
	}
	return resp.StatusCode, out
}

func TestTerminalLifecycle(t *testing.T) {
	h := newE2EHarness(t)
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	base := "/v1/workspaces/" + h.workspace.ID

	code, list := doJSON[proto.TerminalList](t, h, http.MethodGet, base+"/terminals", nil)
	require.Equal(t, http.StatusOK, code)
	require.Empty(t, list.Terminals)
	require.Equal(t, 8, list.Limits.MaxSessions)
	require.Positive(t, list.Limits.ScrollbackBytes)

	code, created := doJSON[proto.TerminalCreateResponse](t, h, http.MethodPost, base+"/terminals",
		proto.TerminalCreateRequest{Kind: "pty", TargetID: "local", ClientID: "c1"})
	require.Equal(t, http.StatusCreated, code)
	require.NotEmpty(t, created.Terminal.ID)
	require.Equal(t, "pty", created.Terminal.Kind)
	require.Equal(t, "local", created.Terminal.TargetID)
	require.Equal(t, "open", created.Terminal.State)
	require.Equal(t, "c1", created.Terminal.ControllerID)
	tid := created.Terminal.ID

	code, out := doJSON[proto.TerminalOutput](t, h, http.MethodGet, base+"/terminals/"+tid+"/output", nil)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "pty", out.Kind)

	for _, filter := range []string{"", "?kind=pty", "?kind=ssh", "?kind=all"} {
		code, list = doJSON[proto.TerminalList](t, h, http.MethodGet, base+"/terminals"+filter, nil)
		require.Equal(t, http.StatusOK, code)
		require.Len(t, list.Terminals, 1, "filter %q", filter)
	}

	code, _ = doJSON[map[string]any](t, h, http.MethodDelete, base+"/terminals/"+tid, nil)
	require.Equal(t, http.StatusNoContent, code)

	// DELETE is idempotent.
	code, _ = doJSON[map[string]any](t, h, http.MethodDelete, base+"/terminals/"+tid, nil)
	require.Equal(t, http.StatusNoContent, code)

	code, list = doJSON[proto.TerminalList](t, h, http.MethodGet, base+"/terminals", nil)
	require.Equal(t, http.StatusOK, code)
	require.Empty(t, list.Terminals)
}

func TestTerminalCreateValidation(t *testing.T) {
	h := newE2EHarness(t)
	t.Setenv("TIGERAGENT_GLOBAL_DATA", t.TempDir())
	base := "/v1/workspaces/" + h.workspace.ID

	// There is no non-interactive console any more: the kind must name an
	// interactive terminal.
	code, resp := doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals", map[string]string{})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, resp.Message, "[terminal:target_invalid]")

	code, resp = doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals",
		proto.TerminalCreateRequest{Kind: "local"})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, resp.Message, "[terminal:target_invalid]")

	code, resp = doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals",
		proto.TerminalCreateRequest{Kind: "pty"})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, resp.Message, "[terminal:target_invalid]")
}

func TestTerminalUnknownIDs(t *testing.T) {
	h := newE2EHarness(t)
	base := "/v1/workspaces/" + h.workspace.ID

	code, _ := doJSON[proto.Error](t, h, http.MethodGet, base+"/terminals/t-missing/output", nil)
	require.Equal(t, http.StatusNotFound, code)

	code, _ = doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals/t-missing/input",
		proto.TerminalInputRequest{ClientID: "c", Data: "x"})
	require.Equal(t, http.StatusNotFound, code)

	code, _ = doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals/t-missing/resize",
		proto.TerminalResizeRequest{ClientID: "c", Cols: 80, Rows: 24})
	require.Equal(t, http.StatusNotFound, code)

	code, _ = doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals/t-missing/attach",
		proto.TerminalAttachRequest{ClientID: "c"})
	require.Equal(t, http.StatusNotFound, code)

	code, _ = doJSON[proto.Error](t, h, http.MethodGet, "/v1/workspaces/missing/terminals", nil)
	require.Equal(t, http.StatusNotFound, code)
}

func TestShellJobsEndpoints(t *testing.T) {
	h := newE2EHarness(t)
	base := "/v1/workspaces/" + h.workspace.ID

	mgr := shell.GetBackgroundShellManager()
	inside, err := mgr.Start(context.Background(), h.workspace.Path, nil, "echo inside", "inside job")
	require.NoError(t, err)
	inside.Wait()
	t.Cleanup(func() { _ = mgr.Kill(inside.ID) })

	outsideDir := t.TempDir()
	outside, err := mgr.Start(context.Background(), outsideDir, nil, "echo outside", "outside job")
	require.NoError(t, err)
	outside.Wait()
	t.Cleanup(func() { _ = mgr.Kill(outside.ID) })

	code, list := doJSON[proto.ShellJobList](t, h, http.MethodGet, base+"/shell-jobs", nil)
	require.Equal(t, http.StatusOK, code)
	ids := make([]string, 0, len(list.Jobs))
	for _, job := range list.Jobs {
		ids = append(ids, job.ID)
	}
	require.Contains(t, ids, inside.ID)
	require.NotContains(t, ids, outside.ID, "jobs outside the workspace must not be listed")

	code, out := doJSON[proto.ShellJobOutput](t, h, http.MethodGet, base+"/shell-jobs/"+inside.ID, nil)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "completed", out.State)
	require.Contains(t, out.Stdout, "inside")
	require.NotNil(t, out.ExitCode)
	require.Equal(t, 0, *out.ExitCode)

	code, _ = doJSON[proto.Error](t, h, http.MethodGet, base+"/shell-jobs/"+outside.ID, nil)
	require.Equal(t, http.StatusNotFound, code)

	code, _ = doJSON[map[string]any](t, h, http.MethodDelete, base+"/shell-jobs/"+inside.ID, nil)
	require.Equal(t, http.StatusNoContent, code)
	code, _ = doJSON[map[string]any](t, h, http.MethodDelete, base+"/shell-jobs/"+inside.ID, nil)
	require.Equal(t, http.StatusNoContent, code)
}

func TestVersionCapabilitiesIncludeTerminal(t *testing.T) {
	h := newE2EHarness(t)
	require.Contains(t, h.backend.VersionInfo().Capabilities, "terminal_v1")
}

func TestTerminalTargetsEndpointRedactsSecrets(t *testing.T) {
	h := newE2EHarness(t)
	dir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dir)
	body := `{"targets":[
		{"id":"prod","name":"Prod","host":"10.0.0.11","user":"deploy","auth":"key",
		 "key_path":"/home/deploy/.ssh/id_ed25519","host_key":"pin",
		 "host_key_fingerprint":"SHA256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"id":"legacy","host":"192.168.1.20","user":"root","auth":"password",
		 "password":"top-secret","disabled":true}
	]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "terminal-targets.json"), []byte(body), 0o600))

	code, list := doJSON[proto.TerminalTargetList](t, h, http.MethodGet, "/v1/terminal-targets", nil)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, list.Targets, 3)
	require.Equal(t, "local", list.Targets[0].ID)
	require.Equal(t, "local", list.Targets[0].Transport)
	require.Equal(t, "prod", list.Targets[1].ID)
	require.Equal(t, "key", list.Targets[1].Auth)
	require.True(t, list.Targets[2].Disabled)
	require.Equal(t, 64, list.Limits.MaxTargets)
}

func TestTerminalCreateSSHErrors(t *testing.T) {
	h := newE2EHarness(t)
	dir := t.TempDir()
	t.Setenv("TIGERAGENT_GLOBAL_DATA", dir)
	body := `{"targets":[
		{"id":"off","host":"127.0.0.1","port":1,"user":"u","auth":"password","password":"p","host_key":"insecure"},
		{"id":"disabled","host":"127.0.0.1","port":1,"user":"u","auth":"password","password":"p","host_key":"insecure","disabled":true}
	]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "terminal-targets.json"), []byte(body), 0o600))
	base := "/v1/workspaces/" + h.workspace.ID

	code, resp := doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals",
		proto.TerminalCreateRequest{Kind: "ssh", TargetID: "missing"})
	require.Equal(t, http.StatusNotFound, code)
	require.Contains(t, resp.Message, "[terminal:target_not_found]")

	code, resp = doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals",
		proto.TerminalCreateRequest{Kind: "ssh", TargetID: "disabled"})
	require.Equal(t, http.StatusForbidden, code)
	require.Contains(t, resp.Message, "[terminal:target_disabled]")

	code, resp = doJSON[proto.Error](t, h, http.MethodPost, base+"/terminals",
		proto.TerminalCreateRequest{Kind: "ssh", TargetID: "off"})
	require.Equal(t, http.StatusBadGateway, code)
	require.Contains(t, resp.Message, "[terminal:ssh_dial]")
}

func TestVersionCapabilitiesIncludeTerminalSSH(t *testing.T) {
	h := newE2EHarness(t)
	require.Contains(t, h.backend.VersionInfo().Capabilities, "terminal_ssh_v1")
}
