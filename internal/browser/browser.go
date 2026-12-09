package browser

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/executil"
)

// Browser owns one browser process and its first page.
type Browser struct {
	mu          sync.Mutex
	rb          *rod.Browser
	cmd         *exec.Cmd
	page        *Page
	executable  string
	profileDir  string
	ephemeral   bool
	idleTimeout time.Duration
	closed      bool
}

// Status is the JSON-friendly state returned by action=status.
type Status struct {
	Executable string `json:"executable"`
	Version    string `json:"version,omitempty"`
	ProfileDir string `json:"profile_dir,omitempty"`
	URL        string `json:"url,omitempty"`
	Title      string `json:"title,omitempty"`
}

// newBrowser launches a dedicated headless Chrome for one session. The server
// runs without a desktop, so there is no headed mode.
func newBrowser(store *config.ConfigStore, sessionID string, profileDir string, ephemeral bool) (*Browser, error) {
	cfg := store.Config().Browser
	if cfg == nil || !cfg.Enabled {
		return nil, newError(ErrNotStarted, "browser tool is disabled", "set browser.enabled=true in tigerAgent.json")
	}
	executable, err := resolveExecutable(cfg)
	if err != nil {
		return nil, err
	}

	port, err := freeDebugPort()
	if err != nil {
		cleanupProfile(profileDir, ephemeral)
		return nil, newError(ErrLaunchFailed, "failed to allocate a debug port: "+err.Error(), "retry action=start")
	}

	args := []string{
		"--headless=new",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--disable-dev-shm-usage",
	}
	if cfg.NoSandbox {
		args = append(args, "--no-sandbox")
	}
	if runtime.GOOS == "windows" {
		args = append(args, "--disable-features=CalculateNativeWinOcclusion")
	}
	args = append(args, "about:blank")

	cmd := executil.Command(executable, args...)
	var stderr syncBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cleanupProfile(profileDir, ephemeral)
		return nil, newError(ErrLaunchFailed,
			fmt.Sprintf("failed to launch %s: %v", executable, err),
			"check browser.executable and the browser version")
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	controlURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	rb, err := connectBrowser(controlURL, exited)
	if err != nil {
		terminateBrowser(cmd)
		cleanupProfile(profileDir, ephemeral)
		message := fmt.Sprintf("failed to launch %s: %v", executable, err)
		if text := stderr.String(); text != "" {
			message += ": " + truncate(text, 600)
		} else {
			message += " (args: " + truncate(strings.Join(args, " "), 600) + ")"
		}
		return nil, newError(ErrLaunchFailed, message, "check browser.executable and the browser version")
	}
	page, err := rb.Page(proto.TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		_ = rb.Close()
		terminateBrowser(cmd)
		cleanupProfile(profileDir, ephemeral)
		return nil, newError(ErrLaunchFailed, "failed to create a page: "+err.Error(), "retry action=start")
	}

	dataDir := store.Config().Options.DataDirectory
	shotsDir := filepath.Join(dataDir, "browser", "shots", sessionHash(store.WorkingDir(), sessionID))
	_ = os.MkdirAll(shotsDir, 0o700)

	maxConsole := cfg.MaxConsoleEntries
	if maxConsole <= 0 {
		maxConsole = 200
	}
	maxNetwork := cfg.MaxNetworkEntries
	if maxNetwork <= 0 {
		maxNetwork = 200
	}
	idleSeconds := cfg.IdleTimeoutSec
	if idleSeconds <= 0 {
		idleSeconds = 300
	}

	return &Browser{
		rb:          rb,
		cmd:         cmd,
		page:        newPage(page, shotsDir, maxConsole, maxNetwork),
		executable:  executable,
		profileDir:  profileDir,
		ephemeral:   ephemeral,
		idleTimeout: time.Duration(idleSeconds) * time.Second,
	}, nil
}

// Page returns the browser's single page.
func (b *Browser) Page() *Page {
	return b.page
}

// Status reads the browser version and current page title.
func (b *Browser) Status(ctx context.Context) Status {
	status := Status{
		Executable: b.executable,
		ProfileDir: b.profileDir,
	}
	if version, err := b.rb.Version(); err == nil {
		status.Version = version.Product
	}
	if url, title := b.page.Info(ctx); url != "" || title != "" {
		status.URL = url
		status.Title = title
	}
	return status
}

// Close stops the page and the browser process. It is safe to call twice.
func (b *Browser) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()

	if b.page != nil {
		_ = b.page.Close()
	}
	if b.rb != nil {
		_ = b.rb.Close()
	}
	if b.cmd != nil {
		terminateBrowser(b.cmd)
	}
	if b.ephemeral {
		cleanupProfile(b.profileDir, true)
	}
	return nil
}

func freeDebugPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func connectBrowser(controlURL string, exited <-chan error) (*rod.Browser, error) {
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for {
		if exited != nil {
			select {
			case err := <-exited:
				// Chromium may exit the launcher process after spawning the
				// real browser. Only a non-zero exit is fatal; on a clean exit
				// keep polling for the debug port opened by the child.
				if err != nil {
					return nil, fmt.Errorf("browser process exited before the debug port opened: %w", err)
				}
				exited = nil
			default:
			}
		}
		resolved, err := launcher.ResolveURL(controlURL)
		if err == nil {
			rb := rod.New().ControlURL(resolved)
			if err := connectRod(rb, 3*time.Second); err == nil {
				return rb, nil
			} else {
				lastErr = err
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = fmt.Errorf("no debug endpoint at %s", controlURL)
			}
			return nil, lastErr
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// connectRod bounds one Connect attempt without attaching the deadline to the
// browser. rod derives its event bus from the browser ctx, so a connect-time
// timeout kept on the instance silently stops console/network events and
// makes page mouse/keyboard helpers fail with "browser action timed out" as
// soon as it expires.
func connectRod(rb *rod.Browser, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- rb.Connect() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		go func() {
			if err := <-done; err == nil {
				_ = rb.Close()
			}
		}()
		return fmt.Errorf("connect timed out after %s", timeout)
	}
}

func terminateBrowser(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if runtime.GOOS == "windows" {
		if err := executil.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F").Run(); err != nil {
			_ = cmd.Process.Kill()
		}
		return
	}
	_ = cmd.Process.Kill()
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func cleanupProfile(dir string, ephemeral bool) {
	if !ephemeral || dir == "" {
		return
	}
	// Chromium can hold profile files for a moment after the process exits.
	for range 5 {
		if err := os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
