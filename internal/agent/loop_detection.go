package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"io"

	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
)

const (
	// loopDetectionWindowSize is how many recent steps we examine for a
	// repeated tool-call signature.
	loopDetectionWindowSize = 10
	// loopDetectionMaxRepeats is how many times an identical tool
	// interaction (same tool + input + output) may appear within the
	// window before we treat the agent as stuck and end the turn.
	loopDetectionMaxRepeats = 5
	// maxConsecutiveToolFailures: a single tool erroring this many times
	// in a row triggers a nudge telling the model to stop using it and
	// switch tools (e.g. web_search timing out forever while web_fetch
	// works).
	maxConsecutiveToolFailures = 3
	// maxConsecutiveToolFailuresHard: beyond this, the turn is ended to
	// avoid an endless retry spin — the model clearly cannot fix it.
	maxConsecutiveToolFailuresHard = 5
)

// hasRepeatedToolCalls checks whether the agent is stuck in a loop by
// looking at recent steps' tool interactions. It examines the last
// windowSize steps and returns true if any tool-call signature appears
// more than maxRepeats times. contents must carry each step's real
// tool calls paired with their results (an empty content is skipped).
func hasRepeatedToolCalls(contents []fantasy.ResponseContent, windowSize, maxRepeats int) bool {
	if len(contents) < windowSize {
		return false
	}

	window := contents[len(contents)-windowSize:]
	counts := make(map[string]int)

	for _, c := range window {
		sig := getToolInteractionSignature(c)
		if sig == "" {
			continue
		}
		counts[sig]++
		if counts[sig] > maxRepeats {
			return true
		}
	}

	return false
}

// getToolInteractionSignature computes a hash signature for the tool
// interactions in a single step's content. It pairs tool calls with their
// results (matched by ToolCallID) and returns a hex-encoded SHA-256 hash.
// If the step contains no tool calls, it returns "".
func getToolInteractionSignature(content fantasy.ResponseContent) string {
	toolCalls := content.ToolCalls()
	if len(toolCalls) == 0 {
		return ""
	}

	// Index tool results by their ToolCallID for fast lookup.
	resultsByID := make(map[string]fantasy.ToolResultContent)
	for _, tr := range content.ToolResults() {
		resultsByID[tr.ToolCallID] = tr
	}

	h := sha256.New()
	for _, tc := range toolCalls {
		output := ""
		if tr, ok := resultsByID[tc.ToolCallID]; ok {
			output = toolResultOutputString(tr.Result)
		}
		io.WriteString(h, tc.ToolName)
		io.WriteString(h, "\x00")
		io.WriteString(h, tc.Input)
		io.WriteString(h, "\x00")
		io.WriteString(h, output)
		io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// maxFailure returns the highest consecutive-failure count and the tool
// that produced it. ok is false when the map is empty.
func maxFailure(m map[string]int) (count int, tool string, ok bool) {
	for n, c := range m {
		if !ok || c > count {
			count = c
			tool = n
			ok = true
		}
	}
	return count, tool, ok
}

// toolInCatalogue reports whether a tool with the given name is present in
// the session's active tool set. Used to tell a genuinely-flaky tool (retry
// might help) apart from a removed/hallucinated one (retry is futile).
func toolInCatalogue(tools []fantasy.AgentTool, name string) bool {
	for _, t := range tools {
		if t.Info().Name == name {
			return true
		}
	}
	return false
}

// toolResultOutputString converts a ToolResultOutputContent to a stable string
// representation for signature comparison.
func toolResultOutputString(result fantasy.ToolResultOutputContent) string {
	if result == nil {
		return ""
	}
	if text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result); ok {
		return text.Text
	}
	if errResult, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result); ok {
		if errResult.Error != nil {
			return errResult.Error.Error()
		}
		return ""
	}
	if media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result); ok {
		return media.Data
	}
	return ""
}
