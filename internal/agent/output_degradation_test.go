package agent

import (
	"fmt"
	"strings"
	"testing"
)

// TestOutputDegradationDetector_LongUniqueReasoningAllowed verifies that a
// large volume of NON-repeating output (e.g. a CJK reasoning model thinking
// past 32k chars before its first text byte) is no longer flagged. The former
// hard char cap mis-killed legitimate long reasoning; reasoning volume is now
// governed by the reasoning_effort request parameter instead.
func TestOutputDegradationDetector_LongUniqueReasoningAllowed(t *testing.T) {
	d := &outputDegradationDetector{}
	for i := 0; d.buf.Len() < 100_000; i++ {
		// Unique, non-repeating chunks: no 2048-char window ever repeats.
		if d.feed(fmt.Sprintf("step-%d analysis of module %d yields finding %d; ", i, i*7, i*13), false) {
			t.Fatalf("unique long reasoning must not be flagged (buf=%d chars)", d.buf.Len())
		}
	}
}

// TestOutputDegradationDetector_VerbatimRepeat verifies the loop catch: when
// the trailing window is a verbatim repeat of earlier output (the model
// echoing itself), degradation is flagged.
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
	big := strings.Repeat("r", 100_000)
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
