package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/lock"
)

// ErrRuntimeInstallUnsupported is returned until the managed runtime
// downloader (P2) is implemented.
var ErrRuntimeInstallUnsupported = errors.New("managed runtime download is not implemented yet")

// ErrManagedRuntimeDisabled is returned when options.lsp_managed_runtime=off.
var ErrManagedRuntimeDisabled = errors.New("managed LSP downloads are disabled")

// ErrMissingRuntime marks an install that cannot proceed until the required
// runtime is installed.
var ErrMissingRuntime = errors.New("required runtime is not available")

// ErrInvalidVersion is returned when a requested version is neither the
// active nor the previous installed version.
var ErrInvalidVersion = errors.New("version is not installed")

const planTTL = 5 * time.Minute

// 公共镜像：首次安装走用户自己的配置（.npmrc / pip.conf / env），
// 失败后才回退到镜像重试一次，救活 registry.npmjs.org / pypi.org
// 连接不稳定的机器；镜像对海外用户同样可用，只是非首选。
const (
	npmMirrorRegistry = "https://registry.npmmirror.com"
	pipMirrorIndex    = "https://pypi.tuna.tsinghua.edu.cn/simple"
)

// Install starts (or previews) a server installation.
func (m *Manager) Install(ctx context.Context, req InstallRequest) (*Plan, *JobInfo, error) {
	target := strings.ToLower(strings.TrimSpace(req.Target))
	if target == "" {
		target = "server"
	}
	if target == "runtime" {
		return nil, nil, ErrRuntimeInstallUnsupported
	}
	mf, ok := Lookup(req.Name)
	if !ok {
		return nil, nil, ErrUnknownServer
	}
	if !mf.AvailableOnPlatform() {
		return nil, nil, fmt.Errorf("server %s is not available on %s", mf.Name, platformID())
	}
	version := strings.TrimSpace(req.Version)
	if version == "" {
		version = mf.Package.Version
	}
	if version != mf.Package.Version {
		return nil, nil, fmt.Errorf("version %s is not allowed by manifest %s", version, mf.Package.Version)
	}

	plan := m.newPlan(mf, "install_server", version)
	if !req.Confirm {
		return &plan, nil, nil
	}
	if req.PlanID != "" {
		p, ok := m.takePlan(req.PlanID)
		if !ok {
			return nil, nil, ErrPlanExpired
		}
		if p.Name != mf.Name || p.Action != "install_server" || p.Version != version {
			return nil, nil, ErrPlanExpired
		}
	}
	job, err := m.startInstallJob(ctx, mf, "install_server", version)
	return nil, job, err
}

// Fix starts (or previews) a repair action.
func (m *Manager) Fix(ctx context.Context, req FixRequest) (*Plan, *JobInfo, error) {
	mf, ok := Lookup(req.Name)
	if !ok {
		return nil, nil, ErrUnknownServer
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	version := strings.TrimSpace(req.Version)
	if version == "" {
		version = mf.Package.Version
	}
	state, _ := m.readState()
	st := state.Servers[mf.Name]

	switch action {
	case "install_runtime", "upgrade_runtime":
		return nil, nil, ErrRuntimeInstallUnsupported
	case "rollback":
		if st.PreviousVersion == "" {
			return nil, nil, fmt.Errorf("no previous version to roll back to")
		}
		version = st.PreviousVersion
	case "repair", "reinstall", "retry", "install_server", "upgrade_server", "":
		if action == "" {
			action = "repair"
		}
		if action != "upgrade_server" && st.ActiveVersion != "" && req.Version == "" {
			version = st.ActiveVersion
		}
		if version == "" {
			version = mf.Package.Version
		}
	default:
		return nil, nil, fmt.Errorf("unsupported fix action %q", action)
	}
	if action != "rollback" && version != mf.Package.Version && version != st.ActiveVersion {
		return nil, nil, fmt.Errorf("version %s is not allowed by manifest %s", version, mf.Package.Version)
	}

	plan := m.newPlan(mf, action, version)
	if !req.Confirm {
		return &plan, nil, nil
	}
	if req.PlanID != "" {
		p, ok := m.takePlan(req.PlanID)
		if !ok {
			return nil, nil, ErrPlanExpired
		}
		if p.Name != mf.Name || p.Action != action || p.Version != version {
			return nil, nil, ErrPlanExpired
		}
	}
	if action == "rollback" {
		job, err := m.startRollbackJob(ctx, mf, version)
		return nil, job, err
	}
	job, err := m.startInstallJob(ctx, mf, action, version)
	return nil, job, err
}

// Uninstall starts (or previews) removal of a managed server version.
func (m *Manager) Uninstall(ctx context.Context, req UninstallRequest) (*Plan, *JobInfo, error) {
	mf, ok := Lookup(req.Name)
	if !ok {
		return nil, nil, ErrUnknownServer
	}
	state, _ := m.readState()
	version := strings.TrimSpace(req.Version)
	if version == "" {
		version = state.Servers[req.Name].ActiveVersion
	}
	if version == "" {
		return nil, nil, fmt.Errorf("server %s is not installed", req.Name)
	}
	cur := state.Servers[req.Name]
	if cur.ActiveVersion == version && cur.PreviousVersion != "" {
		return nil, nil, fmt.Errorf("rollback before uninstalling the active version %s", version)
	}
	if version != cur.ActiveVersion && version != cur.PreviousVersion {
		return nil, nil, fmt.Errorf("%w: %s", ErrInvalidVersion, version)
	}
	plan := m.newPlan(mf, "uninstall", version)
	if !req.Confirm {
		return &plan, nil, nil
	}
	if req.PlanID != "" {
		p, ok := m.takePlan(req.PlanID)
		if !ok || p.Name != mf.Name || p.Action != "uninstall" || p.Version != version {
			return nil, nil, ErrPlanExpired
		}
	}
	job, err := m.startUninstallJob(ctx, mf, version)
	return nil, job, err
}

func (m *Manager) startInstallJob(ctx context.Context, mf Manifest, action, version string) (*JobInfo, error) {
	if existing := m.sameJob(mf.Name, action, version); existing != nil {
		info := existing.snapshot()
		info.Deduplicated = true
		return &info, nil
	}
	if conflict := m.conflict(mf.Name); conflict != nil {
		return nil, conflict
	}
	job := newJob(mf.Name, "server", action, version)
	// job 必须脱离调用方的请求 ctx：HTTP 侧 202 返回后 r.Context() 立即取消，
	// 派生 ctx 会让后台安装立刻变成 canceled。取消只走显式的 CancelJob。
	jobCtx, cancel := context.WithCancel(context.Background())
	job.setCancel(cancel)
	m.registerJob(job)
	id := job.info.JobID
	go func() {
		defer cancel()
		defer m.unregisterRunning(mf.Name, id)
		m.runInstall(jobCtx, job, mf, action, version)
	}()
	info := job.snapshot()
	return &info, nil
}

func (m *Manager) startRollbackJob(ctx context.Context, mf Manifest, version string) (*JobInfo, error) {
	if conflict := m.conflict(mf.Name); conflict != nil {
		return nil, conflict
	}
	job := newJob(mf.Name, "server", "rollback", version)
	jobCtx, cancel := context.WithCancel(context.Background())
	job.setCancel(cancel)
	m.registerJob(job)
	id := job.info.JobID
	go func() {
		defer cancel()
		defer m.unregisterRunning(mf.Name, id)
		m.runRollback(jobCtx, job, mf, version)
	}()
	info := job.snapshot()
	return &info, nil
}

func (m *Manager) startUninstallJob(ctx context.Context, mf Manifest, version string) (*JobInfo, error) {
	if conflict := m.conflict(mf.Name); conflict != nil {
		return nil, conflict
	}
	job := newJob(mf.Name, "server", "uninstall", version)
	jobCtx, cancel := context.WithCancel(context.Background())
	job.setCancel(cancel)
	m.registerJob(job)
	id := job.info.JobID
	go func() {
		defer cancel()
		defer m.unregisterRunning(mf.Name, id)
		m.runUninstall(jobCtx, job, mf, version)
	}()
	info := job.snapshot()
	return &info, nil
}

func (m *Manager) runInstall(ctx context.Context, job *Job, mf Manifest, action, version string) {
	job.setPhase("lock", 5, "waiting for install lock")
	locksDir := filepath.Join(m.root, ".locks")
	release, err := lock.File(ctx, filepath.Join(locksDir, mf.Name+".lock"))
	if err != nil {
		m.failJob(job, "lock_failed", err)
		return
	}
	defer release()

	state, err := m.installServer(ctx, job, mf, version)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			job.finish(JobCanceled, "canceled", "canceled", nil)
			return
		}
		m.failJob(job, "install_failed", err)
		return
	}
	job.setPhase("state", 95, "writing state")
	err = m.updateState(ctx, func(st *stateFile) error {
		prev := st.Servers[mf.Name]
		next := state
		if prev.ActiveVersion != "" && prev.ActiveVersion != version {
			next.PreviousVersion = prev.ActiveVersion
		} else if prev.PreviousVersion != "" {
			next.PreviousVersion = prev.PreviousVersion
		}
		st.Servers[mf.Name] = next
		return nil
	})
	if err != nil {
		m.failJob(job, "state_write_failed", err)
		return
	}
	job.finish(JobSucceeded, "", "", nil)
}

func (m *Manager) runRollback(ctx context.Context, job *Job, mf Manifest, version string) {
	job.setPhase("rollback", 50, "switching active version")
	err := m.updateState(ctx, func(st *stateFile) error {
		cur := st.Servers[mf.Name]
		if cur.PreviousVersion == "" {
			return fmt.Errorf("no previous version")
		}
		if cur.PreviousVersion != version {
			return fmt.Errorf("version %s is not the previous version", version)
		}
		if cur.ActiveVersion == version {
			return fmt.Errorf("version %s is already active", version)
		}
		prev := cur.PreviousVersion
		cur.PreviousVersion = cur.ActiveVersion
		cur.ActiveVersion = prev
		st.Servers[mf.Name] = cur
		return nil
	})
	if err != nil {
		m.failJob(job, "rollback_failed", err)
		return
	}
	job.finish(JobSucceeded, "", "", nil)
}

func (m *Manager) runUninstall(ctx context.Context, job *Job, mf Manifest, version string) {
	job.setPhase("uninstall", 50, "removing "+version)
	dir := filepath.Join(m.root, "servers", mf.Name, version)
	if !withinDir(filepath.Join(m.root, "servers"), dir) {
		m.failJob(job, "uninstall_failed", fmt.Errorf("unsafe version %q", version))
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		m.failJob(job, "uninstall_failed", err)
		return
	}
	err := m.updateState(ctx, func(st *stateFile) error {
		cur := st.Servers[mf.Name]
		if cur.ActiveVersion == version {
			if cur.PreviousVersion != "" {
				cur.ActiveVersion = cur.PreviousVersion
				cur.PreviousVersion = ""
			} else {
				cur.ActiveVersion = ""
				cur.Command = ""
				cur.Args = nil
			}
		} else if cur.PreviousVersion == version {
			cur.PreviousVersion = ""
		}
		if cur.ActiveVersion == "" && cur.PreviousVersion == "" {
			delete(st.Servers, mf.Name)
		} else {
			st.Servers[mf.Name] = cur
		}
		return nil
	})
	if err != nil {
		m.failJob(job, "state_write_failed", err)
		return
	}
	job.finish(JobSucceeded, "", "", nil)
}

func (m *Manager) failJob(job *Job, reason string, err error) {
	if errors.Is(err, ErrMissingRuntime) {
		reason = "missing_runtime"
	}
	fix := &Fix{Kind: "retry", Server: job.info.Name}
	job.finish(JobFailed, reason, err.Error(), fix)
}

func (m *Manager) installServer(ctx context.Context, job *Job, mf Manifest, version string) (ServerState, error) {
	rt := m.runtimeStatus(mf.Runtime.Kind)
	m.mu.Lock()
	preferManaged := m.preferManaged
	m.mu.Unlock()
	if mf.Runtime.Kind == "node" && (preferManaged || rt.Path == "") {
		var err error
		rt, err = m.ensureNodeRuntime(ctx, job)
		if err != nil {
			return ServerState{}, err
		}
	}
	if rt.Path == "" {
		return ServerState{}, fmt.Errorf("%w: %s not found on PATH", ErrMissingRuntime, mf.Runtime.Kind)
	}
	if !VersionAtLeast(rt.Version, mf.Runtime.MinVersion) {
		return ServerState{}, fmt.Errorf("%w: %s %s is older than required %s", ErrMissingRuntime, mf.Runtime.Kind, rt.Version, mf.Runtime.MinVersion)
	}

	tmp, err := os.MkdirTemp(filepath.Join(m.root, "tmp"), mf.Name+"-"+version+"-")
	if err != nil {
		return ServerState{}, err
	}
	defer os.RemoveAll(tmp)

	switch mf.Package.Registry {
	case "npm":
		if err := m.npmInstall(job, ctx, tmp, mf.Package.Name+"@"+version); err != nil {
			return ServerState{}, err
		}
		rel, err := nodeEntry(tmp, mf.Package.Name, mf.Package.Bin)
		if err != nil {
			return ServerState{}, err
		}
		nodePath := rt.Path
		target := filepath.Join(m.root, "servers", mf.Name, version)
		job.setPhase("verify", 80, "activating "+version)
		if err := replaceDir(tmp, target); err != nil {
			return ServerState{}, err
		}
		entry := filepath.Join(target, filepath.FromSlash(rel))
		if _, err := os.Stat(entry); err != nil {
			return ServerState{}, fmt.Errorf("installed entry %s not found", entry)
		}
		return ServerState{
			Name:          mf.Name,
			ActiveVersion: version,
			Command:       nodePath,
			Args:          append([]string{entry}, mf.Args...),
			Env:           cloneMap(mf.Env),
			Entry:         rel,
			Runtime:       RuntimeState{Kind: "node", Version: rt.Version, Source: rt.Source, Path: rt.Path},
			InstalledAt:   m.now(),
		}, nil
	case "pypi":
		job.setPhase("install", 20, "creating virtualenv")
		target := filepath.Join(m.root, "servers", mf.Name, version)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return ServerState{}, err
		}
		// A venv records its own absolute path in scripts and pyvenv.cfg, so it
		// must be created at the final location; moving it afterwards breaks
		// the entry points.
		backup := ""
		if _, err := os.Stat(target); err == nil {
			backup = target + ".old-" + time.Now().UTC().Format("20060102T150405")
			if err := os.Rename(target, backup); err != nil {
				return ServerState{}, err
			}
		}
		rollback := func() {
			_ = os.RemoveAll(target)
			if backup != "" {
				_ = os.Rename(backup, target)
			}
		}
		if _, err := m.run(job, ctx, filepath.Dir(target), nil, rt.Path, "-m", "venv", target); err != nil {
			rollback()
			return ServerState{}, err
		}
		python := venvPython(target)
		if python == "" {
			rollback()
			return ServerState{}, fmt.Errorf("virtualenv python not found")
		}
		if err := m.pipInstall(job, ctx, target, python, mf.Package.Name+"=="+version); err != nil {
			rollback()
			return ServerState{}, err
		}
		job.setPhase("verify", 80, "activating "+version)
		bin := venvBin(target, mf.Package.Bin)
		if bin == "" {
			rollback()
			return ServerState{}, fmt.Errorf("%s entry point not found in virtualenv", mf.Package.Bin)
		}
		if backup != "" {
			_ = os.RemoveAll(backup)
		}
		return ServerState{
			Name:          mf.Name,
			ActiveVersion: version,
			Command:       bin,
			Args:          append([]string(nil), mf.Args...),
			Env:           cloneMap(mf.Env),
			Runtime:       RuntimeState{Kind: "python", Version: rt.Version, Source: "system", Path: rt.Path},
			InstalledAt:   m.now(),
		}, nil
	case "go":
		target := filepath.Join(m.root, "servers", mf.Name, version)
		binDir := filepath.Join(target, "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			return ServerState{}, err
		}
		job.setPhase("install", 30, "go install "+mf.Package.Name)
		env := []string{"GOBIN=" + binDir, "GO111MODULE=on"}
		if _, err := m.run(job, ctx, m.root, env, rt.Path, "install", mf.Package.Name+"@"+version); err != nil {
			return ServerState{}, err
		}
		bin := filepath.Join(binDir, mf.Package.Bin)
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		if _, err := os.Stat(bin); err != nil {
			return ServerState{}, fmt.Errorf("installed binary %s not found", bin)
		}
		return ServerState{
			Name:          mf.Name,
			ActiveVersion: version,
			Command:       bin,
			Args:          append([]string(nil), mf.Args...),
			Env:           cloneMap(mf.Env),
			Runtime:       RuntimeState{Kind: "go", Version: rt.Version, Source: "system", Path: rt.Path},
			InstalledAt:   m.now(),
		}, nil
	default:
		return ServerState{}, fmt.Errorf("unsupported registry %q", mf.Package.Registry)
	}
}

func (m *Manager) run(job *Job, ctx context.Context, dir string, extraEnv []string, name string, args ...string) (string, error) {
	cmd := m.runCmd(ctx, name, args...)
	cmd.Dir = dir
	env := m.installEnv()
	env = append(env, extraEnv...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	job.appendLog("$ " + name + " " + strings.Join(args, " ") + "\n" + text + "\n")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return text, ctxErr
		}
		return text, fmt.Errorf("%s failed: %w", name, err)
	}
	return text, nil
}

// npmInstall 安装 npm 包：首次尊重用户自己的 npm 配置，失败（且非 job 被取消）
// 时用公共镜像重试一次。两次都失败时返回首次的错误——它是用户配置环境的
// 真实报错，镜像重试的错误只会引入镜像域名噪音。
func (m *Manager) npmInstall(job *Job, ctx context.Context, dir, spec string) error {
	job.setPhase("install", 20, "installing "+spec)
	base := []string{"install", "--prefix", dir, "--no-audit", "--no-fund", "--omit=dev", "--ignore-scripts"}
	_, firstErr := m.run(job, ctx, dir, nil, "npm", append(append([]string(nil), base...), spec)...)
	if firstErr == nil {
		return nil
	}
	if ctx.Err() != nil || errors.Is(firstErr, context.Canceled) {
		return firstErr
	}
	job.setPhase("retry", 30, "retrying via mirror "+npmMirrorRegistry)
	if _, err := m.run(job, ctx, dir, nil, "npm", append(append(append([]string(nil), base...), "--registry", npmMirrorRegistry), spec)...); err != nil {
		return firstErr
	}
	return nil
}

// pipInstall 安装 PyPI 包，镜像回退策略同 npmInstall。
func (m *Manager) pipInstall(job *Job, ctx context.Context, dir, python, spec string) error {
	job.setPhase("install", 45, "installing "+spec)
	base := []string{"-m", "pip", "install", "--disable-pip-version-check", "--no-input"}
	_, firstErr := m.run(job, ctx, dir, nil, python, append(append([]string(nil), base...), spec)...)
	if firstErr == nil {
		return nil
	}
	if ctx.Err() != nil || errors.Is(firstErr, context.Canceled) {
		return firstErr
	}
	job.setPhase("retry", 55, "retrying via mirror "+pipMirrorIndex)
	if _, err := m.run(job, ctx, dir, nil, python, append(append(append([]string(nil), base...), "-i", pipMirrorIndex), spec)...); err != nil {
		return firstErr
	}
	return nil
}

func nodeEntry(prefix, pkg, bin string) (string, error) {
	path := filepath.Join(prefix, "node_modules", filepath.FromSlash(pkg), "package.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var meta struct {
		Bin json.RawMessage `json:"bin"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", err
	}
	var single string
	if err := json.Unmarshal(meta.Bin, &single); err == nil && single != "" {
		return filepath.ToSlash(filepath.Join("node_modules", filepath.FromSlash(pkg), single)), nil
	}
	var many map[string]string
	if err := json.Unmarshal(meta.Bin, &many); err != nil {
		return "", fmt.Errorf("package %s has no usable bin entry", pkg)
	}
	if bin != "" {
		if rel, ok := many[bin]; ok {
			return filepath.ToSlash(filepath.Join("node_modules", filepath.FromSlash(pkg), rel)), nil
		}
	}
	for _, rel := range many {
		return filepath.ToSlash(filepath.Join("node_modules", filepath.FromSlash(pkg), rel)), nil
	}
	return "", fmt.Errorf("package %s has no bin entry", pkg)
}

func replaceDir(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	backup := ""
	if _, err := os.Stat(dst); err == nil {
		backup = dst + ".old-" + time.Now().UTC().Format("20060102T150405")
		if err := os.Rename(dst, backup); err != nil {
			return err
		}
	}
	if err := os.Rename(src, dst); err != nil {
		if backup != "" {
			_ = os.Rename(backup, dst)
		}
		return err
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return nil
}

func venvPython(root string) string {
	candidates := []string{
		filepath.Join(root, "bin", "python"),
		filepath.Join(root, "bin", "python3"),
		filepath.Join(root, "Scripts", "python.exe"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

func venvBin(root, name string) string {
	candidates := []string{
		filepath.Join(root, "bin", name),
		filepath.Join(root, "Scripts", name+".exe"),
		filepath.Join(root, "Scripts", name),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

func (m *Manager) newPlan(mf Manifest, action, version string) Plan {
	steps := []string{"install_server"}
	if mf.Package.Registry == "pypi" {
		steps = []string{"create_venv", "install_pypi"}
	} else if mf.Package.Registry == "go" {
		steps = []string{"go_install"}
	} else {
		steps = []string{"npm_install"}
	}
	plan := Plan{
		PlanID:          "lsp-plan-" + time.Now().UTC().Format("20060102T150405.000000000"),
		Name:            mf.Name,
		Action:          action,
		Runtime:         mf.Runtime,
		Version:         version,
		Source:          mf.Source,
		License:         mf.License,
		Steps:           steps,
		RequiresConfirm: true,
		ExpiresAt:       m.now().Add(planTTL),
	}
	if action == "uninstall" || action == "rollback" {
		plan.Steps = []string{action}
	}
	m.mu.Lock()
	m.cleanupPlansLocked()
	m.plans[plan.PlanID] = plan
	m.mu.Unlock()
	return plan
}

func (m *Manager) takePlan(id string) (Plan, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanupPlansLocked()
	p, ok := m.plans[id]
	if !ok {
		return Plan{}, false
	}
	delete(m.plans, id)
	return p, true
}

func (m *Manager) cleanupPlansLocked() {
	now := m.now()
	for id, p := range m.plans {
		if !p.ExpiresAt.After(now) {
			delete(m.plans, id)
		}
	}
}
