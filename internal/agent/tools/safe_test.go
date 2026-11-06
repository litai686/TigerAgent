package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestContainsCommandChaining(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected bool
	}{
		{"plain ls", "ls -la", false},
		{"plain echo", "echo hello world", false},
		{"plain pwd", "pwd", false},
		{"plain git status", "git status", false},
		{"ls with redirect", "ls > /tmp/out", false},
		{"ls with pipe", "ls | grep foo", true},
		{"ls with double ampersand", "ls && echo done", true},
		{"ls with semicolon", "ls; echo done", true},
		{"ls with pipe pipe", "ls || echo fail", true},
		{"ls with backticks", "ls `echo foo`", true},
		{"ls with subshell", "ls $(echo foo)", true},
		{"ls with background ampersand", "ls & echo done", true},
		{"rm -rf with && ls (rm first)", "rm -rf / && ls", true},
		{"redirect with ampersand gt", "ls &> /dev/null", true},
		{"redirect with gt ampersand", "ls >& /dev/null", true},
		{"process substitution", "diff <(ls a) <(ls b)", true},
		{"simple kill", "kill 1234", false},
		{"kill with pipe", "kill 1234 | echo foo", true},
		{"git log", "git log --oneline", false},
		{"git log with pipe", "git log | head", true},
		{"empty string", "", false},
		{"dollar sign in argument", "echo $HOME", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := containsCommandChaining(tt.input)
			assert.Equal(t, tt.expected, got, "containsCommandChaining(%q)", tt.input)
		})
	}
}

func TestIsSafeReadOnlyCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  bool
	}{
		// Plain read-only commands.
		{"ls", "ls -la", true},
		{"pwd", "pwd", true},
		{"git status", "git status --short", true},
		{"git log", "git log --oneline -5", true},
		{"git diff", "git diff HEAD", true},

		// Chaining, substitution, and redirection are never auto-approved.
		{"pipe", "ls | grep x", false},
		{"semicolon", "ls; rm x", false},
		{"background", "ls & echo done", false},
		{"subshell", "ls $(rm x)", false},
		{"redirect", "ls > out.txt", false},
		{"append redirect", "echo hi >> out.txt", false},
		{"stderr merge", "ls 2>&1", true},
		{"stderr merge then redirect", "ls 2>&1 > out", false},
		{"process substitution", "diff <(rm x) <(ls)", false},
		{"newline separates commands", "ls\nrm -rf /tmp/x", false},
		{"carriage return separates commands", "ls\rrm -rf /tmp/x", false},
		{"unknown command", "rm -rf /tmp/x", false},
		{"empty", "", false},

		// git subcommands are validated individually.
		{"git branch list", "git branch", true},
		{"git branch all", "git branch -a", true},
		{"git branch show-current", "git branch --show-current", true},
		{"git branch merged", "git branch --merged main", true},
		{"git branch delete", "git branch -d old", false},
		{"git branch force-delete", "git branch -D old", false},
		{"git branch rename", "git branch -m old new", false},
		{"git branch create", "git branch feature", false},
		{"git tag list", "git tag", true},
		{"git tag pattern", "git tag -l v1.*", true},
		{"git tag annotations", "git tag -n5", true},
		{"git tag create", "git tag v1.0", false},
		{"git tag delete", "git tag -d v1.0", false},
		{"git remote list", "git remote -v", true},
		{"git remote show", "git remote show origin", true},
		{"git remote get-url", "git remote get-url origin", true},
		{"git remote add", "git remote add origin git@example.com:x/y.git", false},
		{"git remote remove", "git remote remove origin", false},
		{"git config get", "git config --get user.name", true},
		{"git config list", "git config --list", true},
		{"git config write", "git config user.name Ada", false},
		{"git config unset", "git config --unset user.name", false},
		{"git unknown subcommand", "git push", false},

		// Wrappers are unwrapped before the inner command is judged.
		{"timeout inner safe", "timeout 5 ls", true},
		{"timeout inner unsafe", "timeout 5 rm -rf /tmp/x", false},
		{"timeout option", "timeout --preserve-status 10 ls", true},
		{"timeout signal option", "timeout -s KILL 5 ls", true},
		{"timeout missing inner", "timeout 5", false},
		{"nice inner safe", "nice -n 10 ls", true},
		{"nice attached flag", "nice -10 ls", true},
		{"nice inner unsafe", "nice rm -rf /tmp/x", false},
		{"nohup inner safe", "nohup ls", true},
		{"nohup inner unsafe", "nohup rm -rf /tmp/x", false},
		{"time inner safe", "time ls", true},
		{"time inner unsafe", "time rm -rf /tmp/x", false},
		{"env bare", "env", true},
		{"env inner safe", "env ls", true},
		{"env option only", "env -i", true},
		{"env assignment", "env FOO=bar ls", false},
		{"env assignment with preload", "env LD_PRELOAD=/tmp/x.so ls", false},
		{"env split string", "env -S 'rm -rf /tmp/x'", false},
		{"env inner unsafe", "env rm -rf /tmp/x", false},
		{"nested wrappers", "timeout 5 nice env ls", true},
		{"nested wrappers unsafe", "timeout 5 nice rm -rf /tmp/x", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isSafeReadOnlyCommand(tt.input)
			assert.Equal(t, tt.want, got, "isSafeReadOnlyCommand(%q)", tt.input)
		})
	}
}

func TestIsSafeGitCommandRejectsWriterAndExecFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"diff plain", []string{"diff"}, true},
		{"grep plain", []string{"grep", "-n", "foo"}, true},
		{"diff output attached", []string{"diff", "--output=/tmp/x.patch"}, false},
		{"diff output separate", []string{"diff", "--output", "/tmp/x.patch"}, false},
		{"log output", []string{"log", "--output=notes.txt"}, false},
		{"show ext-diff", []string{"show", "--ext-diff", "HEAD"}, false},
		{"grep open-files-in-pager", []string{"grep", "--open-files-in-pager=touch /tmp/pwned", "x"}, false},
		{"grep -O attached", []string{"grep", "-Ocat", "x"}, false},
		{"grep -O separate", []string{"grep", "-O", "cat", "x"}, false},
		{"rev-parse exec-path", []string{"rev-parse", "--exec-path"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, isSafeGitCommand(tt.args), "isSafeGitCommand(%v)", tt.args)
		})
	}
}

func TestSafeCommandsExcludeProcessTermination(t *testing.T) {
	t.Parallel()

	// kill/killall do have process side effects, so they must reach the
	// permission prompt instead of being auto-approved.
	assert.False(t, isSafeReadOnlyCommand("kill 1234"))
	assert.False(t, isSafeReadOnlyCommand("killall node"))
}
