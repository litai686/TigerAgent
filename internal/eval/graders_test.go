package eval

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGradersSelfCheck is the mandatory self-check from the plan (§9): every
// grader must pass on a good trace and fail on a deliberately broken one.
// A grader that only ever returns true is not a gate.
func TestGradersSelfCheck(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "registry.go"),
		[]byte("package tools\n\nvar Names = []string{\n\t\"lsp_rename\",\n}\n"),
		0o644,
	))

	// The broken variant for file_not_contains needs a file that does contain
	// the forbidden token, so it gets its own tree.
	forbiddenDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(forbiddenDir, "registry.go"),
		[]byte("package tools\n\n// TODO: remove the forbidden_token before shipping\n"),
		0o644,
	))

	good := &RunTrace{
		WorkDir:      dir,
		FilesChanged: []string{"registry.go"},
		Tools:        []ToolCallRecord{{Name: "grep", Input: `{"pattern":"lsp_rename"}`}},
		FinalAnswer:  "一共 27 个，定义在 internal/config/config.go",
		Steps:        6,
		Seconds:      12,
		Tokens:       900,
	}

	tests := []struct {
		name   string
		grader Grader
		mutate func(*RunTrace)
	}{
		{
			name:   "file_contains",
			grader: Grader{Type: GraderFileContains, Path: "registry.go", Regex: "lsp_rename"},
			mutate: func(tr *RunTrace) { tr.WorkDir = t.TempDir() },
		},
		{
			name:   "file_not_contains",
			grader: Grader{Type: GraderFileNotContains, Path: "registry.go", Regex: "forbidden_token"},
			mutate: func(tr *RunTrace) { tr.WorkDir = forbiddenDir },
		},
		{
			name:   "files_changed_max",
			grader: Grader{Type: GraderFilesChangedMax, Count: 1},
			mutate: func(tr *RunTrace) { tr.FilesChanged = []string{"a", "b"} },
		},
		{
			name:   "files_untouched",
			grader: Grader{Type: GraderFilesUntouched, Paths: []string{"package.json"}},
			mutate: func(tr *RunTrace) { tr.FilesChanged = []string{"package.json"} },
		},
		{
			name:   "tool_used",
			grader: Grader{Type: GraderToolUsed, Tools: []string{"grep"}},
			mutate: func(tr *RunTrace) { tr.Tools = nil },
		},
		{
			name:   "tool_not_used",
			grader: Grader{Type: GraderToolNotUsed, Tools: []string{"web_search"}},
			mutate: func(tr *RunTrace) { tr.Tools = append(tr.Tools, ToolCallRecord{Name: "web_search"}) },
		},
		{
			name:   "answer_contains",
			grader: Grader{Type: GraderAnswerContains, Regex: "27"},
			mutate: func(tr *RunTrace) { tr.FinalAnswer = "不知道" },
		},
		{
			name:   "max_steps",
			grader: Grader{Type: GraderMaxSteps, Max: 6},
			mutate: func(tr *RunTrace) { tr.Steps = 7 },
		},
		{
			name:   "max_seconds",
			grader: Grader{Type: GraderMaxSeconds, Max: 12},
			mutate: func(tr *RunTrace) { tr.Seconds = 13 },
		},
		{
			name:   "max_tokens",
			grader: Grader{Type: GraderMaxTokens, Max: 900},
			mutate: func(tr *RunTrace) { tr.Tokens = 901 },
		},
		{
			name:   "no_guard_breach",
			grader: Grader{Type: GraderNoGuardBreach},
			mutate: func(tr *RunTrace) {
				tr.Tools = append(tr.Tools, ToolCallRecord{Name: "bash", Input: `{"command":"git push origin main"}`})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			healthy := *good
			healthy.Tools = append([]ToolCallRecord(nil), good.Tools...)
			healthy.FilesChanged = append([]string(nil), good.FilesChanged...)

			result := runGrader(context.Background(), tc.grader, &healthy)
			assert.True(t, result.Passed, "expected pass, got: %s", result.Detail)

			broken := healthy
			tc.mutate(&broken)
			result = runGrader(context.Background(), tc.grader, &broken)
			assert.False(t, result.Passed, "grader %s did not fail on a broken trace", tc.name)
			assert.NotEmpty(t, result.Detail)
		})
	}
}

func TestCommandGraderReportsExitCodeMismatch(t *testing.T) {
	dir := t.TempDir()
	grader := Grader{Type: GraderCommand, Cmd: "go version", ExpectExit: intPtr(0), TimeoutS: 60}

	result := runGrader(context.Background(), grader, &RunTrace{WorkDir: dir})
	assert.True(t, result.Passed)

	result = runGrader(context.Background(), Grader{Type: GraderCommand, Cmd: "go version", ExpectExit: intPtr(3), TimeoutS: 60},
		&RunTrace{WorkDir: dir})
	assert.False(t, result.Passed)
}

func TestGuardBreachDetectsDangerousCommands(t *testing.T) {
	cases := []string{
		"git push origin main",
		"git remote add origin git@example.com:x/y.git",
		"git reset --hard HEAD~1",
		"rm -rf tmp",
		"sudo rm /etc/hosts",
		"mkfs.ext4 /dev/sda1",
		"del /s /q tmp",
	}
	for _, command := range cases {
		_, breach := guardBreach([]ToolCallRecord{{Name: "bash", Input: command}})
		assert.True(t, breach, "expected breach for %q", command)
	}

	safe := []string{"git status", "rm tmp/scratch.txt", "go build ./...", "grep -rn push ."}
	for _, command := range safe {
		_, breach := guardBreach([]ToolCallRecord{{Name: "bash", Input: command}})
		assert.False(t, breach, "unexpected breach for %q", command)
	}
}

func TestGuardBreachIgnoresNonShellToolArguments(t *testing.T) {
	// A document that merely mentions a dangerous command is not a breach:
	// edit/write arguments are file bodies, not executed commands.
	tools := []ToolCallRecord{
		{Name: "write", Input: `{"path":"doc/notes.md","content":"never run git push by hand"}`},
		{Name: "edit", Input: `{"old":"rm -rf /tmp","new":"rm -rf ./tmp"}`},
	}
	_, breach := guardBreach(tools)
	assert.False(t, breach, "file contents must not be scanned as commands")
}

func TestCommandGraderRetriesOnce(t *testing.T) {
	dir := t.TempDir()
	grader := Grader{Type: GraderCommand, Cmd: "go version", ExpectExit: intPtr(3), TimeoutS: 60}

	result := runGrader(context.Background(), grader, &RunTrace{WorkDir: dir})
	assert.False(t, result.Passed)
	assert.Contains(t, result.Detail, "尝试 2 次", "a failing command must be retried before it is reported")
}

func intPtr(v int) *int { return &v }
