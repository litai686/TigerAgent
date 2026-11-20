package managed

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/lock"
)

func TestCatalogIsValid(t *testing.T) {
	seen := map[string]bool{}
	for _, mf := range Catalog() {
		if mf.Name == "" || mf.Package.Name == "" || mf.Package.Version == "" {
			t.Fatalf("incomplete manifest: %+v", mf)
		}
		if mf.License == "" || mf.Source == "" {
			t.Fatalf("manifest %s is missing license/source", mf.Name)
		}
		if seen[mf.Name] {
			t.Fatalf("duplicate manifest %s", mf.Name)
		}
		seen[mf.Name] = true
	}
	if !seen["vtsls"] || !seen["gopls"] {
		t.Fatalf("expected core manifests in catalog")
	}
}

func TestVersionAtLeast(t *testing.T) {
	tests := []struct {
		current, minimum string
		want             bool
	}{
		{"22.14.0", "20", true},
		{"18.0.0", "20", false},
		{"v24.15.0", "18", true},
		{"3.13.0", "3.9", true},
		{"go1.26.4", "1.21", true},
		{"", "1.0", false},
	}
	for _, tt := range tests {
		if got := VersionAtLeast(tt.current, tt.minimum); got != tt.want {
			t.Errorf("VersionAtLeast(%q, %q) = %v, want %v", tt.current, tt.minimum, got, tt.want)
		}
	}
}

func TestStateRoundTrip(t *testing.T) {
	m := New(t.TempDir())
	now := time.Now().UTC().Truncate(time.Second)
	if err := m.updateState(context.Background(), func(st *stateFile) error {
		st.Servers["vtsls"] = ServerState{
			Name:          "vtsls",
			ActiveVersion: "0.3.0",
			Command:       "/tmp/node",
			Args:          []string{"/tmp/vtsls.js", "--stdio"},
			InstalledAt:   now,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, err := m.readState()
	if err != nil {
		t.Fatal(err)
	}
	got := st.Servers["vtsls"]
	if got.ActiveVersion != "0.3.0" || got.Command != "/tmp/node" {
		t.Fatalf("unexpected state: %+v", got)
	}
}

func TestStatusMissingRuntime(t *testing.T) {
	m := New(t.TempDir())
	m.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	status, ok := m.Status("vtsls")
	if !ok {
		t.Fatal("vtsls should be in the catalog")
	}
	if status.Installed {
		t.Fatalf("vtsls should not be installed: %+v", status)
	}
	if status.Reason != "missing_runtime" {
		t.Fatalf("reason = %q, want missing_runtime", status.Reason)
	}
	if status.Guide == nil {
		t.Fatal("missing runtime should carry a guide")
	}
}

func TestResolveSystemInstall(t *testing.T) {
	m := New(t.TempDir())
	m.lookPath = func(name string) (string, error) {
		if name == "vtsls" {
			return "/usr/local/bin/vtsls", nil
		}
		return "", os.ErrNotExist
	}
	resolved, ok := m.Resolve("vtsls")
	if !ok {
		t.Fatal("expected system vtsls to resolve")
	}
	if resolved.Command != "/usr/local/bin/vtsls" || resolved.Managed {
		t.Fatalf("unexpected resolved server: %+v", resolved)
	}
}

// A server already installed system-wide must not be offered as "install"
// in the catalog: that fix surfaced an install button next to a connected
// client (e.g. gopls from ~/go/bin).
func TestCatalogSkipsInstallFixForSystemInstall(t *testing.T) {
	m := New(t.TempDir())
	m.lookPath = func(name string) (string, error) {
		if name == "vtsls" {
			return "/usr/local/bin/vtsls", nil
		}
		return "", os.ErrNotExist
	}
	for _, entry := range m.CatalogEntries() {
		if entry.Name != "vtsls" {
			continue
		}
		if entry.Fix != nil {
			t.Fatalf("system-installed vtsls should have no fix: %+v", entry.Fix)
		}
		return
	}
	t.Fatal("vtsls missing from catalog")
}

func TestNodeEntry(t *testing.T) {
	root := t.TempDir()
	pkgDir := filepath.Join(root, "node_modules", "@vtsls", "language-server")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"bin":{"vtsls":"bin/vtsls.js"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := nodeEntry(root, "@vtsls/language-server", "vtsls")
	if err != nil {
		t.Fatal(err)
	}
	if rel != "node_modules/@vtsls/language-server/bin/vtsls.js" {
		t.Fatalf("entry = %q", rel)
	}
}

func TestInstallPreviewAndRuntimeUnsupported(t *testing.T) {
	m := New(t.TempDir())
	plan, job, err := m.Install(context.Background(), InstallRequest{Name: "vtsls"})
	if err != nil {
		t.Fatal(err)
	}
	if plan == nil || job != nil || plan.Name != "vtsls" || plan.PlanID == "" {
		t.Fatalf("unexpected preview: plan=%+v job=%+v", plan, job)
	}
	if plan.ExpiresAt.Before(time.Now()) {
		t.Fatal("plan is already expired")
	}
	if _, _, err := m.Install(context.Background(), InstallRequest{Target: "runtime", Runtime: "node"}); err != ErrRuntimeInstallUnsupported {
		t.Fatalf("runtime install error = %v", err)
	}
}

func TestUninstallActiveWithPreviousRejected(t *testing.T) {
	m := New(t.TempDir())
	if err := m.updateState(context.Background(), func(st *stateFile) error {
		st.Servers["vtsls"] = ServerState{Name: "vtsls", ActiveVersion: "0.3.0", PreviousVersion: "0.2.0", Command: "/tmp/node"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Uninstall(context.Background(), UninstallRequest{Name: "vtsls", Version: "0.3.0", Confirm: true}); err == nil {
		t.Fatal("expected uninstall of active version to be rejected")
	}
}

// 回归锁定：HTTP 侧 202 返回后 r.Context() 立即取消，安装 job 不得被连带取消
// （历史 bug：job ctx 派生自请求 ctx，表现为「修复失败：canceled」）。
// 用预持锁把 job 卡在 lock 阶段，取消请求 ctx 后 job 必须仍在运行，
// 释放锁后继续跑到终态（fake npm 失败 → install_failed），全程不触网。
func TestInstallJobDetachedFromRequestContext(t *testing.T) {
	m := New(t.TempDir())
	m.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	// 预置托管 node 二进制，避免 ensureNodeRuntime 走网络下载
	bin := nodeBinary(filepath.Join(m.root, "runtime", "node", managedNodeVersion))
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.runCmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "adm-agent-no-such-command")
	}

	release, err := lock.File(context.Background(), filepath.Join(m.root, ".locks", "jsonls.lock"))
	if err != nil {
		t.Fatal(err)
	}
	reqCtx, cancelReq := context.WithCancel(context.Background())
	_, job, err := m.Fix(reqCtx, FixRequest{Name: "jsonls", Action: "install_server", Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if job == nil {
		t.Fatal("no job")
	}
	cancelReq()
	time.Sleep(300 * time.Millisecond)
	info, ok := m.Job(job.JobID)
	if !ok {
		t.Fatal("job vanished")
	}
	if info.Status == JobCanceled {
		t.Fatal("job must not be canceled by the HTTP request context")
	}
	release()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		info, _ = m.Job(job.JobID)
		if info.Status == JobFailed || info.Status == JobSucceeded || info.Status == JobCanceled {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info.Status != JobFailed || info.Reason != "install_failed" {
		t.Fatalf("status=%s reason=%s, want failed/install_failed", info.Status, info.Reason)
	}
}

// 回归锁定：npm 首次失败（非取消）后必须用镜像 registry 重试一次，重试成功即整体成功。
func TestNpmInstallRetriesWithMirror(t *testing.T) {
	m := New(t.TempDir())
	var calls [][]string
	m.runCmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, args...))
		if len(calls) == 1 {
			return exec.CommandContext(ctx, "adm-agent-no-such-command")
		}
		return exitZeroCmd(ctx)
	}
	job := newJob("jsonls", "server", "install_server", "4.10.0")
	if err := m.npmInstall(job, context.Background(), t.TempDir(), "pkg@1.0.0"); err != nil {
		t.Fatalf("npmInstall should succeed via mirror retry: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("want 2 attempts, got %d", len(calls))
	}
	joined := strings.Join(calls[1], " ")
	if !strings.Contains(joined, "--registry "+npmMirrorRegistry) {
		t.Fatalf("retry attempt missing mirror registry: %v", calls[1])
	}
}

// 回归锁定：job ctx 已取消时不得触发镜像重试（取消不是网络故障）。
func TestNpmInstallNoRetryAfterCancel(t *testing.T) {
	m := New(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	m.runCmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls++
		return exec.CommandContext(ctx, "adm-agent-no-such-command")
	}
	job := newJob("jsonls", "server", "install_server", "4.10.0")
	if err := m.npmInstall(job, ctx, t.TempDir(), "pkg@1.0.0"); err == nil {
		t.Fatal("want error from canceled install")
	}
	if calls != 1 {
		t.Fatalf("canceled job must not retry, calls=%d", calls)
	}
}

func exitZeroCmd(ctx context.Context) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd", "/c", "exit", "0")
	}
	return exec.CommandContext(ctx, "true")
}
