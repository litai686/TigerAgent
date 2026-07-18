package agent

import (
	"strings"
	"testing"
)

// TestOutputDegradationDetector_HardCap verifies that a model emitting a large
// volume of output (e.g. reasoning) without ever yielding a usable result is
// flagged once it exceeds the char cap. This is the incident case: 65k tokens
// of reasoning with zero text and zero tool calls.
func TestOutputDegradationDetector_HardCap(t *testing.T) {
	d := &outputDegradationDetector{}
	chunk := strings.Repeat("x", 1024)
	degraded := false
	for i := 0; i < (outputDegradationMaxChars/len(chunk))+2; i++ {
		if d.feed(chunk, false) {
			degraded = true
			break
		}
	}
	if !degraded {
		t.Fatalf("expected degradation after exceeding %d chars of output with no usable result", outputDegradationMaxChars)
	}
}

// TestOutputDegradationDetector_VerbatimRepeat verifies the faster
// catch: when the trailing window is a verbatim repeat of earlier output (the
// model echoing itself), degradation is flagged well before the hard cap.
func TestOutputDegradationDetector_VerbatimRepeat(t *testing.T) {
	d := &outputDegradationDetector{}
	block := strings.Repeat("a", outputDegradationWindowChars)
	if d.feed(block, false) {
		t.Fatalf("a single unique window should not be flagged")
	}
	if !d.feed(block, false) {
		t.Fatalf("expected degradation on verbatim repeat of a %d-char window", outputDegradationWindowChars)
	}
}

// TestOutputDegradationDetector_UsableSuppresses ensures a step that produces a
// usable result (text / tool call) is never aborted, even if it later rambles.
func TestOutputDegradationDetector_UsableSuppresses(t *testing.T) {
	d := &outputDegradationDetector{}
	big := strings.Repeat("r", outputDegradationMaxChars+10)
	if d.feed(big, true) {
		t.Fatalf("a usable result must never be flagged")
	}
	// Even a huge follow-up ramble after the usable result stays allowed.
	if d.feed(big, true) {
		t.Fatalf("a usable result must suppress detection on follow-up chunks")
	}
}

// TestOutputDegradationDetector_NoFalsePositiveOnShort ensures a brief burst of
// reasoning without a usable result is tolerated.
func TestOutputDegradationDetector_NoFalsePositiveOnShort(t *testing.T) {
	d := &outputDegradationDetector{}
	if d.feed("some brief reasoning before answering", false) {
		t.Fatalf("short output without a usable result should not be flagged")
	}
}
