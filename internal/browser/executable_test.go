package browser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

func TestResolveExecutableExplicit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chrome-test")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))

	got, err := resolveExecutable(&config.BrowserConfig{Executable: path})
	require.NoError(t, err)
	require.Equal(t, path, got)
}

func TestResolveExecutableEnvOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chrome-env")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("TIGERAGENT_BROWSER_EXE", path)
	t.Setenv("CHROME_PATH", "")

	got, err := resolveExecutable(&config.BrowserConfig{})
	require.NoError(t, err)
	require.Equal(t, path, got)
}

func TestHostMatches(t *testing.T) {
	require.True(t, hostMatches("localhost", "localhost"))
	require.True(t, hostMatches("*.example.com", "app.example.com"))
	require.True(t, hostMatches("*.example.com", "example.com"))
	require.False(t, hostMatches("*.example.com", "evil-example.com"))
	require.True(t, hostMatches("*", "anything.test"))
}

func TestValidateURLDefaultHosts(t *testing.T) {
	cfg := &config.BrowserConfig{}
	require.NoError(t, ValidateURL(cfg, "http://localhost:5173/"))
	require.NoError(t, ValidateURL(cfg, "http://127.0.0.1:3000/"))
	require.Error(t, ValidateURL(cfg, "https://example.com/"))
	require.Error(t, ValidateURL(cfg, "file:///tmp/index.html"))

	fileCfg := &config.BrowserConfig{AllowFile: true}
	require.NoError(t, ValidateURL(fileCfg, "file:///tmp/index.html"))
}
