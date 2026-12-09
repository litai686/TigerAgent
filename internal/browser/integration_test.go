package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

// TestBrowserIntegration drives a real Chrome/Chromium. It is opt-in because
// CI images usually have no browser:
//
//	TIGERAGENT_BROWSER_TEST=1 go test ./internal/browser -run TestBrowserIntegration -count=1
func TestBrowserIntegration(t *testing.T) {
	if os.Getenv("TIGERAGENT_BROWSER_TEST") == "" {
		t.Skip("set TIGERAGENT_BROWSER_TEST=1 to run the real-browser integration test")
	}

	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html>
<html><head><title>Browser Tool Test</title></head>
<body>
  <button id="btn" onclick="console.log('clicked')">Go</button>
  <input id="inp" aria-label="Name">
  <div id="out"></div>
</body></html>`))
	}))
	defer httpServer.Close()

	dir := t.TempDir()
	store, err := config.Init(dir, filepath.Join(dir, ".tigerAgent"), false)
	require.NoError(t, err)
	store.Config().Browser = &config.BrowserConfig{Enabled: true}

	manager := NewManager()
	t.Cleanup(manager.CloseAll)

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	b, err := manager.Get(ctx, store, "integration-session")
	require.NoError(t, err)
	page := b.Page()

	require.NoError(t, page.Navigate(ctx, httpServer.URL, "load", 15*time.Second))

	entries, err := page.Snapshot(ctx, "", 0)
	require.NoError(t, err)
	require.NotEmpty(t, entries)

	var buttonRef, inputRef int
	for _, entry := range entries {
		if entry.Role == "button" && buttonRef == 0 {
			buttonRef = entry.Ref
		}
		if entry.Role == "textbox" && inputRef == 0 {
			inputRef = entry.Ref
		}
	}
	require.NotZero(t, buttonRef, "button not found in snapshot: %#v", entries)
	require.NotZero(t, inputRef, "textbox not found in snapshot: %#v", entries)

	require.NoError(t, page.Click(ctx, buttonRef, ""))
	require.Eventually(t, func() bool {
		for _, entry := range page.Console(50) {
			if entry.Text == "clicked" {
				return true
			}
		}
		return false
	}, 5*time.Second, 100*time.Millisecond)

	require.NoError(t, page.Type(ctx, inputRef, "", "hello"))
	value, err := page.Evaluate(ctx, "document.getElementById('inp').value")
	require.NoError(t, err)
	require.Equal(t, `"hello"`, value)

	path, size, err := page.Screenshot(ctx, false, 0, "")
	require.NoError(t, err)
	require.Greater(t, size, int64(0))
	_, statErr := os.Stat(path)
	require.NoError(t, statErr)
}

// TestBrowserIntegrationSurvivesConnectDeadline is the regression test for
// browsers handed out with the connect-time deadline still attached: page
// mouse/keyboard helpers and the console/network listeners inherit that ctx,
// so click/type/press started failing with "browser action timed out" ~2s
// after launch while snapshot/navigate kept working.
func TestBrowserIntegrationSurvivesConnectDeadline(t *testing.T) {
	if os.Getenv("TIGERAGENT_BROWSER_TEST") == "" {
		t.Skip("set TIGERAGENT_BROWSER_TEST=1 to run the real-browser integration test")
	}

	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html>
<html><head><title>Late Action Test</title></head>
<body>
  <button id="btn" onclick="console.log('clicked')">Go</button>
  <input id="inp" aria-label="Name">
</body></html>`))
	}))
	defer httpServer.Close()

	dir := t.TempDir()
	store, err := config.Init(dir, filepath.Join(dir, ".tigerAgent"), false)
	require.NoError(t, err)
	store.Config().Browser = &config.BrowserConfig{Enabled: true}

	manager := NewManager()
	t.Cleanup(manager.CloseAll)

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	b, err := manager.Get(ctx, store, "late-action-session")
	require.NoError(t, err)
	page := b.Page()
	require.NoError(t, page.Navigate(ctx, httpServer.URL, "load", 20*time.Second))

	// Let the old connect deadline (2s) pass before touching the page.
	time.Sleep(3 * time.Second)

	url, title := page.Info(ctx)
	require.Equal(t, httpServer.URL+"/", url)
	require.Equal(t, "Late Action Test", title)

	entries, err := page.Snapshot(ctx, "", 0)
	require.NoError(t, err)
	var buttonRef, inputRef int
	for _, entry := range entries {
		if entry.Role == "button" {
			buttonRef = entry.Ref
		}
		if entry.Role == "textbox" {
			inputRef = entry.Ref
		}
	}
	require.NotZero(t, buttonRef)
	require.NotZero(t, inputRef)

	require.NoError(t, page.Click(ctx, buttonRef, ""))
	require.Eventually(t, func() bool {
		for _, entry := range page.Console(50) {
			if entry.Text == "clicked" {
				return true
			}
		}
		return false
	}, 5*time.Second, 100*time.Millisecond)

	require.NoError(t, page.Type(ctx, inputRef, "", "hello"))
	value, err := page.Evaluate(ctx, "document.getElementById('inp').value")
	require.NoError(t, err)
	require.Equal(t, `"hello"`, value)

	start := time.Now()
	err = page.Click(ctx, 0, "#does-not-exist")
	require.Error(t, err)
	var be *Error
	require.ErrorAs(t, err, &be)
	require.Equal(t, ErrElementNotFound, be.Kind)
	require.Less(t, time.Since(start), 10*time.Second)

	start = time.Now()
	err = page.Click(ctx, 999, "")
	require.Error(t, err)
	require.ErrorAs(t, err, &be)
	require.Equal(t, ErrStaleRef, be.Kind)
	require.Less(t, time.Since(start), 5*time.Second)
}
