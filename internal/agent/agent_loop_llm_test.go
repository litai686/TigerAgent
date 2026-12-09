package agent

import (
	"testing"

	"github.com/stretchr/testify/assert"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

func TestIsLikelyCodingTask(t *testing.T) {
	t.Parallel()

	codingPrompts := []string{
		"edit main.go",
		"fix the bug in the login flow",
		"update the README.md",
		"refactor the auth module",
		"implement user authentication",
		"add a new endpoint to the API",
		"remove the deprecated function",
		"delete the temp file",
		"migrate the database schema",
		"deploy to production",
		"configure the CI pipeline",
		"install the dependency",
		"setup the project",
		"build the binary",
		"test the new feature",
		"debug the failing test",
		"create a new handler",
		"write a unit test",
		"run the server",
		"change the timeout in config.json",
		"F:\\project\\main.go looks wrong",
		"check /tmp/foo/bar",
	}

	for _, p := range codingPrompts {
		assert.True(t, isLikelyCodingTask(p), "expected coding prompt: %q", p)
	}

	nonCodingPrompts := []string{
		"what's the weather?",
		"explain this concept to me",
		"who wrote the book 1984?",
		"how tall is the Eiffel tower?",
		"translate hello to French",
		"tell me a joke",
		"天气怎么样",
		"今天几号",
		"what is 2+2?",
		"why is the sky blue?",
		"summarize the news",
		"compare Python and Go",
		"what is a monad?",
	}

	for _, p := range nonCodingPrompts {
		assert.False(t, isLikelyCodingTask(p), "expected non-coding prompt: %q", p)
	}
}

func TestToolResultErrorKind(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		resp  fantasy.ToolResponse
		durMs int64
		want  string
	}{
		{"instant success is not classified", fantasy.NewTextResponse("ok"), 0, ""},
		{"slow success is not classified", fantasy.NewTextResponse("ok"), 25, ""},
		{"instant error is validation", fantasy.NewTextErrorResponse("invalid parameters: context"), 0, "validation"},
		{"stale read rejection", fantasy.NewTextErrorResponse("stale_read: file changed on disk"), 3, "stale_read"},
		{"must read rejection", fantasy.NewTextErrorResponse("must_read: file not read this session"), 3, "must_read"},
		{"plain execution error is unclassified", fantasy.NewTextErrorResponse("tool execution error: boom"), 7, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, toolResultErrorKind(tc.resp, tc.durMs))
		})
	}
}
