package agent

import (
	"fmt"
	"testing"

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

// makeErrorStep creates a step with a single tool call that errored.
func makeErrorStep(name, input, errMsg string) fantasy.ResponseContent {
	callID := fmt.Sprintf("call_%s_%s", name, input)
	return makeStep(
		[]fantasy.ToolCallContent{
			{ToolCallID: callID, ToolName: name, Input: input},
		},
		[]fantasy.ToolResultContent{
			{ToolCallID: callID, ToolName: name, Result: fantasy.ToolResultOutputContentError{Error: fmt.Errorf("%s", errMsg)}},
		},
	)
}

// makeEmptyStep creates a step with no tool calls (e.g. a text-only response).
func makeEmptyStep() fantasy.ResponseContent {
	return fantasy.ResponseContent{
		fantasy.TextContent{Text: "thinking..."},
	}
}

func TestHasRepeatedToolCalls(t *testing.T) {
	t.Run("no steps", func(t *testing.T) {
		result := hasRepeatedToolCalls(nil, 10, 5)
		if result {
			t.Error("expected false for empty steps")
		}
	})

	t.Run("fewer steps than window", func(t *testing.T) {
		contents := make([]fantasy.ResponseContent, 5)
		for i := range contents {
			contents[i] = makeToolStep("read", `{"file":"a.go"}`, "content")
		}
		result := hasRepeatedToolCalls(contents, 10, 5)
		if result {
			t.Error("expected false when fewer steps than window size")
		}
	})

	t.Run("all different signatures", func(t *testing.T) {
		contents := make([]fantasy.ResponseContent, 10)
		for i := range contents {
			contents[i] = makeToolStep("tool", fmt.Sprintf(`{"i":%d}`, i), fmt.Sprintf("result-%d", i))
		}
		result := hasRepeatedToolCalls(contents, 10, 5)
		if result {
			t.Error("expected false when all signatures are different")
		}
	})

	t.Run("exact repeat at threshold not detected", func(t *testing.T) {
		// maxRepeats=5 means > 5 is needed, so exactly 5 should return false
		contents := make([]fantasy.ResponseContent, 10)
		for i := range 5 {
			contents[i] = makeToolStep("read", `{"file":"a.go"}`, "content")
		}
		for i := 5; i < 10; i++ {
			contents[i] = makeToolStep("tool", fmt.Sprintf(`{"i":%d}`, i), fmt.Sprintf("result-%d", i))
		}
		result := hasRepeatedToolCalls(contents, 10, 5)
		if result {
			t.Error("expected false when count equals maxRepeats (threshold is >)")
		}
	})

	t.Run("loop detected", func(t *testing.T) {
		// 6 identical steps in a window of 10 with maxRepeats=5 → detected
		contents := make([]fantasy.ResponseContent, 10)
		for i := range 6 {
			contents[i] = makeToolStep("read", `{"file":"a.go"}`, "content")
		}
		for i := 6; i < 10; i++ {
			contents[i] = makeToolStep("tool", fmt.Sprintf(`{"i":%d}`, i), fmt.Sprintf("result-%d", i))
		}
		result := hasRepeatedToolCalls(contents, 10, 5)
		if !result {
			t.Error("expected true when same signature appears more than maxRepeats times")
		}
	})

	t.Run("steps without tool calls are skipped", func(t *testing.T) {
		// Mix of tool steps and empty steps — empty ones should not affect counts
		contents := make([]fantasy.ResponseContent, 10)
		for i := range 4 {
			contents[i] = makeToolStep("read", `{"file":"a.go"}`, "content")
		}
		for i := 4; i < 8; i++ {
			contents[i] = makeEmptyStep()
		}
		for i := 8; i < 10; i++ {
			contents[i] = makeToolStep("write", `{"file":"b.go"}`, "ok")
		}
		result := hasRepeatedToolCalls(contents, 10, 5)
		if result {
			t.Error("expected false: only 4 repeated tool calls, empty steps should be skipped")
		}
	})

	t.Run("multiple different patterns alternating", func(t *testing.T) {
		// Two patterns alternating: each appears 5 times — not above threshold
		contents := make([]fantasy.ResponseContent, 10)
		for i := range contents {
			if i%2 == 0 {
				contents[i] = makeToolStep("read", `{"file":"a.go"}`, "content-a")
			} else {
				contents[i] = makeToolStep("write", `{"file":"b.go"}`, "content-b")
			}
		}
		result := hasRepeatedToolCalls(contents, 10, 5)
		if result {
			t.Error("expected false: two patterns each appearing 5 times (not > 5)")
		}
	})

	t.Run("identical input and error results count as a loop", func(t *testing.T) {
		// The todos-style spin: the model calls the same tool with the
		// SAME (often empty) input and gets the same error back, so the
		// signatures are identical. This MUST be detected.
		contents := make([]fantasy.ResponseContent, 10)
		for i := range 6 {
			contents[i] = makeErrorStep("todos", `{"list":""}`, "context deadline exceeded")
		}
		for i := 6; i < 10; i++ {
			contents[i] = makeToolStep("tool", fmt.Sprintf(`{"i":%d}`, i), fmt.Sprintf("result-%d", i))
		}
		result := hasRepeatedToolCalls(contents, 10, 5)
		if !result {
			t.Error("expected true when identical input+error results repeat")
		}
	})

	t.Run("different inputs with same error are NOT a loop", func(t *testing.T) {
		// web_search timing out returns the same error string but the model
		// varies the query each time. These are different signatures, so the
		// signature detector must NOT flag them — that case is caught instead
		// by the consecutive-failure breaker (maxFailure), not here.
		contents := make([]fantasy.ResponseContent, 10)
		for i := range 6 {
			contents[i] = makeErrorStep("web_search", fmt.Sprintf(`{"q":"query-%d"}`, i), "context deadline exceeded")
		}
		for i := 6; i < 10; i++ {
			contents[i] = makeToolStep("tool", fmt.Sprintf(`{"i":%d}`, i), fmt.Sprintf("result-%d", i))
		}
		result := hasRepeatedToolCalls(contents, 10, 5)
		if result {
			t.Error("expected false: different inputs are different signatures (left to the failure breaker)")
		}
	})

	t.Run("pending background job polling is waiting, not a loop", func(t *testing.T) {
		// A job_output poll of a still-running shell returns identical text
		// every time; that is normal waiting and must not end the turn.
		contents := make([]fantasy.ResponseContent, 10)
		for i := range 8 {
			contents[i] = makeToolStep(tools.JobOutputToolName,
				`{"shell_id":"sh_1","wait":true}`,
				jobPollRunningPrefix+"\n\n(job still running after 2m0s; call job_output with wait=true again to keep waiting, or wait=false to check progress without blocking)")
		}
		for i := 8; i < 10; i++ {
			contents[i] = makeEmptyStep()
		}
		if hasRepeatedToolCalls(contents, 10, 5) {
			t.Error("expected false: polling a still-running background job is waiting, not a stuck loop")
		}
	})

	t.Run("waiting exemption is bounded", func(t *testing.T) {
		// A job that never finishes (dev server) must not hold the turn open
		// forever: past jobPollWaitMaxSteps waiting polls the repeats count again.
		contents := make([]fantasy.ResponseContent, jobPollWaitMaxSteps+6)
		for i := range contents {
			contents[i] = makeToolStep(tools.JobOutputToolName,
				`{"shell_id":"sh_1","wait":true}`,
				jobPollRunningPrefix+"\n\n(job still running after 2m0s)")
		}
		if !hasRepeatedToolCalls(contents, 10, 5) {
			t.Error("expected true: waiting polls beyond the cap must be counted again")
		}
	})

	t.Run("repeated reads of a finished job are still a loop", func(t *testing.T) {
		// Once the job completed, re-reading it over and over IS spinning.
		contents := make([]fantasy.ResponseContent, 10)
		for i := range 6 {
			contents[i] = makeToolStep(tools.JobOutputToolName, `{"shell_id":"sh_1"}`, "Status: completed\n\nok")
		}
		for i := 6; i < 10; i++ {
			contents[i] = makeToolStep("tool", fmt.Sprintf(`{"i":%d}`, i), fmt.Sprintf("result-%d", i))
		}
		if !hasRepeatedToolCalls(contents, 10, 5) {
			t.Error("expected true: re-reading an already finished job is a stuck loop")
		}
	})

	t.Run("job poll mixed with a stuck call is still a loop", func(t *testing.T) {
		// The exemption only covers steps that are purely job_output: the other
		// call in a mixed step may be the stuck one, so it must stay countable.
		contents := make([]fantasy.ResponseContent, 10)
		for i := range 6 {
			contents[i] = makeStep(
				[]fantasy.ToolCallContent{
					{ToolCallID: "poll", ToolName: tools.JobOutputToolName, Input: `{"shell_id":"sh_1"}`},
					{ToolCallID: "todos", ToolName: "todos", Input: `{"list":""}`},
				},
				[]fantasy.ToolResultContent{
					{ToolCallID: "poll", ToolName: tools.JobOutputToolName, Result: fantasy.ToolResultOutputContentText{Text: jobPollRunningPrefix + "\n\n"}},
					{ToolCallID: "todos", ToolName: "todos", Result: fantasy.ToolResultOutputContentError{Error: fmt.Errorf("bad list")}},
				},
			)
		}
		for i := 6; i < 10; i++ {
			contents[i] = makeEmptyStep()
		}
		if !hasRepeatedToolCalls(contents, 10, 5) {
			t.Error("expected true: a mixed step must still be counted")
		}
	})
}

func TestGetToolInteractionSignature(t *testing.T) {
	t.Run("empty content returns empty string", func(t *testing.T) {
		sig := getToolInteractionSignature(fantasy.ResponseContent{})
		if sig != "" {
			t.Errorf("expected empty string, got %q", sig)
		}
	})

	t.Run("text only content returns empty string", func(t *testing.T) {
		content := fantasy.ResponseContent{
			fantasy.TextContent{Text: "hello"},
		}
		sig := getToolInteractionSignature(content)
		if sig != "" {
			t.Errorf("expected empty string, got %q", sig)
		}
	})

	t.Run("tool call with result produces signature", func(t *testing.T) {
		content := fantasy.ResponseContent{
			fantasy.ToolCallContent{ToolCallID: "1", ToolName: "read", Input: `{"file":"a.go"}`},
			fantasy.ToolResultContent{ToolCallID: "1", ToolName: "read", Result: fantasy.ToolResultOutputContentText{Text: "content"}},
		}
		sig := getToolInteractionSignature(content)
		if sig == "" {
			t.Error("expected non-empty signature")
		}
	})

	t.Run("same interactions produce same signature", func(t *testing.T) {
		content1 := fantasy.ResponseContent{
			fantasy.ToolCallContent{ToolCallID: "1", ToolName: "read", Input: `{"file":"a.go"}`},
			fantasy.ToolResultContent{ToolCallID: "1", ToolName: "read", Result: fantasy.ToolResultOutputContentText{Text: "content"}},
		}
		content2 := fantasy.ResponseContent{
			fantasy.ToolCallContent{ToolCallID: "2", ToolName: "read", Input: `{"file":"a.go"}`},
			fantasy.ToolResultContent{ToolCallID: "2", ToolName: "read", Result: fantasy.ToolResultOutputContentText{Text: "content"}},
		}
		sig1 := getToolInteractionSignature(content1)
		sig2 := getToolInteractionSignature(content2)
		if sig1 != sig2 {
			t.Errorf("expected same signature for same interactions, got %q and %q", sig1, sig2)
		}
	})

	t.Run("different inputs produce different signatures", func(t *testing.T) {
		content1 := fantasy.ResponseContent{
			fantasy.ToolCallContent{ToolCallID: "1", ToolName: "read", Input: `{"file":"a.go"}`},
			fantasy.ToolResultContent{ToolCallID: "1", ToolName: "read", Result: fantasy.ToolResultOutputContentText{Text: "content"}},
		}
		content2 := fantasy.ResponseContent{
			fantasy.ToolCallContent{ToolCallID: "1", ToolName: "read", Input: `{"file":"b.go"}`},
			fantasy.ToolResultContent{ToolCallID: "1", ToolName: "read", Result: fantasy.ToolResultOutputContentText{Text: "content"}},
		}
		sig1 := getToolInteractionSignature(content1)
		sig2 := getToolInteractionSignature(content2)
		if sig1 == sig2 {
			t.Error("expected different signatures for different inputs")
		}
	})
}

func TestMaxFailure(t *testing.T) {
	t.Run("empty map", func(t *testing.T) {
		count, tool, ok := maxFailure(map[string]int{})
		if ok {
			t.Errorf("expected ok=false for empty map, got count=%d tool=%q", count, tool)
		}
	})

	t.Run("single tool", func(t *testing.T) {
		count, tool, ok := maxFailure(map[string]int{"web_search": 3})
		if !ok || count != 3 || tool != "web_search" {
			t.Errorf("expected (3, web_search, true), got (%d, %q, %v)", count, tool, ok)
		}
	})

	t.Run("returns the highest", func(t *testing.T) {
		count, tool, ok := maxFailure(map[string]int{"a": 1, "web_search": 5, "b": 2})
		if !ok || count != 5 || tool != "web_search" {
			t.Errorf("expected (5, web_search, true), got (%d, %q, %v)", count, tool, ok)
		}
	})

	t.Run("zero counts are included but not higher", func(t *testing.T) {
		count, tool, ok := maxFailure(map[string]int{"a": 0, "b": 0})
		if !ok || count != 0 {
			t.Errorf("expected (0, a-or-b, true), got (%d, %q, %v)", count, tool, ok)
		}
	})
}

func TestCountsAsToolFailure(t *testing.T) {
	cases := []struct {
		name    string
		tool    string
		content string
		want    bool
	}{
		{"plain error counts", tools.WriteToolName, "permission denied", true},
		{"stale read is coordination", tools.EditToolName, "stale_read: file x changed on disk", false},
		{"stale read on write is coordination", tools.WriteToolName, "stale_read: file x changed on disk", false},
		{"write must_read is coordination", tools.WriteToolName, "must_read: file x has not been read", false},
		{"edit must_read is a bad anchor", tools.EditToolName, "must_read: file x has not been read", true},
		{"multiedit must_read is a bad anchor", tools.MultiEditToolName, "must_read: file x has not been read", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := countsAsToolFailure(tc.tool, tc.content); got != tc.want {
				t.Fatalf("countsAsToolFailure(%q, %q) = %v, want %v", tc.tool, tc.content, got, tc.want)
			}
		})
	}
}

func TestUpdateUnavailableToolSteps(t *testing.T) {
	t.Run("one step of asking counts once", func(t *testing.T) {
		// A burst of calls inside a single step is still a single step, so a
		// one-off hallucination never reaches the nudge threshold on its own.
		counts := map[string]int{}
		name, steps, ok := updateUnavailableToolSteps(counts, map[string]int{"read_file": 3}, false)
		if !ok || name != "read_file" || steps != 1 {
			t.Fatalf("expected (read_file, 1, true), got (%q, %d, %v)", name, steps, ok)
		}
	})

	t.Run("asking again in a later step accumulates", func(t *testing.T) {
		counts := map[string]int{}
		updateUnavailableToolSteps(counts, map[string]int{"read_file": 1}, false)
		name, steps, ok := updateUnavailableToolSteps(counts, map[string]int{"read_file": 1}, false)
		if !ok || name != "read_file" || steps != 2 {
			t.Fatalf("expected (read_file, 2, true), got (%q, %d, %v)", name, steps, ok)
		}
	})

	t.Run("moving on drops the counter", func(t *testing.T) {
		counts := map[string]int{}
		updateUnavailableToolSteps(counts, map[string]int{"read_file": 3}, false)
		if _, _, ok := updateUnavailableToolSteps(counts, map[string]int{}, false); ok {
			t.Fatalf("expected the counter to be gone, got %v", counts)
		}
		if len(counts) != 0 {
			t.Fatalf("expected an empty counter map, got %v", counts)
		}
	})

	t.Run("a productive step clears everything", func(t *testing.T) {
		counts := map[string]int{}
		updateUnavailableToolSteps(counts, map[string]int{"read_file": 1}, false)
		updateUnavailableToolSteps(counts, map[string]int{"read_file": 1}, false)
		// The model also ran a real tool successfully this step: it is working,
		// so the missing-name nudge must not fire.
		if _, steps, ok := updateUnavailableToolSteps(counts, map[string]int{"read_file": 1}, true); ok {
			t.Fatalf("expected no stuck tool after progress, got steps=%d", steps)
		}
		if len(counts) != 0 {
			t.Fatalf("expected progress to clear the counters, got %v", counts)
		}
	})
}
