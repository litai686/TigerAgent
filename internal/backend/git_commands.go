package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tigerAgent/tigerAgent/internal/httpproxy"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

// Errors returned by the Git command catalog/executor. The HTTP layer maps
// them to 400 / 409.
var (
	ErrGitCommandUnknown = errors.New("未知的 Git 命令")
	ErrGitCommandParam   = errors.New("Git 命令参数错误")
	ErrGitCommandBusy    = errors.New("该工作区已有写类 Git 命令在执行")
)

// Command groups, risk levels and confirmation levels exposed by
// GET /v1/workspaces/{id}/git/commands.
const (
	gitGroupRead   = "read"
	gitGroupSync   = "sync"
	gitGroupChange = "change"
	gitGroupDanger = "danger"

	gitRiskRead   = "read"
	gitRiskWrite  = "write"
	gitRiskDanger = "danger"

	gitConfirmNone   = "none"
	gitConfirmNormal = "normal"
	gitConfirmStrong = "strong"
)

const (
	gitExecStdoutLimit = 512 << 10
	gitExecStderrLimit = 256 << 10
)

// gitCommandParam is the internal schema of one parameter.
type gitCommandParam struct {
	Name     string
	Type     string
	Required bool
	Default  string
	Min      int
	Max      int
	MaxLen   int
	Options  []string
	// NoStat skips the workspace containment/stat check for "path" params.
	// Used by read-only history commands where the path may no longer exist
	// in the working tree (e.g. a file deleted by a later commit). The value
	// still goes through CleanWorkspaceRel and is passed after "--".
	NoStat bool
}

// gitCommandSpec is one built-in command. Build returns argv without the
// leading "git". It may only combine parameter values and fixed constants;
// command lines are never re-tokenised from client input.
type gitCommandSpec struct {
	ID      string
	Group   string
	Risk    string
	Confirm string
	Network bool
	Mutates bool
	Timeout time.Duration
	Preview string
	Params  []gitCommandParam
	Build   func(values map[string]string) ([]string, error)
}

var gitCommandSpecs = []gitCommandSpec{
	{
		ID: "status", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 15 * time.Second, Preview: "git status --short --branch",
		Build: func(map[string]string) ([]string, error) {
			return []string{"status", "--short", "--branch"}, nil
		},
	},
	{
		ID: "log", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 20 * time.Second, Preview: "git log --oneline --graph --decorate -n {limit}",
		Params: []gitCommandParam{{Name: "limit", Type: "int", Default: "20", Min: 1, Max: 200}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"log", "--oneline", "--graph", "--decorate", "-n", v["limit"]}, nil
		},
	},
	{
		ID: "show_head", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 20 * time.Second, Preview: "git show --stat --oneline HEAD",
		Build: func(map[string]string) ([]string, error) {
			return []string{"show", "--stat", "--oneline", "HEAD"}, nil
		},
	},
	{
		ID: "show_commit", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 20 * time.Second, Preview: "git show --name-status --format= --relative -z --find-renames {rev}",
		Params: []gitCommandParam{{Name: "rev", Type: "rev", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"show", "--name-status", "--format=", "--relative", "-z", "--find-renames", v["rev"]}, nil
		},
	},
	{
		ID: "commit_file_diff", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 20 * time.Second, Preview: "git show --format= --no-ext-diff --no-textconv --unified=3 --relative {rev} -- {path}",
		Params: []gitCommandParam{
			{Name: "rev", Type: "rev", Required: true},
			// 历史提交里的文件可能已从工作区删除（甚至父目录也不存在），不能走存在性校验。
			{Name: "path", Type: "path", Required: true, NoStat: true},
		},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"show", "--format=", "--no-ext-diff", "--no-textconv", "--unified=3", "--relative", v["rev"], "--", v["path"]}, nil
		},
	},
	{
		ID: "commit_detail", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 20 * time.Second, Preview: "git show --numstat --format=<hash NUL author NUL email NUL date NUL subject NUL body NUL> {rev}",
		Params: []gitCommandParam{{Name: "rev", Type: "rev", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"show", "--numstat", "--format=%H%x00%an%x00%ae%x00%aI%x00%s%x00%b%x00", v["rev"]}, nil
		},
	},
	{
		ID: "branch_list", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 15 * time.Second, Preview: "git branch -a -vv",
		Build: func(map[string]string) ([]string, error) {
			return []string{"branch", "-a", "-vv"}, nil
		},
	},
	{
		ID: "remote_list", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 15 * time.Second, Preview: "git remote -v",
		Build: func(map[string]string) ([]string, error) {
			return []string{"remote", "-v"}, nil
		},
	},
	{
		ID: "tag_list", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 15 * time.Second, Preview: "git tag --list --sort=-creatordate",
		Build: func(map[string]string) ([]string, error) {
			return []string{"tag", "--list", "--sort=-creatordate"}, nil
		},
	},
	{
		ID: "diff_stat", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 15 * time.Second, Preview: "git diff --stat",
		Params: []gitCommandParam{{Name: "staged", Type: "bool", Default: "false"}},
		Build: func(v map[string]string) ([]string, error) {
			args := []string{"diff", "--stat"}
			if v["staged"] == "true" {
				args = append(args, "--cached")
			}
			return args, nil
		},
	},
	{
		ID: "stash_list", Group: gitGroupRead, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 15 * time.Second, Preview: "git stash list",
		Build: func(map[string]string) ([]string, error) {
			return []string{"stash", "list"}, nil
		},
	},
	{
		ID: "fetch", Group: gitGroupSync, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Network: true, Mutates: true, Timeout: 120 * time.Second, Preview: "git fetch --all --prune",
		Build: func(map[string]string) ([]string, error) {
			return []string{"fetch", "--all", "--prune"}, nil
		},
	},
	{
		ID: "pull", Group: gitGroupSync, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Network: true, Mutates: true, Timeout: 120 * time.Second, Preview: "git pull --ff-only",
		Build: func(map[string]string) ([]string, error) {
			return []string{"pull", "--ff-only"}, nil
		},
	},
	{
		ID: "push", Group: gitGroupSync, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Network: true, Mutates: true, Timeout: 120 * time.Second, Preview: "git push",
		Build: func(map[string]string) ([]string, error) {
			return []string{"push"}, nil
		},
	},
	{
		ID: "add_all", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNone,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git add -A -- .",
		Build: func(map[string]string) ([]string, error) {
			return []string{"add", "-A", "--", "."}, nil
		},
	},
	{
		ID: "add_file", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNone,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git add -- {path}",
		Params: []gitCommandParam{{Name: "path", Type: "path", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"add", "--", v["path"]}, nil
		},
	},
	{
		ID: "unstage_file", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNone,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git reset -- {path}",
		Params: []gitCommandParam{{Name: "path", Type: "path", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"reset", "--", v["path"]}, nil
		},
	},
	{
		ID: "unstage_all", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNone,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git reset -- .",
		Build: func(map[string]string) ([]string, error) {
			return []string{"reset", "--", "."}, nil
		},
	},
	{
		ID: "commit", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Mutates: true, Timeout: 60 * time.Second, Preview: "git commit -m {message}",
		Params: []gitCommandParam{{Name: "message", Type: "text", Required: true, MaxLen: 2000}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"commit", "-m", v["message"]}, nil
		},
	},
	{
		ID: "stash_push", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git stash push -m {message} -- .",
		Params: []gitCommandParam{{Name: "message", Type: "text", MaxLen: 200}},
		Build: func(v map[string]string) ([]string, error) {
			args := []string{"stash", "push"}
			if msg := v["message"]; msg != "" {
				args = append(args, "-m", msg)
			}
			return append(args, "--", "."), nil
		},
	},
	{
		ID: "stash_pop", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git stash pop",
		Build: func(map[string]string) ([]string, error) {
			return []string{"stash", "pop"}, nil
		},
	},
	{
		ID: "switch_branch", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git switch {branch}",
		Params: []gitCommandParam{{Name: "branch", Type: "branch", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"switch", v["branch"]}, nil
		},
	},
	{
		ID: "branch_create", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git switch -c {branch}",
		Params: []gitCommandParam{{Name: "branch", Type: "branch", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"switch", "-c", v["branch"]}, nil
		},
	},
	{
		ID: "merge", Group: gitGroupChange, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Mutates: true, Timeout: 60 * time.Second, Preview: "git merge --no-edit {branch}",
		Params: []gitCommandParam{{Name: "branch", Type: "branch", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"merge", "--no-edit", v["branch"]}, nil
		},
	},
	{
		ID: "restore_file", Group: gitGroupDanger, Risk: gitRiskDanger, Confirm: gitConfirmStrong,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git restore --worktree -- {path}",
		Params: []gitCommandParam{{Name: "path", Type: "path", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"restore", "--worktree", "--", v["path"]}, nil
		},
	},
	{
		ID: "branch_delete", Group: gitGroupDanger, Risk: gitRiskDanger, Confirm: gitConfirmStrong,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git branch -d {branch}",
		Params: []gitCommandParam{{Name: "branch", Type: "branch", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"branch", "-d", v["branch"]}, nil
		},
	},
	{
		ID: "reset_soft", Group: gitGroupDanger, Risk: gitRiskWrite, Confirm: gitConfirmNormal,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git reset --soft {rev}",
		Params: []gitCommandParam{{Name: "rev", Type: "rev", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"reset", "--soft", v["rev"]}, nil
		},
	},
	{
		ID: "reset_hard", Group: gitGroupDanger, Risk: gitRiskDanger, Confirm: gitConfirmStrong,
		Mutates: true, Timeout: 30 * time.Second, Preview: "git reset --hard {rev}",
		Params: []gitCommandParam{{Name: "rev", Type: "rev", Required: true}},
		Build: func(v map[string]string) ([]string, error) {
			return []string{"reset", "--hard", v["rev"]}, nil
		},
	},
	{
		ID: "clean_dry_run", Group: gitGroupDanger, Risk: gitRiskRead, Confirm: gitConfirmNone,
		Timeout: 60 * time.Second, Preview: "git clean -nd",
		Build: func(map[string]string) ([]string, error) {
			return []string{"clean", "-nd"}, nil
		},
	},
	{
		ID: "clean_force", Group: gitGroupDanger, Risk: gitRiskDanger, Confirm: gitConfirmStrong,
		Mutates: true, Timeout: 60 * time.Second, Preview: "git clean -fd",
		Build: func(map[string]string) ([]string, error) {
			return []string{"clean", "-fd"}, nil
		},
	},
}

func init() {
	seen := make(map[string]struct{}, len(gitCommandSpecs))
	for _, spec := range gitCommandSpecs {
		if _, dup := seen[spec.ID]; dup {
			panic("duplicate git command id: " + spec.ID)
		}
		seen[spec.ID] = struct{}{}
	}
}

func gitCommandByID(id string) (gitCommandSpec, bool) {
	for _, spec := range gitCommandSpecs {
		if spec.ID == id {
			return spec, true
		}
	}
	return gitCommandSpec{}, false
}

// GitCommandCatalog returns the static command catalog. It never runs git.
func GitCommandCatalog() proto.GitCommandList {
	out := make([]proto.GitCommand, 0, len(gitCommandSpecs))
	for _, spec := range gitCommandSpecs {
		params := make([]proto.GitCommandParam, 0, len(spec.Params))
		for _, p := range spec.Params {
			params = append(params, proto.GitCommandParam{
				Name: p.Name, Type: p.Type, Required: p.Required, Default: p.Default,
				Min: p.Min, Max: p.Max, MaxLen: p.MaxLen, Options: p.Options,
			})
		}
		out = append(out, proto.GitCommand{
			ID: spec.ID, Group: spec.Group, Risk: spec.Risk, Confirm: spec.Confirm,
			Network: spec.Network, Mutates: spec.Mutates,
			TimeoutSec: int(spec.Timeout / time.Second), Preview: spec.Preview, Params: params,
		})
	}
	return proto.GitCommandList{Commands: out}
}

// RunGitCommand validates and executes one catalog command for a workspace.
// A non-zero git exit code is returned inside the result (nil error); only
// validation, concurrency and process-start failures produce an error.
func (b *Backend) RunGitCommand(ctx context.Context, workspaceID string, req proto.GitExecRequest) (proto.GitExecResult, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return proto.GitExecResult{}, err
	}
	spec, ok := gitCommandByID(strings.TrimSpace(req.ID))
	if !ok {
		return proto.GitExecResult{}, fmt.Errorf("%w: %s", ErrGitCommandUnknown, req.ID)
	}
	if spec.Confirm != gitConfirmNone && strings.TrimSpace(req.Ack) != spec.Confirm {
		return proto.GitExecResult{}, fmt.Errorf("%w: 该操作需要确认（%s）", ErrGitCommandParam, spec.Confirm)
	}
	if info, statErr := os.Stat(ws.Path); statErr != nil || !info.IsDir() {
		return proto.GitExecResult{}, fmt.Errorf("项目目录不存在: %s", ws.Path)
	}

	root, err := WorkspaceRoot(ws.Path)
	if err != nil {
		return proto.GitExecResult{}, err
	}
	values, err := validateGitCommandParams(ctx, spec, req.Params, root)
	if err != nil {
		return proto.GitExecResult{}, err
	}
	args, err := spec.Build(values)
	if err != nil {
		return proto.GitExecResult{}, fmt.Errorf("%w: %v", ErrGitCommandParam, err)
	}

	if spec.Mutates {
		lock := b.gitCommandLock(root)
		if !lock.TryLock() {
			return proto.GitExecResult{}, ErrGitCommandBusy
		}
		defer lock.Unlock()
	}

	runCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()

	argv := append([]string{"-c", "color.ui=false", "-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(runCtx, "git", argv...)
	cmd.Dir = ws.Path
	cmd.Env = gitCommandEnv(ws.Env, spec.Mutates)
	cmd.Stdin = nil
	cmd.WaitDelay = 5 * time.Second
	stdout := &cappedBuffer{limit: gitExecStdoutLimit}
	stderr := &cappedBuffer{limit: gitExecStderrLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	start := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(start)

	result := proto.GitExecResult{
		ID:         spec.ID,
		Display:    "git " + quoteArgs(args),
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		DurationMS: elapsed.Milliseconds(),
		Truncated:  stdout.truncated || stderr.truncated,
	}
	if stdout.truncated {
		result.Stdout += "\n[输出已截断]"
	}
	if stderr.truncated {
		result.Stderr += "\n[输出已截断]"
	}

	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		result.ExitCode = -1
		result.TimedOut = true
		msg := fmt.Sprintf("命令超时（%ds）", int(spec.Timeout/time.Second))
		result.Stderr = strings.TrimRight(result.Stderr, "\n") + "\n" + msg + "\n"
	case runErr != nil:
		var exitErr *exec.ExitError
		var execErr *exec.Error
		switch {
		case errors.As(runErr, &exitErr):
			result.ExitCode = exitErr.ExitCode()
		case errors.As(runErr, &execErr):
			return proto.GitExecResult{}, fmt.Errorf("无法启动 git: %w", execErr)
		default:
			return proto.GitExecResult{}, runErr
		}
	}

	slog.Info("git command executed",
		"workspace_id", workspaceID,
		"id", spec.ID,
		"exit_code", result.ExitCode,
		"duration_ms", result.DurationMS,
		"timed_out", result.TimedOut,
	)
	return result, nil
}

// gitCommandLock returns the per-directory mutex shared by write commands.
// The key is the resolved workspace root rather than the workspace id: a
// workspace re-created for the same directory must reuse the same lock, or a
// write command still running from the torn-down workspace could interleave
// with a new one. Entries are kept for the process lifetime, so the map is
// bounded by the number of distinct project paths instead of workspace ids.
func (b *Backend) gitCommandLock(key string) *sync.Mutex {
	b.gitCmdMu.Lock()
	defer b.gitCmdMu.Unlock()
	if b.gitCmdLocks == nil {
		b.gitCmdLocks = make(map[string]*sync.Mutex)
	}
	lock, ok := b.gitCmdLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		b.gitCmdLocks[key] = lock
	}
	return lock
}

// validateGitCommandParams trims, type-checks and range-checks the submitted
// parameters, returning canonical values for Build. Keys outside the schema
// are rejected so the panel cannot smuggle extra git flags.
func validateGitCommandParams(ctx context.Context, spec gitCommandSpec, params map[string]string, workspaceRoot string) (map[string]string, error) {
	known := make(map[string]gitCommandParam, len(spec.Params))
	for _, p := range spec.Params {
		known[p.Name] = p
	}
	for key := range params {
		if _, ok := known[key]; !ok {
			return nil, fmt.Errorf("%w: 不支持的参数 %s", ErrGitCommandParam, key)
		}
	}
	values := make(map[string]string, len(spec.Params))
	for _, p := range spec.Params {
		raw, present := params[p.Name]
		raw = strings.TrimSpace(raw)
		if !present || raw == "" {
			if p.Required {
				return nil, fmt.Errorf("%w: 缺少必填参数 %s", ErrGitCommandParam, p.Name)
			}
			values[p.Name] = p.Default
			continue
		}
		if strings.ContainsRune(raw, 0) {
			return nil, fmt.Errorf("%w: 参数 %s 含非法字符", ErrGitCommandParam, p.Name)
		}
		switch p.Type {
		case "int":
			n, err := strconv.Atoi(raw)
			if err != nil {
				return nil, fmt.Errorf("%w: 参数 %s 必须是整数", ErrGitCommandParam, p.Name)
			}
			if (p.Min != 0 || p.Max != 0) && (n < p.Min || n > p.Max) {
				return nil, fmt.Errorf("%w: 参数 %s 超出范围 %d..%d", ErrGitCommandParam, p.Name, p.Min, p.Max)
			}
			values[p.Name] = strconv.Itoa(n)
		case "bool":
			switch strings.ToLower(raw) {
			case "true", "1":
				values[p.Name] = "true"
			case "false", "0":
				values[p.Name] = "false"
			default:
				return nil, fmt.Errorf("%w: 参数 %s 必须是布尔值", ErrGitCommandParam, p.Name)
			}
		case "text":
			maxLen := p.MaxLen
			if maxLen == 0 {
				maxLen = 2000
			}
			if utf8.RuneCountInString(raw) > maxLen {
				return nil, fmt.Errorf("%w: 参数 %s 超过最大长度 %d", ErrGitCommandParam, p.Name, maxLen)
			}
			values[p.Name] = raw
		case "branch":
			if err := validateBranchName(ctx, raw); err != nil {
				return nil, err
			}
			values[p.Name] = raw
		case "rev":
			if err := validateRev(raw); err != nil {
				return nil, err
			}
			values[p.Name] = raw
		case "path":
			if len(raw) > 4096 {
				return nil, fmt.Errorf("%w: 参数 %s 过长", ErrGitCommandParam, p.Name)
			}
			if strings.HasPrefix(raw, "-") {
				return nil, fmt.Errorf("%w: 参数 %s 非法", ErrGitCommandParam, p.Name)
			}
			cleaned, err := CleanWorkspaceRel(raw)
			if err != nil {
				return nil, err
			}
			if !p.NoStat {
				if _, err := ResolveWorkspacePath(workspaceRoot, cleaned); err != nil {
					return nil, err
				}
			}
			values[p.Name] = cleaned
		default:
			return nil, fmt.Errorf("%w: 参数 %s 类型不支持", ErrGitCommandParam, p.Name)
		}
	}
	return values, nil
}

var revPattern = regexp.MustCompile(`^[A-Za-z0-9._/@{}^~-]+$`)

func validateRev(rev string) error {
	if len(rev) == 0 || len(rev) > 200 {
		return fmt.Errorf("%w: rev 长度非法", ErrGitCommandParam)
	}
	if strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, ": \t\r\n") {
		return fmt.Errorf("%w: rev 含非法字符", ErrGitCommandParam)
	}
	if !revPattern.MatchString(rev) {
		return fmt.Errorf("%w: rev 含非法字符", ErrGitCommandParam)
	}
	return nil
}

func validateBranchName(ctx context.Context, branch string) error {
	if len(branch) == 0 || len(branch) > 200 {
		return fmt.Errorf("%w: 分支名长度非法", ErrGitCommandParam)
	}
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, ".") {
		return fmt.Errorf("%w: 分支名不能以 - 或 . 开头", ErrGitCommandParam)
	}
	for _, r := range branch {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: 分支名含空白或控制字符", ErrGitCommandParam)
		}
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "//") ||
		strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".lock") ||
		strings.ContainsAny(branch, `\~^:?*[`) || strings.Contains(branch, "@{") {
		return fmt.Errorf("%w: 分支名含非法序列", ErrGitCommandParam)
	}
	// git check-ref-format is the authoritative check; it needs no repo. If
	// git itself is missing the exec path will surface that later.
	checkCtx, cancel := context.WithTimeout(ctx, gitProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, "git", "check-ref-format", "--branch", branch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr == nil {
		return nil
	}
	var execErr *exec.Error
	if errors.As(runErr, &execErr) {
		return nil
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = runErr.Error()
	}
	return fmt.Errorf("%w: 分支名非法: %s", ErrGitCommandParam, firstLine(msg))
}

// gitCommandEnv builds the child environment: the server environment, the
// workspace overrides, then the git-specific settings.
func gitCommandEnv(wsEnv []string, mutates bool) []string {
	env := append(os.Environ(), wsEnv...)
	extra := []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
		"PAGER=cat",
		"GIT_LITERAL_PATHSPECS=1",
	}
	if !mutates {
		extra = append(extra, "GIT_OPTIONAL_LOCKS=0")
	}
	if enabled, rawURL, effective := httpproxy.Snapshot(); enabled && effective {
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			extra = append(extra, key+"="+rawURL)
		}
		noProxy := os.Getenv("NO_PROXY")
		if noProxy == "" {
			noProxy = os.Getenv("no_proxy")
		}
		noProxy = strings.TrimSuffix(noProxy, ",")
		if noProxy != "" {
			noProxy += ","
		}
		noProxy += "localhost,127.0.0.1,::1"
		extra = append(extra, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
	}
	return append(env, extra...)
}

// quoteArgs renders argv for display only (POSIX-style quoting); it never
// participates in execution.
func quoteArgs(args []string) string {
	parts := make([]string, len(args))
	for i, arg := range args {
		parts[i] = quoteArg(arg)
	}
	return strings.Join(parts, " ")
}

var plainArgPattern = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func quoteArg(arg string) string {
	if arg != "" && plainArgPattern.MatchString(arg) {
		return arg
	}
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return `"` + replacer.Replace(arg) + `"`
}

func firstLine(s string) string {
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		return s[:idx]
	}
	return s
}

// cappedBuffer collects at most limit bytes and records the overflow.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		if len(p) > 0 {
			c.truncated = true
		}
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = c.buf.Write(p[:remaining])
		c.truncated = true
		return len(p), nil
	}
	_, _ = c.buf.Write(p)
	return len(p), nil
}

func (c *cappedBuffer) String() string { return c.buf.String() }
