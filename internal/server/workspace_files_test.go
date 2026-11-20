package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

func getWorkspaceJSON[T any](t *testing.T, h *e2eHarness, path string) (int, T) {
	t.Helper()
	var out T
	resp, err := h.httpSrv.Client().Get(h.httpSrv.URL + path)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(body, &out), "body: %s", string(body))
	}
	return resp.StatusCode, out
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

func TestWorkspaceFilesList(t *testing.T) {
	h := newE2EHarness(t)
	root := h.workspace.Path
	writeTestFile(t, root, "b.txt", "b")
	writeTestFile(t, root, "A.txt", "a")
	writeTestFile(t, root, "src/deep/c.txt", "c")
	writeTestFile(t, root, ".hidden", "h")
	writeTestFile(t, root, ".git/config", "[core]")

	code, listing := getWorkspaceJSON[proto.DirListing](t, h, "/v1/workspaces/"+h.workspace.ID+"/files")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "", listing.Path)
	names := make([]string, 0, len(listing.Entries))
	for _, entry := range listing.Entries {
		names = append(names, entry.Name)
	}
	// Directories first, then case-insensitive names; ".git" never appears.
	require.Equal(t, []string{"src", ".hidden", "A.txt", "b.txt"}, names)
	require.True(t, listing.Entries[0].IsDir)
	require.True(t, listing.Entries[1].Hidden)
	require.False(t, listing.Entries[2].Hidden)

	code, listing = getWorkspaceJSON[proto.DirListing](t, h, "/v1/workspaces/"+h.workspace.ID+"/files?path="+url.QueryEscape("src"))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "src", listing.Path)
	require.Len(t, listing.Entries, 1)
	require.Equal(t, "src/deep", listing.Entries[0].Path)
	require.True(t, listing.Entries[0].IsDir)
}

func TestWorkspaceFilesPathSafety(t *testing.T) {
	h := newE2EHarness(t)
	base := "/v1/workspaces/" + h.workspace.ID + "/files"
	cases := []struct {
		name string
		path string
		want int
	}{
		{"parent traversal", "../", http.StatusForbidden},
		{"nested traversal", "src/../../etc", http.StatusForbidden},
		{"git internal", ".git/config", http.StatusForbidden},
		{"nested git internal", "src/.git/config", http.StatusForbidden},
		{"absolute", filepath.ToSlash(h.workspace.Path) + "/x", http.StatusForbidden},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct {
			name string
			path string
			want int
		}{"drive relative", "C:foo", http.StatusForbidden})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _ := getWorkspaceJSON[proto.DirListing](t, h, base+"?path="+url.QueryEscape(tc.path))
			require.Equal(t, tc.want, code)
		})
	}
	// The content endpoint applies the same rules.
	code, _ := getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path="+url.QueryEscape(".git/config"))
	require.Equal(t, http.StatusForbidden, code)
}

func TestWorkspaceFilesSymlinkEscapesWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	h := newE2EHarness(t)
	outside := t.TempDir()
	writeTestFile(t, outside, "secret.txt", "secret")
	require.NoError(t, os.Symlink(outside, filepath.Join(h.workspace.Path, "escape")))
	writeTestFile(t, h.workspace.Path, "inside/target.txt", "ok")
	require.NoError(t, os.Symlink(filepath.Join(h.workspace.Path, "inside"), filepath.Join(h.workspace.Path, "alias")))

	code, listing := getWorkspaceJSON[proto.DirListing](t, h, "/v1/workspaces/"+h.workspace.ID+"/files")
	require.Equal(t, http.StatusOK, code)
	byName := map[string]proto.DirEntry{}
	for _, entry := range listing.Entries {
		byName[entry.Name] = entry
	}
	require.True(t, byName["escape"].Symlink)
	require.True(t, byName["escape"].External)
	require.False(t, byName["escape"].IsDir)
	require.False(t, byName["alias"].External)
	require.True(t, byName["alias"].IsDir)

	code, _ = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path="+url.QueryEscape("escape/secret.txt"))
	require.Equal(t, http.StatusForbidden, code)
}

func TestWorkspaceFilesContent(t *testing.T) {
	h := newE2EHarness(t)
	root := h.workspace.Path
	writeTestFile(t, root, "readme.md", "# hello\n中文\n")
	writeTestFile(t, root, "bom.txt", "\xEF\xBB\xBFbom")
	writeTestFile(t, root, "empty.txt", "")
	writeTestFile(t, root, "bin.dat", "abc\xff\xfedef")
	long := strings.Repeat("a", 5000) + "中"
	writeTestFile(t, root, "long.txt", long)
	writeTestFile(t, root, "cut.txt", strings.Repeat("b", 4095)+"中o")

	code, content := getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=readme.md")
	require.Equal(t, http.StatusOK, code)
	require.False(t, content.Binary)
	require.Equal(t, "utf-8", content.Encoding)
	require.Equal(t, 2, content.LineCount)
	require.Equal(t, "# hello\n中文\n", content.Content)
	require.False(t, content.Truncated)

	_, content = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=bom.txt")
	require.Equal(t, "utf-8-bom", content.Encoding)
	require.Equal(t, "\xEF\xBB\xBFbom", content.Content)

	_, content = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=empty.txt")
	require.False(t, content.Binary)
	require.Equal(t, 0, content.LineCount)
	require.Equal(t, "", content.Content)

	_, content = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=bin.dat")
	require.True(t, content.Binary)
	require.Equal(t, "", content.Content)
	require.Equal(t, "", content.Encoding)

	_, content = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=long.txt&max_bytes=4096")
	require.True(t, content.Truncated)
	require.Equal(t, 4096, len(content.Content))
	require.True(t, json.Valid([]byte(`"`+content.Content+`"`)), "content must be valid UTF-8")

	_, content = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=cut.txt&max_bytes=4096")
	require.True(t, content.Truncated)
	require.Equal(t, 4095, len(content.Content), "cut inside a multi-byte rune must back off to the boundary")

	code, _ = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=missing.txt")
	require.Equal(t, http.StatusNotFound, code)
	code, _ = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=readme.md&max_bytes=abc")
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content")
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/"+h.workspace.ID+"/files/content?path=.")
	require.Equal(t, http.StatusBadRequest, code)
}

func TestWorkspaceFilesUnknownWorkspace(t *testing.T) {
	h := newE2EHarness(t)
	code, _ := getWorkspaceJSON[proto.DirListing](t, h, "/v1/workspaces/does-not-exist/files")
	require.Equal(t, http.StatusNotFound, code)
	code, _ = getWorkspaceJSON[proto.FileContent](t, h, "/v1/workspaces/does-not-exist/files/content?path=a.txt")
	require.Equal(t, http.StatusNotFound, code)
}

// getWorkspaceRaw issues a GET and returns (status, headers, body bytes).
func getWorkspaceRaw(t *testing.T, h *e2eHarness, path string) (int, http.Header, []byte) {
	t.Helper()
	resp, err := h.httpSrv.Client().Get(h.httpSrv.URL + path)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header, body
}

func TestWorkspaceFileRaw(t *testing.T) {
	h := newE2EHarness(t)
	root := h.workspace.Path
	bin := "abc\xff\xfedef\x00tail"
	writeTestFile(t, root, "bin.dat", bin)
	writeTestFile(t, root, "sub/note.txt", "hello")

	code, header, body := getWorkspaceRaw(t, h, "/v1/workspaces/"+h.workspace.ID+"/files/raw?path="+url.QueryEscape("sub/note.txt"))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "hello", string(body))
	require.Equal(t, `attachment; filename="note.txt"`, header.Get("Content-Disposition"))
	require.Equal(t, "application/octet-stream", header.Get("Content-Type"))

	// Binary files download intact (files/content would refuse them).
	_, _, body = getWorkspaceRaw(t, h, "/v1/workspaces/"+h.workspace.ID+"/files/raw?path=bin.dat")
	require.Equal(t, bin, string(body))

	code, _, _ = getWorkspaceRaw(t, h, "/v1/workspaces/"+h.workspace.ID+"/files/raw?path="+url.QueryEscape("sub"))
	require.Equal(t, http.StatusBadRequest, code)
	code, _, _ = getWorkspaceRaw(t, h, "/v1/workspaces/"+h.workspace.ID+"/files/raw?path=missing.txt")
	require.Equal(t, http.StatusNotFound, code)
	code, _, _ = getWorkspaceRaw(t, h, "/v1/workspaces/"+h.workspace.ID+"/files/raw")
	require.Equal(t, http.StatusBadRequest, code)
	code, _, _ = getWorkspaceRaw(t, h, "/v1/workspaces/"+h.workspace.ID+"/files/raw?path="+url.QueryEscape(".git/config"))
	require.Equal(t, http.StatusForbidden, code)
	code, _, _ = getWorkspaceRaw(t, h, "/v1/workspaces/"+h.workspace.ID+"/files/raw?path="+url.QueryEscape("../"))
	require.Equal(t, http.StatusForbidden, code)
}

func TestWorkspaceFilesDirectoryNotReadable(t *testing.T) {
	h := newE2EHarness(t)
	code, _ := getWorkspaceJSON[proto.DirListing](t, h, "/v1/workspaces/"+h.workspace.ID+"/files?path=nope")
	require.Equal(t, http.StatusBadRequest, code)
}

// doWorkspaceJSON issues a JSON request (POST/PUT) and decodes the 200 body.
func doWorkspaceJSON[T any](t *testing.T, h *e2eHarness, method, path string, body any) (int, T) {
	t.Helper()
	var out T
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.httpSrv.URL+path, reader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.httpSrv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(data, &out), "body: %s", string(data))
	}
	return resp.StatusCode, out
}

func TestWorkspaceFilesRename(t *testing.T) {
	h := newE2EHarness(t)
	root := h.workspace.Path
	writeTestFile(t, root, "a.txt", "a")
	writeTestFile(t, root, "collision.txt", "c")
	writeTestFile(t, root, "dir/inner.txt", "i")
	base := "/v1/workspaces/" + h.workspace.ID + "/files/rename"

	code, res := doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "a.txt", Name: "b.txt"})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "b.txt", res.Path)
	require.Equal(t, "b.txt", res.Name)
	_, err := os.Stat(filepath.Join(root, "a.txt"))
	require.True(t, os.IsNotExist(err))
	require.FileExists(t, filepath.Join(root, "b.txt"))

	code, res = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "dir", Name: "folder"})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "folder", res.Path)
	require.FileExists(t, filepath.Join(root, "folder", "inner.txt"))

	code, _ = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "b.txt", Name: "b.txt"})
	require.Equal(t, http.StatusOK, code, "same-name rename is a no-op")

	code, _ = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "b.txt", Name: "collision.txt"})
	require.Equal(t, http.StatusConflict, code)

	code, _ = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "b.txt", Name: ".git"})
	require.Equal(t, http.StatusForbidden, code)

	code, _ = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "", Name: "x"})
	require.Equal(t, http.StatusBadRequest, code)

	code, _ = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "missing.txt", Name: "x"})
	require.Equal(t, http.StatusNotFound, code)

	code, _ = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "b.txt", Name: "nested/x"})
	require.Equal(t, http.StatusBadRequest, code)

	code, _ = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
		proto.FileRenameRequest{Path: "../b.txt", Name: "x"})
	require.Equal(t, http.StatusForbidden, code)

	if runtime.GOOS == "windows" {
		// Case-only rename on a case-insensitive filesystem stats the same
		// entry; it must not be reported as a collision.
		writeTestFile(t, root, "case.txt", "x")
		code, res = doWorkspaceJSON[proto.FileRenameResult](t, h, http.MethodPost, base,
			proto.FileRenameRequest{Path: "case.txt", Name: "CASE.txt"})
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, "CASE.txt", res.Path)
		require.FileExists(t, filepath.Join(root, "CASE.txt"))
	}
}

func TestWorkspaceFilesWriteContent(t *testing.T) {
	h := newE2EHarness(t)
	root := h.workspace.Path
	writeTestFile(t, root, "note.txt", "one\n")
	writeTestFile(t, root, "bom.txt", "\xEF\xBB\xBFbom")
	writeTestFile(t, root, "dir/keep.txt", "k")
	base := "/v1/workspaces/" + h.workspace.ID + "/files/content"

	code, read := getWorkspaceJSON[proto.FileContent](t, h, base+"?path=note.txt")
	require.Equal(t, http.StatusOK, code)
	mtime, size := read.ModTime, read.Size
	code, res := doWorkspaceJSON[proto.FileWriteResult](t, h, http.MethodPut, base,
		proto.FileWriteRequest{Path: "note.txt", Content: "two\n中文\n", ExpectedMTime: &mtime, ExpectedSize: &size})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "note.txt", res.Path)
	require.Equal(t, int64(len("two\n中文\n")), res.Size)
	data, err := os.ReadFile(filepath.Join(root, "note.txt"))
	require.NoError(t, err)
	require.Equal(t, "two\n中文\n", string(data))

	// Optimistic concurrency: a stale guard rejects the write with 409.
	stale := int64(1)
	code, _ = doWorkspaceJSON[proto.FileWriteResult](t, h, http.MethodPut, base,
		proto.FileWriteRequest{Path: "note.txt", Content: "x", ExpectedSize: &stale})
	require.Equal(t, http.StatusConflict, code)
	code, _ = doWorkspaceJSON[proto.FileWriteResult](t, h, http.MethodPut, base,
		proto.FileWriteRequest{Path: "note.txt", Content: "x", ExpectedMTime: &stale})
	require.Equal(t, http.StatusConflict, code)

	// The original BOM is kept when the client sends plain text.
	code, _ = doWorkspaceJSON[proto.FileWriteResult](t, h, http.MethodPut, base,
		proto.FileWriteRequest{Path: "bom.txt", Content: "bye"})
	require.Equal(t, http.StatusOK, code)
	data, err = os.ReadFile(filepath.Join(root, "bom.txt"))
	require.NoError(t, err)
	require.Equal(t, "\xEF\xBB\xBFbye", string(data))

	code, _ = doWorkspaceJSON[proto.FileWriteResult](t, h, http.MethodPut, base,
		proto.FileWriteRequest{Path: "missing.txt", Content: "x"})
	require.Equal(t, http.StatusNotFound, code)
	code, _ = doWorkspaceJSON[proto.FileWriteResult](t, h, http.MethodPut, base,
		proto.FileWriteRequest{Path: "dir", Content: "x"})
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = doWorkspaceJSON[proto.FileWriteResult](t, h, http.MethodPut, base,
		proto.FileWriteRequest{Path: ".git/config", Content: "x"})
	require.Equal(t, http.StatusForbidden, code)
	code, _ = doWorkspaceJSON[proto.FileWriteResult](t, h, http.MethodPut, base,
		proto.FileWriteRequest{Path: "note.txt", Content: "a\x00b"})
	require.Equal(t, http.StatusBadRequest, code)
}
