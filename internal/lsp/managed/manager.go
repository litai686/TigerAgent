package managed

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

// ErrUnknownServer is returned when a name is not in the curated catalog.
var ErrUnknownServer = errors.New("unknown managed LSP server")

// ErrPlanExpired is returned when a preview plan is missing or expired.
var ErrPlanExpired = errors.New("plan expired or not found")

// ConflictError reports a conflicting job for the same server.
type ConflictError struct {
	ExistingJobID string
}

func (e *ConflictError) Error() string {
	return "another job is running for this server: " + e.ExistingJobID
}

// ResolvedServer is the launch configuration derived from a managed install
// or a system installation.
type ResolvedServer struct {
	Name        string
	Command     string
	Args        []string
	Env         map[string]string
	FileTypes   []string
	RootMarkers []string
	InitOptions map[string]any
	Settings    map[string]any
	Version     string
	Runtime     RuntimeInfo
	Managed     bool
}

type cachedRuntime struct {
	info RuntimeInfo
	at   time.Time
}

// Manager owns the process-wide managed LSP install directory, state file
// and asynchronous install/repair jobs.
type Manager struct {
	root string

	mu      sync.Mutex
	jobs    map[string]*Job
	order   []string
	running map[string]string // server name -> job id
	plans   map[string]Plan

	runtimeMu    sync.Mutex
	runtimeCache map[string]cachedRuntime

	stateMu sync.Mutex

	pathMu    sync.Mutex
	pathCache string
	pathAt    time.Time

	proxyURL      string
	preferManaged bool
	nodeBin       string
	now           func() time.Time
	lookPath      func(string) (string, error)
	runCmd        func(ctx context.Context, name string, args ...string) *exec.Cmd
}

var (
	defaultMu      sync.Mutex
	defaultManager *Manager
)

// Default returns the process-wide manager. The first root wins so every
// workspace and the HTTP API share one install directory and job registry.
func Default(root string) *Manager {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultManager == nil {
		if root == "" {
			root = filepath.Join(config.GlobalCacheDir(), "lsp")
		}
		defaultManager = New(root)
	}
	return defaultManager
}

// New creates a manager rooted at root.
func New(root string) *Manager {
	if root == "" {
		root = filepath.Join(config.GlobalCacheDir(), "lsp")
	}
	m := &Manager{
		root:         root,
		jobs:         map[string]*Job{},
		running:      map[string]string{},
		plans:        map[string]Plan{},
		runtimeCache: map[string]cachedRuntime{},
		now:          time.Now,
		lookPath:     exec.LookPath,
		runCmd:       exec.CommandContext,
	}
	_ = os.MkdirAll(root, 0o700)
	_ = os.MkdirAll(filepath.Join(root, ".locks"), 0o700)
	_ = os.MkdirAll(filepath.Join(root, "tmp"), 0o700)
	_ = os.MkdirAll(filepath.Join(root, "servers"), 0o700)
	return m
}

// Root returns the managed install directory.
func (m *Manager) Root() string { return m.root }

// Catalog returns the curated manifests.
func (m *Manager) Catalog() []Manifest { return Catalog() }

// CatalogEntries returns catalog entries enriched with local install state.
func (m *Manager) CatalogEntries() []CatalogEntry {
	state, _ := m.readState()
	manifests := Catalog()
	out := make([]CatalogEntry, 0, len(manifests))
	for _, mf := range manifests {
		st := state.Servers[mf.Name]
		rt := m.runtimeStatus(mf.Runtime.Kind)
		out = append(out, CatalogEntry{
			Name:            mf.Name,
			DisplayName:     mf.DisplayName,
			Runtime:         RuntimeInfo{Kind: mf.Runtime.Kind, Version: rt.Version, Source: rt.Source, Path: rt.Path, Compatible: rt.Compatible},
			Version:         mf.Package.Version,
			License:         mf.License,
			Source:          mf.Source,
			Platforms:       mf.Platforms,
			AutoInstall:     mf.AutoInstall,
			Large:           mf.Large,
			Experimental:    mf.Experimental,
			ActiveVersion:   st.ActiveVersion,
			PreviousVersion: st.PreviousVersion,
			AvailableOnHost: mf.AvailableOnPlatform(),
			Fix:             m.fixFor(mf, st),
			Guide:           mf.Guide,
		})
	}
	return out
}

// Status returns the managed view for name.
func (m *Manager) Status(name string) (Status, bool) {
	mf, ok := Lookup(name)
	if !ok {
		return Status{}, false
	}
	state, _ := m.readState()
	st := state.Servers[name]
	status := Status{
		Name:            mf.Name,
		DisplayName:     mf.DisplayName,
		License:         mf.License,
		Source:          mf.Source,
		Experimental:    mf.Experimental,
		Large:           mf.Large,
		Guide:           mf.Guide,
		PreviousVersion: st.PreviousVersion,
	}
	if st.ActiveVersion != "" && st.Command != "" {
		status.Installed = true
		status.Managed = true
		status.Version = st.ActiveVersion
		status.Command = st.Command
		status.Args = append([]string(nil), st.Args...)
		status.Runtime = &RuntimeInfo{
			Kind:    st.Runtime.Kind,
			Version: st.Runtime.Version,
			Source:  st.Runtime.Source,
			Path:    st.Runtime.Path,
		}
		return status, true
	}
	if path, err := m.lookPath(mf.Command); err == nil {
		rt := m.runtimeStatus(mf.Runtime.Kind)
		status.Installed = true
		status.Managed = false
		status.Version = mf.Package.Version
		status.Command = path
		status.Args = append([]string(nil), mf.Args...)
		status.Runtime = &RuntimeInfo{Kind: rt.Kind, Version: rt.Version, Source: "system", Path: rt.Path}
		return status, true
	}
	rt := m.runtimeStatus(mf.Runtime.Kind)
	if rt.Path == "" {
		status.Reason = "missing_runtime"
		status.Guide = mf.Guide
		return status, true
	}
	status.Reason = "missing_package"
	status.Fix = &Fix{
		Kind:            "install_server",
		Server:          mf.Name,
		Version:         mf.Package.Version,
		Source:          mf.Source,
		License:         mf.License,
		RequiresConfirm: true,
	}
	return status, true
}

func (m *Manager) fixFor(mf Manifest, st ServerState) *Fix {
	if st.ActiveVersion != "" {
		return nil
	}
	// A server already resolvable on PATH is usable as-is: the managed copy is
	// an optional parallel install, not a fix. Offering install_server here
	// would put an "install" button next to an already connected client.
	if _, err := m.lookPath(mf.Command); err == nil {
		return nil
	}
	rt := m.runtimeStatus(mf.Runtime.Kind)
	if rt.Path == "" {
		return nil
	}
	return &Fix{
		Kind:            "install_server",
		Server:          mf.Name,
		Version:         mf.Package.Version,
		Source:          mf.Source,
		License:         mf.License,
		RequiresConfirm: true,
	}
}

// Resolve returns a launchable server if it is installed in the managed
// directory or already available on PATH.
func (m *Manager) Resolve(name string) (ResolvedServer, bool) {
	mf, ok := Lookup(name)
	if !ok {
		return ResolvedServer{}, false
	}
	state, _ := m.readState()
	if st := state.Servers[name]; st.ActiveVersion != "" && st.Command != "" {
		return ResolvedServer{
			Name:        name,
			Command:     st.Command,
			Args:        append([]string(nil), st.Args...),
			Env:         cloneMap(st.Env),
			FileTypes:   append([]string(nil), mf.FileTypes...),
			RootMarkers: append([]string(nil), mf.RootMarkers...),
			InitOptions: mf.InitOptions,
			Settings:    mf.Settings,
			Version:     st.ActiveVersion,
			Runtime:     RuntimeInfo{Kind: st.Runtime.Kind, Version: st.Runtime.Version, Source: st.Runtime.Source, Path: st.Runtime.Path},
			Managed:     true,
		}, true
	}
	if path, err := m.lookPath(mf.Command); err == nil {
		rt := m.runtimeStatus(mf.Runtime.Kind)
		return ResolvedServer{
			Name:        name,
			Command:     path,
			Args:        append([]string(nil), mf.Args...),
			Env:         cloneMap(mf.Env),
			FileTypes:   append([]string(nil), mf.FileTypes...),
			RootMarkers: append([]string(nil), mf.RootMarkers...),
			InitOptions: mf.InitOptions,
			Settings:    mf.Settings,
			Version:     mf.Package.Version,
			Runtime:     RuntimeInfo{Kind: rt.Kind, Version: rt.Version, Source: "system", Path: rt.Path},
		}, true
	}
	return ResolvedServer{}, false
}

// Doctor inspects the runtimes, PATH, install directory and proxy.
func (m *Manager) Doctor(context.Context) DoctorReport {
	m.mu.Lock()
	proxyURL := m.proxyURL
	m.mu.Unlock()
	report := DoctorReport{
		Path:       filepath.SplitList(os.Getenv("PATH")),
		InstallDir: InstallDir{Path: m.root},
		Proxy:      proxyInfo(proxyURL),
	}
	for _, kind := range []string{"node", "python", "go"} {
		rt := m.runtimeStatus(kind)
		report.Runtime = append(report.Runtime, rt)
		if rt.Path == "" {
			report.Problems = append(report.Problems, Problem{
				Reason:  "missing_runtime",
				Message: kind + " was not found on PATH",
			})
		}
	}
	if err := os.MkdirAll(m.root, 0o700); err == nil {
		if f, err := os.CreateTemp(m.root, ".doctor-*"); err == nil {
			report.InstallDir.Writable = true
			name := f.Name()
			f.Close()
			_ = os.Remove(name)
		}
	}
	return report
}

func (m *Manager) runtimeStatus(kind string) RuntimeInfo {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" || kind == "native" {
		return RuntimeInfo{Kind: kind, Compatible: true}
	}
	m.runtimeMu.Lock()
	if c, ok := m.runtimeCache[kind]; ok && m.now().Sub(c.at) < 30*time.Second {
		m.runtimeMu.Unlock()
		return c.info
	}
	m.runtimeMu.Unlock()

	info := RuntimeInfo{Kind: kind}
	cmdName, versionArgs := runtimeCommand(kind)
	if cmdName != "" {
		if path, err := m.lookPath(cmdName); err == nil {
			info.Path = path
			info.Source = "system"
			info.Version = commandVersion(m.runCmd, path, versionArgs)
		}
	}
	info.Compatible = info.Path != ""
	m.runtimeMu.Lock()
	m.runtimeCache[kind] = cachedRuntime{info: info, at: m.now()}
	m.runtimeMu.Unlock()
	return info
}

func runtimeCommand(kind string) (string, []string) {
	switch kind {
	case "node":
		return "node", []string{"--version"}
	case "python":
		if _, err := exec.LookPath("python"); err == nil {
			return "python", []string{"--version"}
		}
		return "python3", []string{"--version"}
	case "go":
		return "go", []string{"version"}
	default:
		return "", nil
	}
}

func commandVersion(runCmd func(context.Context, string, ...string) *exec.Cmd, path string, args []string) string {
	if runCmd == nil || path == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := runCmd(ctx, path, args...).CombinedOutput()
	if err != nil && len(out) == 0 {
		return ""
	}
	return parseVersion(string(out))
}

func parseVersion(s string) string {
	fields := strings.Fields(s)
	for _, f := range fields {
		f = strings.TrimPrefix(f, "v")
		f = strings.TrimPrefix(f, "go")
		parts := strings.SplitN(f, ".", 3)
		if len(parts) < 2 {
			continue
		}
		if _, err := strconv.Atoi(parts[0]); err != nil {
			continue
		}
		return f
	}
	return ""
}

// VersionAtLeast reports whether current >= minimum, using numeric
// dot-separated components. Non-numeric or missing values are treated as
// incompatible only when a minimum is declared.
func VersionAtLeast(current, minimum string) bool {
	if minimum == "" {
		return true
	}
	cur := versionParts(current)
	min := versionParts(minimum)
	if len(cur) == 0 || len(min) == 0 {
		return false
	}
	for i := 0; i < len(min); i++ {
		c := 0
		if i < len(cur) {
			c = cur[i]
		}
		if c != min[i] {
			return c > min[i]
		}
	}
	return true
}

func versionParts(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	v = strings.TrimPrefix(v, "go")
	v = strings.SplitN(v, "-", 2)[0]
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}

func proxyInfo(configured string) ProxyInfo {
	raw := strings.TrimSpace(configured)
	if raw == "" {
		raw = firstEnv("HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy")
	}
	if raw == "" {
		return ProxyInfo{}
	}
	masked := raw
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = url.UserPassword("***", "***")
		masked = u.String()
	}
	return ProxyInfo{Enabled: true, URL: masked}
}

func firstEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func platformID() string {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	return runtime.GOOS + "-" + arch
}
