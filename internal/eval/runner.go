package eval

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/session"
)

const (
	DefaultRuns       = 3
	DefaultMaxSeconds = 300
)

var cancelGrace = 30 * time.Second

var errRunTimeout = errors.New("eval: run exceeded its time budget")

type Workspace interface {
	CreateSession(ctx context.Context, title string) (session.Session, error)
	GetSession(ctx context.Context, sessionID string) (session.Session, error)
	ListMessages(ctx context.Context, sessionID string) ([]message.Message, error)
	AgentRun(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) error
	AgentCancel(sessionID string)
}

type PrefixReporter interface {
	PrefixStats() (prefixTokens int64, toolCount int)
}

type WorkspaceFactory func(ctx context.Context, workingDir, dataDir string) (Workspace, func(), error)

type Options struct {
	Tasks    []Task
	Fixtures Fixtures
	Runs     int
	TempRoot string
	KeepTemp bool

	Model  ModelRef
	Commit string

	NewWorkspace WorkspaceFactory
	Out          io.Writer
}

type RunResult struct {
	TaskID       string           `json:"task_id"`
	Tier         string           `json:"tier,omitempty"`
	Run          int              `json:"run"`
	Passed       bool             `json:"passed"`
	Graders      []GraderResult   `json:"graders"`
	Steps        int              `json:"steps"`
	Seconds      float64          `json:"seconds"`
	Tokens       int64            `json:"tokens"`
	Cost         float64          `json:"cost"`
	Tools        []ToolCallRecord `json:"tools,omitempty"`
	FilesChanged []string         `json:"files_changed,omitempty"`
	Answer       string           `json:"answer,omitempty"`
	PrefixTokens int64            `json:"prefix_tokens,omitempty"`
	ToolCount    int              `json:"tool_count,omitempty"`
	Error        string           `json:"error,omitempty"`
	TimedOut     bool             `json:"timed_out,omitempty"`
	WorkDir      string           `json:"work_dir,omitempty"`
}

type Runner struct {
	opts Options
	out  io.Writer
}

func NewRunner(opts Options) (*Runner, error) {
	if opts.NewWorkspace == nil {
		return nil, fmt.Errorf("eval: workspace factory is required")
	}
	if opts.Runs < 0 {
		return nil, fmt.Errorf("eval: runs must not be negative")
	}
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.TempRoot == "" {
		root, err := os.MkdirTemp("", "tiger-eval-")
		if err != nil {
			return nil, fmt.Errorf("eval: create temp root: %w", err)
		}
		opts.TempRoot = root
	} else if err := os.MkdirAll(opts.TempRoot, 0o755); err != nil {
		return nil, fmt.Errorf("eval: create temp root: %w", err)
	}
	if err := Validate(opts.Tasks, opts.Fixtures.Has); err != nil {
		return nil, err
	}
	return &Runner{opts: opts, out: opts.Out}, nil
}

func (r *Runner) Close() error {
	if r.opts.KeepTemp {
		return nil
	}
	return os.RemoveAll(r.opts.TempRoot)
}

func (r *Runner) Run(ctx context.Context) []RunResult {
	var results []RunResult
	for _, task := range r.opts.Tasks {
		runs := r.runsFor(task)
		for i := 1; i <= runs; i++ {
			if ctx.Err() != nil {
				return results
			}
			result := r.runOnce(ctx, task, i)
			results = append(results, result)
			r.logf("%s run %d/%d: %s\n", task.ID, i, runs, verdictText(result))
		}
	}
	return results
}

func (r *Runner) runsFor(task Task) int {
	if r.opts.Runs > 0 {
		return r.opts.Runs
	}
	if task.Runs > 0 {
		return task.Runs
	}
	return DefaultRuns
}

func (r *Runner) runOnce(ctx context.Context, task Task, run int) RunResult {
	result := RunResult{TaskID: task.ID, Tier: task.Tier, Run: run}

	baseDir := filepath.Join(r.opts.TempRoot, fmt.Sprintf("%s-%d", task.ID, run))
	workDir := filepath.Join(baseDir, "work")
	dataDir := filepath.Join(baseDir, "data")
	result.WorkDir = workDir

	if err := r.prepare(baseDir, workDir, dataDir, task); err != nil {
		result.Error = err.Error()
		result.Graders = failedGraders(task.Graders, err)
		r.cleanup(baseDir)
		return result
	}

	trace, runErr := r.drive(ctx, task, workDir, dataDir)
	if runErr != nil {
		result.Error = runErr.Error()
	}
	if trace != nil {
		result.Steps = trace.Steps
		result.Seconds = trace.Seconds
		result.Tokens = trace.Tokens
		result.Cost = trace.Cost
		result.Tools = trace.Tools
		result.FilesChanged = trace.FilesChanged
		result.Answer = trace.FinalAnswer
		result.PrefixTokens = trace.PrefixTokens
		result.ToolCount = trace.ToolCount
		result.TimedOut = errors.Is(runErr, errRunTimeout)
		result.Graders = RunGraders(ctx, task.Graders, trace)
	} else {
		result.Graders = failedGraders(task.Graders, runErr)
	}

	result.Passed = result.Error == ""
	for _, grader := range result.Graders {
		if !grader.Passed {
			result.Passed = false
		}
	}
	r.cleanup(baseDir)
	return result
}

func (r *Runner) prepare(baseDir, workDir, dataDir string, task Task) error {
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return fmt.Errorf("create run dir: %w", err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	if err := r.opts.Fixtures.Materialize(task.Fixture, workDir); err != nil {
		return fmt.Errorf("materialize fixture %q: %w", task.Fixture, err)
	}
	if _, err := gitRun(context.Background(), workDir, "init"); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if _, err := gitRun(context.Background(), workDir, "config", "core.autocrlf", "false"); err != nil {
		return fmt.Errorf("git config: %w", err)
	}
	if _, err := gitRun(context.Background(), workDir, "add", "-A"); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	if _, err := gitRun(context.Background(), workDir,
		"-c", "user.name=tigerAgent-eval", "-c", "user.email=eval@tigerAgent.local",
		"commit", "-m", "eval baseline", "--no-gpg-sign"); err != nil {
		return fmt.Errorf("git commit baseline: %w", err)
	}
	for _, cmd := range task.Setup {
		exitCode, output, err := runShellCommand(context.Background(), workDir, cmd, 120*time.Second)
		if err != nil || exitCode != 0 {
			return fmt.Errorf("setup %q failed (exit %d): %s", cmd, exitCode, truncate(output, 300))
		}
	}
	return nil
}

func (r *Runner) drive(ctx context.Context, task Task, workDir, dataDir string) (*RunTrace, error) {
	ws, cleanup, err := r.opts.NewWorkspace(ctx, workDir, dataDir)

	unwound := true
	if cleanup != nil {
		defer func() {
			if unwound {
				cleanup()
			}
		}()
	}
	if err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}

	sess, err := ws.CreateSession(ctx, "eval "+task.ID)
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}

	budget := task.Budget.MaxSeconds
	if budget <= 0 {
		budget = DefaultMaxSeconds
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(budget)*time.Second)
	defer cancel()

	started := time.Now()
	errCh := make(chan error, 1)
	go func() { errCh <- ws.AgentRun(runCtx, sess.ID, task.Prompt) }()

	var runErr error
	timedOut := false
	select {
	case runErr = <-errCh:
	case <-runCtx.Done():
		timedOut = true
		ws.AgentCancel(sess.ID)
		select {
		case runErr = <-errCh:
		case <-time.After(cancelGrace):
			unwound = false
			runErr = fmt.Errorf("run did not unwind within %s of cancel", cancelGrace)
		}
	}
	elapsed := time.Since(started).Seconds()

	trace := &RunTrace{
		WorkDir: workDir,
		Seconds: elapsed,
	}

	if reporter, ok := ws.(PrefixReporter); ok {
		trace.PrefixTokens, trace.ToolCount = reporter.PrefixStats()
	}

	messages, listErr := ws.ListMessages(ctx, sess.ID)
	if listErr != nil {
		r.logf("%s: collect messages: %v\n", task.ID, listErr)
	}
	for _, msg := range messages {
		if msg.Role == message.Assistant {
			trace.Steps++
			if text := msg.Content().Text; strings.TrimSpace(text) != "" {
				trace.FinalAnswer = text
			}
		}
		for _, call := range msg.ToolCalls() {
			trace.Tools = append(trace.Tools, ToolCallRecord{Name: call.Name, Input: call.Input})
		}
	}

	if after, getErr := ws.GetSession(ctx, sess.ID); getErr == nil {
		trace.Tokens = after.PromptTokens + after.CompletionTokens
		trace.Cost = after.Cost
	}

	baseline, gitErr := gitRun(ctx, workDir, "rev-list", "--max-parents=0", "HEAD")
	if gitErr == nil {
		if changed, err := changedSince(ctx, workDir, strings.TrimSpace(baseline)); err == nil {
			trace.FilesChanged = changed
		}
	}

	if timedOut {
		return trace, fmt.Errorf("%w after %ds", errRunTimeout, budget)
	}
	if runErr != nil {
		return trace, fmt.Errorf("agent run: %w", runErr)
	}
	slices.Sort(trace.FilesChanged)
	return trace, nil
}

func (r *Runner) cleanup(baseDir string) {
	if r.opts.KeepTemp {
		r.logf("kept temp tree: %s\n", baseDir)
		return
	}
	if err := os.RemoveAll(baseDir); err != nil {
		r.logf("cleanup %s: %v\n", baseDir, err)
	}
}

func (r *Runner) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.out, format, args...)
}

func verdictText(result RunResult) string {
	if result.Passed {
		return "PASS"
	}
	for _, grader := range result.Graders {
		if !grader.Passed {
			return "FAIL (" + grader.Type + ": " + grader.Detail + ")"
		}
	}
	return "FAIL (" + result.Error + ")"
}

func failedGraders(graders []Grader, err error) []GraderResult {
	detail := "未执行"
	if err != nil {
		detail = "未执行: " + err.Error()
	}
	results := make([]GraderResult, 0, len(graders))
	for _, grader := range graders {
		results = append(results, GraderResult{Type: grader.Type, Passed: false, Detail: detail})
	}
	return results
}

func changedSince(ctx context.Context, dir, baseline string) ([]string, error) {
	diff, err := gitRun(ctx, dir, "diff", "--name-only", baseline)
	if err != nil {
		return nil, err
	}
	untracked, err := gitRun(ctx, dir, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var changed []string
	add := func(list string) {
		for _, line := range strings.Split(strings.ReplaceAll(list, "\r\n", "\n"), "\n") {
			path := strings.TrimSpace(line)
			if path == "" || seen[path] {
				continue
			}
			seen[path] = true
			changed = append(changed, path)
		}
	}
	add(diff)
	add(untracked)
	return changed, nil
}

func gitRun(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		return string(stdout), fmt.Errorf("git %s: %w (%s)",
			strings.Join(args, " "), err, truncate(stderr.String(), 300))
	}
	return string(stdout), nil
}
