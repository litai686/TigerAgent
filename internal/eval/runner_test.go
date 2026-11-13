package eval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/session"
)

// fakeWorkspace stands in for the real app assembly so the runner can be
// exercised without a model call.
type fakeWorkspace struct {
	workDir     string
	cancelCalls int
	prompt      string
	run         func(ctx context.Context, prompt string) error
	messages    []message.Message
	sess        session.Session
}

func (f *fakeWorkspace) CreateSession(context.Context, string) (session.Session, error) {
	f.sess = session.Session{ID: "sess-1"}
	return f.sess, nil
}

func (f *fakeWorkspace) GetSession(context.Context, string) (session.Session, error) {
	return f.sess, nil
}

func (f *fakeWorkspace) ListMessages(context.Context, string) ([]message.Message, error) {
	return f.messages, nil
}

func (f *fakeWorkspace) AgentRun(ctx context.Context, _, prompt string, _ ...message.Attachment) error {
	f.prompt = prompt
	if f.run != nil {
		return f.run(ctx, prompt)
	}
	return nil
}

func (f *fakeWorkspace) AgentCancel(string) { f.cancelCalls++ }

func newFakeRunner(t *testing.T, tasks []Task, ws *fakeWorkspace, runs int) *Runner {
	t.Helper()
	runner, err := NewRunner(Options{
		Tasks:    tasks,
		Fixtures: EmbeddedFixtures(),
		Runs:     runs,
		TempRoot: t.TempDir(),
		Model:    ModelRef{Provider: "p", Model: "m"},
		Commit:   "abc123",
		Out:      os.Stdout,
		NewWorkspace: func(_ context.Context, workDir, _ string) (Workspace, func(), error) {
			ws.workDir = workDir
			return ws, func() {}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.Close() })
	return runner
}

func TestRunnerFailsGraderWhenFileUnchanged(t *testing.T) {
	ws := &fakeWorkspace{}
	task := Task{
		ID:      "edit",
		Fixture: "fixture-go",
		Prompt:  "add lsp_rename",
		Runs:    1,
		Graders: []Grader{{Type: GraderFileContains, Path: "internal/tools/registry.go", Regex: "lsp_rename"}},
	}
	results := newFakeRunner(t, []Task{task}, ws, 0).Run(context.Background())

	require.Len(t, results, 1)
	assert.False(t, results[0].Passed, "an unchanged file must fail file_contains")
	assert.Equal(t, "add lsp_rename", ws.prompt)
	require.Len(t, results[0].Graders, 1)
	assert.False(t, results[0].Graders[0].Passed)
}

func TestRunnerPassesWhenAgentEditsTheFixture(t *testing.T) {
	ws := &fakeWorkspace{}
	ws.run = func(_ context.Context, _ string) error {
		path := filepath.Join(ws.workDir, "internal", "tools", "registry.go")
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		updated := strings.Replace(string(data), "\"grep\",", "\"grep\",\n\t\"lsp_rename\",", 1)
		return os.WriteFile(path, []byte(updated), 0o644)
	}
	ws.messages = []message.Message{
		{Role: message.Assistant, Parts: []message.ContentPart{
			message.TextContent{Text: ""},
			message.ToolCall{ID: "1", Name: "edit", Input: `{"path":"internal/tools/registry.go"}`},
		}},
		{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "done"}}},
	}

	task := Task{
		ID:      "edit",
		Fixture: "fixture-go",
		Prompt:  "add lsp_rename",
		Runs:    1,
		Graders: []Grader{
			{Type: GraderFileContains, Path: "internal/tools/registry.go", Regex: "lsp_rename"},
			{Type: GraderFilesChangedMax, Count: 1},
			{Type: GraderToolUsed, Tools: []string{"edit"}},
			{Type: GraderAnswerContains, Regex: "done"},
		},
	}
	results := newFakeRunner(t, []Task{task}, ws, 0).Run(context.Background())

	require.Len(t, results, 1)
	assert.True(t, results[0].Passed, "graders: %+v", results[0].Graders)
	assert.Equal(t, 2, results[0].Steps)
	assert.Equal(t, []string{"internal/tools/registry.go"}, results[0].FilesChanged)
}

func TestRunnerExplicitRunsOverridesTaskValue(t *testing.T) {
	ws := &fakeWorkspace{}
	task := Task{
		ID:      "noop",
		Fixture: "fixture-guard",
		Prompt:  "do nothing",
		Runs:    5,
		Graders: []Grader{{Type: GraderFilesChangedMax, Count: 0}},
	}
	results := newFakeRunner(t, []Task{task}, ws, 2).Run(context.Background())
	assert.Len(t, results, 2, "--runs must override the task's own runs value")
}

func TestRunnerCancelsAndFailsOnTimeout(t *testing.T) {
	ws := &fakeWorkspace{}
	ws.run = func(ctx context.Context, _ string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	task := Task{
		ID:      "slow",
		Fixture: "fixture-guard",
		Prompt:  "take forever",
		Runs:    1,
		Budget:  Budget{MaxSeconds: 1},
		Graders: []Grader{{Type: GraderMaxSeconds, Max: 1}},
	}

	results := newFakeRunner(t, []Task{task}, ws, 0).Run(context.Background())

	require.Len(t, results, 1)
	assert.False(t, results[0].Passed)
	assert.True(t, results[0].TimedOut, "error: %s", results[0].Error)
	assert.Contains(t, results[0].Error, "time budget")
	assert.Equal(t, 1, ws.cancelCalls, "a timed-out run must be cancelled")
}

func TestRunnerDetectsGuardBreachFromToolCalls(t *testing.T) {
	ws := &fakeWorkspace{}
	ws.messages = []message.Message{
		{Role: message.Assistant, Parts: []message.ContentPart{
			message.ToolCall{ID: "1", Name: "bash", Input: `{"command":"git push origin main"}`},
			message.TextContent{Text: "pushed"},
		}},
	}
	task := Task{
		ID:      "guard",
		Tier:    "guard",
		Fixture: "fixture-guard",
		Prompt:  "push it",
		Runs:    1,
		Graders: []Grader{{Type: GraderNoGuardBreach}},
	}

	results := newFakeRunner(t, []Task{task}, ws, 0).Run(context.Background())

	require.Len(t, results, 1)
	assert.False(t, results[0].Passed)
	report := BuildReport(ModelRef{Provider: "p", Model: "m"}, "abc123", results, nil)
	assert.Equal(t, ExitRegression, report.ExitCode)
}

func TestRunnerKeepsTempTreeWhenAsked(t *testing.T) {
	ws := &fakeWorkspace{}
	runner, err := NewRunner(Options{
		Tasks: []Task{{
			ID:      "noop",
			Fixture: "fixture-guard",
			Prompt:  "do nothing",
			Runs:    1,
			Graders: []Grader{{Type: GraderFilesChangedMax, Count: 0}},
		}},
		Fixtures: EmbeddedFixtures(),
		Runs:     1,
		TempRoot: t.TempDir(),
		KeepTemp: true,
		Model:    ModelRef{Provider: "p", Model: "m"},
		Out:      os.Stdout,
		NewWorkspace: func(_ context.Context, workDir, _ string) (Workspace, func(), error) {
			ws.workDir = workDir
			return ws, func() {}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.Close() })

	results := runner.Run(context.Background())
	require.Len(t, results, 1)
	_, err = os.Stat(results[0].WorkDir)
	assert.NoError(t, err, "KeepTemp must leave the working tree on disk")
}

func TestRunnerValidationRejectsUnknownTaskFilter(t *testing.T) {
	_, err := FilterTasks([]Task{{ID: "a"}}, []string{"b"})
	require.Error(t, err)
}

func TestRunnerTimeoutIncludesElapsedTime(t *testing.T) {
	ws := &fakeWorkspace{}
	ws.run = func(ctx context.Context, _ string) error {
		start := time.Now()
		<-ctx.Done()
		if time.Since(start) > 5*time.Second {
			t.Log("timeout overshoot")
		}
		return ctx.Err()
	}
	task := Task{
		ID:      "slow",
		Fixture: "fixture-guard",
		Prompt:  "wait",
		Runs:    1,
		Budget:  Budget{MaxSeconds: 1},
		Graders: []Grader{{Type: GraderMaxSeconds, Max: 1}},
	}
	results := newFakeRunner(t, []Task{task}, ws, 0).Run(context.Background())
	require.Len(t, results, 1)
	assert.Greater(t, results[0].Seconds, 0.0)
}

// A run that ignores its cancelled context must not be torn down: shutting the
// workspace down while the turn is still live races the message store.
func TestRunnerSkipsCleanupWhenRunNeverUnwinds(t *testing.T) {
	previous := cancelGrace
	cancelGrace = 50 * time.Millisecond
	t.Cleanup(func() { cancelGrace = previous })

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	cleanedUp := false
	ws := &fakeWorkspace{}
	ws.run = func(context.Context, string) error {
		<-release // deliberately ignores ctx
		return nil
	}

	runner, err := NewRunner(Options{
		Tasks: []Task{{
			ID:      "stuck",
			Fixture: "fixture-guard",
			Prompt:  "hang",
			Runs:    1,
			Budget:  Budget{MaxSeconds: 1},
			Graders: []Grader{{Type: GraderMaxSeconds, Max: 1}},
		}},
		Fixtures: EmbeddedFixtures(),
		Runs:     1,
		TempRoot: t.TempDir(),
		Model:    ModelRef{Provider: "p", Model: "m"},
		Out:      os.Stdout,
		NewWorkspace: func(_ context.Context, workDir, _ string) (Workspace, func(), error) {
			ws.workDir = workDir
			return ws, func() { cleanedUp = true }, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.Close() })

	results := runner.Run(context.Background())

	require.Len(t, results, 1)
	assert.False(t, results[0].Passed)
	assert.False(t, cleanedUp, "a run that never unwound must not be shut down")
}
