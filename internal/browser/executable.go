package browser

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/go-rod/rod/lib/launcher"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

// resolveExecutable finds a Chromium-family browser. Explicit configuration
// and environment variables win over platform defaults. It never downloads a
// browser; managed download is a later fallback owned by the caller.
func resolveExecutable(cfg *config.BrowserConfig) (string, error) {
	var candidates []string
	if cfg != nil && cfg.Executable != "" {
		candidates = append(candidates, cfg.Executable)
	}
	for _, env := range []string{"CHROME_PATH", "TIGERAGENT_BROWSER_EXE"} {
		if value := os.Getenv(env); value != "" {
			candidates = append(candidates, value)
		}
	}
	candidates = append(candidates, platformCandidates()...)

	for _, candidate := range candidates {
		if path, ok := existingExecutable(candidate); ok {
			return path, nil
		}
	}

	// Rod knows a few extra locations, including its own downloaded browser.
	if path, ok := launcher.LookPath(); ok {
		return path, nil
	}

	return "", newError(ErrMissingDependency,
		fmt.Sprintf("no Chrome/Chromium/Edge executable found on %s", runtime.GOOS),
		"install Chrome or Chromium, or set browser.executable")
}

func existingExecutable(candidate string) (string, bool) {
	if candidate == "" {
		return "", false
	}
	if filepath.IsAbs(candidate) {
		info, err := os.Stat(candidate)
		return candidate, err == nil && !info.IsDir()
	}
	path, err := exec.LookPath(candidate)
	return path, err == nil
}

func platformCandidates() []string {
	switch runtime.GOOS {
	case "windows":
		return windowsCandidates()
	case "darwin":
		return darwinCandidates()
	default:
		return linuxCandidates()
	}
}

func windowsCandidates() []string {
	var out []string
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		if base := os.Getenv(env); base != "" {
			out = append(out,
				filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"),
			)
		}
	}
	return out
}

func darwinCandidates() []string {
	home, _ := os.UserHomeDir()
	apps := []string{"/Applications", filepath.Join(home, "Applications")}
	var out []string
	for _, dir := range apps {
		out = append(out,
			filepath.Join(dir, "Google Chrome.app", "Contents", "MacOS", "Google Chrome"),
			filepath.Join(dir, "Chromium.app", "Contents", "MacOS", "Chromium"),
			filepath.Join(dir, "Brave Browser.app", "Contents", "MacOS", "Brave Browser"),
			filepath.Join(dir, "Microsoft Edge.app", "Contents", "MacOS", "Microsoft Edge"),
		)
	}
	return out
}

func linuxCandidates() []string {
	return []string{
		"google-chrome",
		"google-chrome-stable",
		"chromium",
		"chromium-browser",
		"microsoft-edge",
		"microsoft-edge-stable",
		// Snap/Flatpak variants are intentionally last: confinement can block
		// a profile outside the user's home directory.
		"/snap/bin/chromium",
	}
}
