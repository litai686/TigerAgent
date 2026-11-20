package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

func TestIsSafeLogName(t *testing.T) {
	allowed := []string{"tigerAgent.log", "tigerAgent-panic.log", "tigerAgent-panic.log.prev"}
	for _, name := range allowed {
		require.True(t, isSafeLogName(name), name)
	}
	rejected := []string{
		"", "tigerAgent.log/", "../tigerAgent.log", `..\tigerAgent.log`,
		`C:\tigerAgent.log`, "sub/tigerAgent.log", "tigerAgent.json",
		"tigerAgent.log.bak", "other.log", "tigerAgent", "tigerAgent..log",
	}
	for _, name := range rejected {
		require.False(t, isSafeLogName(name), name)
	}
}

func TestTailBytes(t *testing.T) {
	data := []byte("a\nb\nc\n")
	require.Equal(t, data, tailBytes(data, 0), "n<=0 keeps everything")
	require.Equal(t, data, tailBytes(data, 10), "fewer lines than tail keeps everything")
	require.Equal(t, "c", string(tailBytes(data, 1)))
	require.Equal(t, "b\nc", string(tailBytes(data, 2)))

	noNewline := []byte("single line")
	require.Equal(t, "single line", string(tailBytes(noNewline, 3)))
	require.Empty(t, tailBytes(nil, 5))
}

// setupLogDir points the server's log directory at a temp dir and returns it.
func setupLogDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TIGERAGENT_CACHE_DIR", dir)
	require.Equal(t, dir, logFilesDir())
	return dir
}

func TestHandleGetLogs(t *testing.T) {
	dir := setupLogDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tigerAgent.log"), []byte("line1\nline2\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tigerAgent-panic.log"), []byte("boom\n"), 0o600))
	// Not a log file: must never be listed, otherwise the endpoint becomes a
	// directory browser.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o600))

	c := &controllerV1{server: &Server{}}
	rec := httptest.NewRecorder()
	c.handleGetLogs(rec, httptest.NewRequest(http.MethodGet, "/v1/logs", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var list proto.LogFileList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Equal(t, dir, list.Dir)
	require.Len(t, list.Files, 2)
	require.Equal(t, "tigerAgent.log", list.Files[0].Name, "regular log sorts first")
	require.Equal(t, "tigerAgent-panic.log", list.Files[1].Name)
	require.EqualValues(t, len("line1\nline2\n"), list.Files[0].Size)
	require.NotEmpty(t, list.Files[0].Modified)
}

func TestHandleGetLogFile(t *testing.T) {
	dir := setupLogDir(t)
	path := filepath.Join(dir, "tigerAgent.log")
	require.NoError(t, os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0o600))

	c := &controllerV1{server: &Server{}}
	doGet := func(name, rawQuery string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/logs/"+name+rawQuery, nil)
		req.SetPathValue("name", name)
		rec := httptest.NewRecorder()
		c.handleGetLogFile(rec, req)
		return rec
	}

	rec := doGet("tigerAgent.log", "?tail=2")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, "two\nthree", rec.Body.String(), "tail keeps the last N complete lines")

	rec = doGet("tigerAgent.log", "?tail=0")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "one\ntwo\nthree\n", rec.Body.String(), "tail=0 returns the whole file")

	rec = doGet("tigerAgent.log", "?download=1")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, `attachment; filename="tigerAgent.log"`, rec.Header().Get("Content-Disposition"))
	require.True(t, strings.Contains(rec.Body.String(), "one"), "download defaults to the whole file")

	rec = doGet("tigerAgent.log", "?tail=-1")
	require.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doGet("config.json", "")
	require.Equal(t, http.StatusBadRequest, rec.Code, "files outside the allowlist are rejected")

	rec = doGet("tigerAgent-panic.log.prev", "")
	require.Equal(t, http.StatusNotFound, rec.Code, "allowed name that does not exist")
}

func TestHandleDeleteLogs(t *testing.T) {
	dir := setupLogDir(t)
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	active := write("tigerAgent.log", "line1\nline2\n")
	panicLog := write("tigerAgent-panic.log", "boom\n")
	prev := write("tigerAgent-panic.log.prev", "older\n")
	rotated := write("tigerAgent-2026-11-20T10-00-00.000.log", "old\n")
	config := write("config.json", "{}")

	c := &controllerV1{server: &Server{}}
	rec := httptest.NewRecorder()
	c.handleDeleteLogs(rec, httptest.NewRequest(http.MethodDelete, "/v1/logs", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var result proto.LogClearResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.Equal(t, dir, result.Dir)
	require.Equal(t, []string{"tigerAgent.log"}, result.Truncated,
		"the active log is truncated in place, not removed")
	require.ElementsMatch(t,
		[]string{"tigerAgent-panic.log", "tigerAgent-panic.log.prev", "tigerAgent-2026-11-20T10-00-00.000.log"},
		result.Removed)

	info, err := os.Stat(active)
	require.NoError(t, err, "the writer keeps its handle, so the file must stay")
	require.Zero(t, info.Size())
	for _, path := range []string{panicLog, prev, rotated} {
		_, statErr := os.Stat(path)
		require.True(t, os.IsNotExist(statErr), "removed: %s", path)
	}
	_, err = os.Stat(config)
	require.NoError(t, err, "files outside the log allowlist are never touched")

	// Clearing again succeeds and only re-truncates the still-open active log.
	rec = httptest.NewRecorder()
	c.handleDeleteLogs(rec, httptest.NewRequest(http.MethodDelete, "/v1/logs", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	result = proto.LogClearResult{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.Equal(t, []string{"tigerAgent.log"}, result.Truncated)
	require.Empty(t, result.Removed)
}

func TestClearLogFilesMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TIGERAGENT_CACHE_DIR", dir)
	result, err := clearLogFiles(dir)
	require.NoError(t, err, "nothing to clear is not an error")
	require.Empty(t, result.Truncated)
	require.Empty(t, result.Removed)
}
