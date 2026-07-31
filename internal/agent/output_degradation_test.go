package agent

import (
	"fmt"
	"strings"
	"testing"
)

// TestOutputDegradationDetector_SoftCapTrips verifies that a model streaming
// past its effort-sized soft reasoning budget without a usable result is
// flagged, which triggers the nudge retry (not a hard kill) in the loop.
func TestOutputDegradationDetector_SoftCapTrips(t *testing.T) {
	d := &outputDegradationDetector{maxChars: reasoningOverrunThreshold("low")}
	degraded := false
	for i := 0; i < 40 && !degraded; i++ {
		// Unique chunks so only the soft cap (not the repeat check) can trip.
		degraded = d.feed(fmt.Sprintf("chunk-%d ", i)+strings.Repeat("x", 512), false)
	}
	if !degraded {
		t.Fatalf("expected soft-cap trip after exceeding %d chars with no usable result", d.maxChars)
	}
}

// TestOutputDegradationDetector_UnboundedWhenZero verifies maxChars=0 means no
// volume limit: large NON-repeating output is never flagged (e.g. a CJK
// reasoning model thinking at length must not be killed by volume alone).
func TestOutputDegradationDetector_UnboundedWhenZero(t *testing.T) {
	d := &outputDegradationDetector{}
	for i := 0; d.buf.Len() < 100_000; i++ {
		// Unique, non-repeating chunks: no 2048-char window ever repeats.
		if d.feed(fmt.Sprintf("step-%d analysis of module %d yields finding %d; ", i, i*7, i*13), false) {
			t.Fatalf("unique long reasoning must not be flagged without a cap (buf=%d chars)", d.buf.Len())
		}
	}
}

// TestOutputDegradationDetector_VerbatimRepeat verifies the loop catch: when
// the trailing window is a verbatim repeat of earlier output (the model
// echoing itself), degradation is flagged well before the soft cap.
func TestOutputDegradationDetector_VerbatimRepeat(t *testing.T) {
	d := &outputDegradationDetector{maxChars: reasoningOverrunThreshold("high")}
	block := strings.Repeat("a", outputDegradationWindowChars)
	if d.feed(block, false) {
		t.Fatalf("a single unique window should not be flagged")
	}
	if !d.feed(block, false) {
		t.Fatalf("expected degradation on verbatim repeat of a %d-char window", outputDegradationWindowChars)
	}
}

// TestOutputDegradationDetector_UsableSuppresses ensures a step that produces a
// usable result (text / tool call) is never aborted, even if it later rambles
// far past the soft cap.
func TestOutputDegradationDetector_UsableSuppresses(t *testing.T) {
	d := &outputDegradationDetector{maxChars: reasoningOverrunThreshold("low")}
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
	d := &outputDegradationDetector{maxChars: reasoningOverrunThreshold("low")}
	if d.feed("some brief reasoning before answering", false) {
		t.Fatalf("short output without a usable result should not be flagged")
	}
}

// TestReasoningOverrunThreshold pins the effort→budget mapping, including the
// generous default for empty/unknown efforts (non-reasoning models or a
// provider parameter that was omitted).
func TestReasoningOverrunThreshold(t *testing.T) {
	cases := map[string]int{
		"low":     16384,
		"medium":  32768,
		"high":    65536,
		"":        65536,
		"unknown": 65536,
	}
	for effort, want := range cases {
		if got := reasoningOverrunThreshold(effort); got != want {
			t.Fatalf("reasoningOverrunThreshold(%q) = %d, want %d", effort, got, want)
		}
	}
}
