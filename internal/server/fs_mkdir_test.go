package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// setupFakeHome points os.UserHomeDir at a temp dir on every platform.
func setupFakeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("home", home)
	return home
}

func postFSMkdir(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	c := &controllerV1{server: &Server{}}
	req := httptest.NewRequest(http.MethodPost, "/v1/fs/mkdir", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	c.handlePostFSMkdir(rec, req)
	return rec
}

func TestHandlePostFSMkdirCreatesUnderHome(t *testing.T) {
	home := setupFakeHome(t)

	rec := postFSMkdir(t, `{"name":"my-project"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var created struct {
		Path    string `json:"path"`
		Name    string `json:"name"`
		Created bool   `json:"created"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.Equal(t, filepath.Join(home, "my-project"), created.Path)
	require.True(t, created.Created)
	info, err := os.Stat(created.Path)
	require.NoError(t, err)
	require.True(t, info.IsDir())

	// Re-creating an existing folder is idempotent so the client can reuse it.
	rec = postFSMkdir(t, `{"name":" my-project "}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.False(t, created.Created)
}

func TestHandlePostFSMkdirRejectsInvalidNames(t *testing.T) {
	home := setupFakeHome(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "taken"), []byte("x"), 0o600))

	for _, body := range []string{
		`{"name":""}`,
		`{"name":"   "}`,
		`{"name":"../escape"}`,
		`{"name":"a/b"}`,
		`{"name":` + "`a\\b`" + `}`,
		`{"name":".."}`,
	} {
		rec := postFSMkdir(t, body)
		require.Equal(t, http.StatusBadRequest, rec.Code, body)
	}

	// A file with the same name blocks folder creation.
	rec := postFSMkdir(t, `{"name":"taken"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	_, err := os.Stat(filepath.Join(home, "escape"))
	require.True(t, os.IsNotExist(err), "nothing may be created outside the home dir")
}
