package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// makeStep creates a ResponseContent with the given tool calls and results.
func makeStep(calls []fantasy.ToolCallContent, results []fantasy.ToolResultContent) fantasy.ResponseContent {
	var content fantasy.ResponseContent
	for _, c := range calls {
		content = append(content, c)
	}
	for _, r := range results {
		content = append(content, r)
	}
	return content
}

// makeToolStep creates a step with a single tool call and matching text result.
func makeToolStep(name, input, output string) fantasy.ResponseContent {
	callID := fmt.Sprintf("call_%s_%s", name, input)
	return makeStep(
		[]fantasy.ToolCallContent{
			{ToolCallID: callID, ToolName: name, Input: input},
		},
		[]fantasy.ToolResultContent{
			{ToolCallID: callID, ToolName: name, Result: fantasy.ToolResultOutputContentText{Text: output}},
		},
	)
}

// makeEmptyStep creates a step with no tool calls (e.g. a text-only response).
func makeEmptyStep() fantasy.ResponseContent {
	return fantasy.ResponseContent{
		fantasy.TextContent{Text: "thinking..."},
	}
}

func TestAssistantOutputSignature(t *testing.T) {
	long := strings.Repeat("the quick brown fox jumps over the lazy dog ", 8)

	t.Run("whitespace is normalized", func(t *testing.T) {
		a := assistantOutputSignature("line one\nline two   with\tspaces", long)
		b := assistantOutputSignature("line one line two with spaces", long)
		if a == "" || a != b {
			t.Fatalf("expected identical normalized signatures, got %q vs %q", a, b)
		}
	})

	t.Run("different output differs", func(t *testing.T) {
		a := assistantOutputSignature("thinking about A", long)
		b := assistantOutputSignature("thinking about B", long)
		if a == b {
			t.Fatal("expected different signatures for different reasoning")
		}
	})

	t.Run("trivial output is ignored", func(t *testing.T) {
		if sig := assistantOutputSignature("", "OK"); sig != "" {
			t.Fatalf("expected empty signature for trivial output, got %q", sig)
		}
		if sig := assistantOutputSignature("", ""); sig != "" {
			t.Fatalf("expected empty signature for empty output, got %q", sig)
		}
	})
}

func TestToolInputSignatureIgnoresResults(t *testing.T) {
	a := makeToolStep(tools.ViewToolName, `{"file_path":"a.go"}`, "first result")
	b := makeToolStep(tools.ViewToolName, `{"file_path":"a.go"}`, "a different result")
	if toolInputSignature(a) == "" {
		t.Fatal("expected a signature for a tool step")
	}
	if toolInputSignature(a) != toolInputSignature(b) {
		t.Fatal("volatile tool output must not change the input signature")
	}

	c := makeToolStep(tools.ViewToolName, `{"file_path":"b.go"}`, "first result")
	if toolInputSignature(a) == toolInputSignature(c) {
		t.Fatal("different tool inputs must produce different signatures")
	}

	if sig := toolInputSignature(makeEmptyStep()); sig != "" {
		t.Fatalf("expected empty signature for a step without tool calls, got %q", sig)
	}
}

func TestSignatureWindow(t *testing.T) {
	var window []string
	for range loopGuardWindowSize {
		window = pushSignatureWindow(window, "same", loopGuardWindowSize)
	}
	if got := trailingSignatureRun(window, "same"); got != loopGuardWindowSize {
		t.Fatalf("trailing run = %d, want %d", got, loopGuardWindowSize)
	}
	window = pushSignatureWindow(window, "other", loopGuardWindowSize)
	if len(window) != loopGuardWindowSize {
		t.Fatalf("window length = %d, want %d", len(window), loopGuardWindowSize)
	}
	if got := trailingSignatureRun(window, "same"); got != 0 {
		t.Fatalf("after a different signature the trailing run = %d, want 0", got)
	}
	// A repeat that is not consecutive must not continue the old run.
	window = pushSignatureWindow(window, "same", loopGuardWindowSize)
	if got := trailingSignatureRun(window, "same"); got != 1 {
		t.Fatalf("non-consecutive repeat produced run = %d, want 1", got)
	}
}

func TestSessionLoopGuardPersistsAcrossTurns(t *testing.T) {
	sa := &sessionAgent{}

	// Three consecutive identical assistant outputs reach the repeat limit.
	if n := sa.recordAssistantSignature("s1", "sig-a"); n != 1 {
		t.Fatalf("first repeat = %d, want 1", n)
	}
	if n := sa.recordAssistantSignature("s1", "sig-a"); n != 2 {
		t.Fatalf("second repeat = %d, want 2", n)
	}
	if n := sa.recordAssistantSignature("s1", "sig-b"); n != 1 {
		t.Fatalf("different sig = %d, want 1", n)
	}
	// A non-consecutive repeat restarts the run instead of accumulating.
	if n := sa.recordAssistantSignature("s1", "sig-a"); n != 1 {
		t.Fatalf("non-consecutive repeat = %d, want 1", n)
	}
	if n := sa.recordAssistantSignature("s1", "sig-a"); n != 2 {
		t.Fatalf("second consecutive repeat = %d, want 2", n)
	}
	if n := sa.recordAssistantSignature("s1", "sig-a"); n != 3 {
		t.Fatalf("third consecutive repeat = %d, want 3", n)
	}
	if n := sa.recordAssistantSignature("s1", ""); n != 0 {
		t.Fatalf("empty signature = %d, want 0", n)
	}

	// A fresh turn clears the run-scoped write flag but must keep the
	// repetition window: this is what catches a loop that re-enters on the
	// next user message.
	if !sa.recordGuardWrite("s1", true) {
		t.Fatal("expected the run to be marked as mutated")
	}
	sa.resetRunLoopGuard("s1")
	if sa.recordGuardWrite("s1", false) {
		t.Fatal("fresh turn must start with mutatedRun=false")
	}
	if n := sa.recordAssistantSignature("s1", "sig-a"); n != 4 {
		t.Fatalf("repeat after turn boundary = %d, want 4", n)
	}

	// Sessions are isolated from each other.
	if n := sa.recordAssistantSignature("s2", "sig-a"); n != 1 {
		t.Fatalf("other session repeat = %d, want 1", n)
	}
}

func TestSessionLoopGuardToolInputs(t *testing.T) {
	sa := &sessionAgent{}
	for i, want := range []int{1, 2, 3} {
		if n := sa.recordToolInputSignature("s", "tool-sig"); n != want {
			t.Fatalf("step %d repeat = %d, want %d", i+1, n, want)
		}
	}
}

func TestIsWriteToolName(t *testing.T) {
	for _, name := range []string{
		tools.EditToolName, tools.MultiEditToolName, tools.WriteToolName,
	} {
		if !isWriteToolName(name) {
			t.Errorf("isWriteToolName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		tools.BashToolName, tools.ViewToolName, tools.GrepToolName,
		tools.TodosToolName, tools.JobOutputToolName,
	} {
		if isWriteToolName(name) {
			t.Errorf("isWriteToolName(%q) = true, want false", name)
		}
	}
}

func TestNoWriteProgressNudge(t *testing.T) {
	msgs := noWriteProgressNudge(defaultNoWriteNudgeAfter)
	if len(msgs) != 1 {
		t.Fatalf("nudge count = %d, want 1", len(msgs))
	}
	if !strings.Contains(msgs[0].RawText, fmt.Sprintf("%d", defaultNoWriteNudgeAfter)) {
		t.Fatalf("nudge must mention the streak length, got %q", msgs[0].RawText)
	}
}

func TestIsPendingJobPoll(t *testing.T) {
	pending := makeToolStep(tools.JobOutputToolName,
		`{"shell_id":"sh_1","wait":true}`,
		jobPollRunningPrefix+"\n\n(job still running after 2m0s)")
	if ok, sig := isPendingJobPoll(pending); !ok {
		t.Fatal("a job_output poll of a still-running shell must be exempt")
	} else if sig != "" {
		t.Fatal("a pure job_output poll must not carry a companion signature")
	}

	completed := makeToolStep(tools.JobOutputToolName,
		`{"shell_id":"sh_1"}`, "Status: completed\n\nok")
	if ok, _ := isPendingJobPoll(completed); ok {
		t.Fatal("a finished job must not be exempt: re-reading it is spinning")
	}

	completedWithTail := makeStep(
		[]fantasy.ToolCallContent{
			{ToolCallID: "poll", ToolName: tools.JobOutputToolName, Input: `{"shell_id":"sh_1"}`},
			{ToolCallID: "tail", ToolName: tools.BashToolName, Input: `{"command":"tail -5 build.log"}`},
		},
		[]fantasy.ToolResultContent{
			{ToolCallID: "poll", ToolName: tools.JobOutputToolName, Result: fantasy.ToolResultOutputContentText{Text: "Status: completed\n\nok"}},
			{ToolCallID: "tail", ToolName: tools.BashToolName, Result: fantasy.ToolResultOutputContentText{Text: "log line"}},
		},
	)
	if ok, _ := isPendingJobPoll(completedWithTail); ok {
		t.Fatal("a finished job with a status check must not be exempt")
	}

	mixedBash := makeStep(
		[]fantasy.ToolCallContent{
			{ToolCallID: "poll", ToolName: tools.JobOutputToolName, Input: `{"shell_id":"sh_1","wait":false}`},
			{ToolCallID: "tail", ToolName: tools.BashToolName, Input: `{"command":"tail -5 build.log"}`},
		},
		[]fantasy.ToolResultContent{
			{ToolCallID: "poll", ToolName: tools.JobOutputToolName, Result: fantasy.ToolResultOutputContentText{Text: jobPollRunningPrefix + "\n\nno output"}},
			{ToolCallID: "tail", ToolName: tools.BashToolName, Result: fantasy.ToolResultOutputContentText{Text: "log line"}},
		},
	)
	if ok, sig := isPendingJobPoll(mixedBash); !ok {
		t.Fatal("job_output plus a bash status check of a running job must be exempt")
	} else if sig == "" {
		t.Fatal("a mixed poll must return the companion signature")
	}

	mixed := makeStep(
		[]fantasy.ToolCallContent{
			{ToolCallID: "poll", ToolName: tools.JobOutputToolName, Input: `{"shell_id":"sh_1"}`},
			{ToolCallID: "view", ToolName: tools.ViewToolName, Input: `{"file_path":"a.go"}`},
		},
		[]fantasy.ToolResultContent{
			{ToolCallID: "poll", ToolName: tools.JobOutputToolName, Result: fantasy.ToolResultOutputContentText{Text: jobPollRunningPrefix + "\n\n"}},
			{ToolCallID: "view", ToolName: tools.ViewToolName, Result: fantasy.ToolResultOutputContentText{Text: "content"}},
		},
	)
	if ok, _ := isPendingJobPoll(mixed); ok {
		t.Fatal("a mixed step must not be exempt: the other call may be the stuck one")
	}

	if ok, _ := isPendingJobPoll(makeEmptyStep()); ok {
		t.Fatal("a step without tool calls must not be a pending poll")
	}
}

func TestBashPollSignatureInputIgnoresDescription(t *testing.T) {
	a := `{"command":"tail -5 build.log","description":"check build status"}`
	b := `{"command":"tail -5 build.log","description":"check latest build status"}`
	if bashPollSignatureInput(a) != bashPollSignatureInput(b) {
		t.Fatal("a changing description must not change the poll companion signature")
	}
	if got := bashPollSignatureInput(a); got != "tail -5 build.log" {
		t.Fatalf("signature input = %q, want the command only", got)
	}
}

func TestResolveJobWaitTimeBudget(t *testing.T) {
	if got := resolveJobWaitTimeBudget(0); got != defaultJobWaitTimeBudget {
		t.Fatalf("default budget = %v, want %v", got, defaultJobWaitTimeBudget)
	}
	if got := resolveJobWaitTimeBudget(2 * time.Minute); got != 2*time.Minute {
		t.Fatalf("configured budget = %v, want 2m", got)
	}
	if got := resolveJobWaitTimeBudget(-time.Second); got != 0 {
		t.Fatalf("negative budget = %v, want 0 (unlimited)", got)
	}
}

func TestJobPollUsesWait(t *testing.T) {
	blocking := makeToolStep(tools.JobOutputToolName, `{"shell_id":"sh_1","wait":true}`, jobPollRunningPrefix+"\n\n")
	if !jobPollUsesWait(blocking) {
		t.Fatal("wait=true must be treated as blocking")
	}
	quick := makeToolStep(tools.JobOutputToolName, `{"shell_id":"sh_1","wait":false}`, jobPollRunningPrefix+"\n\n")
	if jobPollUsesWait(quick) {
		t.Fatal("wait=false must not be treated as blocking")
	}
	if jobPollUsesWait(makeStep(nil, nil)) {
		t.Fatal("a step without job_output must not be blocking")
	}
}

func TestJobPollWaitNudgeMentionsBlockingWait(t *testing.T) {
	msgs := jobPollWaitNudge()
	if len(msgs) != 1 {
		t.Fatalf("nudge count = %d, want 1", len(msgs))
	}
	if !strings.Contains(msgs[0].RawText, "wait=true") {
		t.Fatalf("nudge must tell the model to use wait=true, got %q", msgs[0].RawText)
	}
}
