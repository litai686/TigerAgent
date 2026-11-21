package server

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsStreamingUpload(t *testing.T) {
	cases := []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodPost, "/v1/workspaces/ws1/files/upload", true},
		{http.MethodPost, "/v1/workspaces/ws1/files/upload/", false},
		{http.MethodGet, "/v1/workspaces/ws1/files/upload", false},
		{http.MethodPost, "/v1/workspaces/ws1/files/delete", false},
		{http.MethodPost, "/v1/fs/upload", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		require.Equal(t, tc.want, isStreamingUpload(req), "%s %s", tc.method, tc.path)
	}
}

func TestWriteFileAtomicFromStreamsToDisk(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "big.bin")
	payload := strings.Repeat("x", 3<<20)

	written, err := writeFileAtomicFrom(target, strings.NewReader(payload), 0o640)
	require.NoError(t, err)
	require.Equal(t, int64(len(payload)), written)

	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, payload, string(data), "streamed content must match")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	}
	requireNoUploadTempFiles(t, dir)
}

func TestWriteFileAtomicFromKeepsOldFileOnReadError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "keep.bin")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))

	src := io.MultiReader(strings.NewReader("partial"), failingReader{})
	_, err := writeFileAtomicFrom(target, src, 0o644)
	require.Error(t, err)

	data, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	require.Equal(t, "old", string(data), "a failed upload must not replace the existing file")
	requireNoUploadTempFiles(t, dir)
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func requireNoUploadTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), ".tigeragent-upload-"),
			"temp file left behind: %s", entry.Name())
	}
}
