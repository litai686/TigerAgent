package managed

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// SetProxy sets the proxy used by npm/pip/go install subprocesses.
func (m *Manager) SetProxy(url string) {
	m.mu.Lock()
	m.proxyURL = strings.TrimSpace(url)
	m.mu.Unlock()
}

// Path returns a normalized PATH for managed LSP children and installers.
func (m *Manager) Path() string {
	m.pathMu.Lock()
	defer m.pathMu.Unlock()
	if m.pathCache != "" && time.Since(m.pathAt) < 5*time.Minute {
		return m.pathCache
	}
	m.mu.Lock()
	nodeBin := m.nodeBin
	m.mu.Unlock()
	parts := filepath.SplitList(os.Getenv("PATH"))
	if nodeBin != "" {
		parts = append([]string{filepath.Dir(nodeBin)}, parts...)
	}
	parts = append([]string{
		filepath.Join(m.root, "bin"),
		filepath.Join(m.root, "runtime", "node", "current", "bin"),
		filepath.Join(m.root, "runtime", "python", "current", "bin"),
	}, parts...)
	home, _ := os.UserHomeDir()
	if home != "" {
		parts = append(parts,
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".volta", "bin"),
			filepath.Join(home, ".nvm", "current", "bin"),
			filepath.Join(home, "Library", "pnpm"),
		)
	}
	switch runtime.GOOS {
	case "darwin":
		parts = append(parts, "/opt/homebrew/bin", "/usr/local/bin")
	case "windows":
		appData := os.Getenv("APPDATA")
		local := os.Getenv("LOCALAPPDATA")
		if appData != "" {
			parts = append(parts, filepath.Join(appData, "npm"))
		}
		if local != "" {
			parts = append(parts,
				filepath.Join(local, "Programs", "Python", "Python313", "Scripts"),
				filepath.Join(local, "pnpm"),
			)
		}
	default:
		parts = append(parts, "/usr/local/bin", "/usr/bin", "/bin")
	}
	if runtime.GOOS != "windows" {
		if shell := os.Getenv("SHELL"); shell != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			out, err := exec.CommandContext(ctx, shell, "-lc", `printf %s "$PATH"`).Output()
			cancel()
			if err == nil {
				parts = append(parts, filepath.SplitList(string(out))...)
			}
		}
	}
	m.pathCache = joinPath(parts)
	m.pathAt = time.Now()
	return m.pathCache
}

func joinPath(parts []string) string {
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		key := p
		if runtime.GOOS == "windows" {
			key = strings.ToLower(p)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, p)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

func (m *Manager) installEnv() []string {
	env := os.Environ()
	env = append(env, "PATH="+m.Path())
	m.mu.Lock()
	proxy := m.proxyURL
	m.mu.Unlock()
	if proxy != "" {
		env = append(env,
			"HTTP_PROXY="+proxy,
			"HTTPS_PROXY="+proxy,
			"http_proxy="+proxy,
			"https_proxy="+proxy,
		)
	}
	return env
}
