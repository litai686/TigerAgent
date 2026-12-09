package agent

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestOutputDegradationDetector_SoftCapTrips verifies that a model streaming
// past the soft reasoning budget (reasoningOverrunMaxTokens) without a usable
// result is flagged, which triggers the nudge retry (not a hard kill) in the
// loop.
func TestOutputDegradationDetector_SoftCapTrips(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	degraded := false
	for i := 0; i < 1200 && !degraded; i++ {
		// Unique chunks so only the soft cap (not a repeat check) can trip.
		degraded = d.feed(fmt.Sprintf("chunk-%d ", i)+uniqueASCII(i, 512), false)
	}
	if !degraded {
		t.Fatalf("expected soft-cap trip after exceeding %d est. tokens with no usable result", d.maxTokens)
	}
	if d.reason != "token_budget" {
		t.Fatalf("tripped by %q, want token_budget", d.reason)
	}
}

// TestOutputDegradationDetector_UnboundedWhenZero verifies maxTokens=0 means no
// volume limit: large NON-repeating output is never flagged (e.g. a CJK
// reasoning model thinking at length must not be killed by volume alone).
func TestOutputDegradationDetector_UnboundedWhenZero(t *testing.T) {
	d := &outputDegradationDetector{}
	for i := 0; d.buf.Len() < 100_000; i++ {
		// Unique, non-repeating chunks: no 2048-byte window ever repeats.
		if d.feed(fmt.Sprintf("step-%d analysis of module %d yields finding %d; ", i, i*7, i*13), false) {
			t.Fatalf("unique long reasoning must not be flagged without a cap (buf=%d bytes)", d.buf.Len())
		}
	}
}

// TestOutputDegradationDetector_VerbatimRepeat verifies the loop catch: when
// the trailing window is a verbatim repeat of earlier output (the model
// echoing itself), degradation is flagged well before the soft cap.
func TestOutputDegradationDetector_VerbatimRepeat(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	// Unique content, so only an exact repeat can trip; repeating a block of
	// one glyph would (correctly) trip the normalized loop check instead.
	block := uniqueASCII(7, outputDegradationWindowBytes)
	if d.feed(block, false) {
		t.Fatalf("a single unique window should not be flagged")
	}
	if !d.feed(block, false) {
		t.Fatalf("expected degradation on verbatim repeat of a %d-byte window", outputDegradationWindowBytes)
	}
	if d.reason != "verbatim_repeat" {
		t.Fatalf("tripped by %q, want verbatim_repeat", d.reason)
	}
}

// TestOutputDegradationDetector_UsableSuppresses ensures a step that produces a
// usable result (text / tool call) is never aborted, even if it later rambles
// far past the soft cap.
func TestOutputDegradationDetector_UsableSuppresses(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	// 600k ASCII bytes ≈ 150k est. tokens: past the budget, and still allowed
	// because the step already produced a usable result.
	big := strings.Repeat("r", 600_000)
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
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	if d.feed("some brief reasoning before answering", false) {
		t.Fatalf("short output without a usable result should not be flagged")
	}
}

// TestReasoningOverrunMaxTokens pins the single, effort-independent soft budget.
// The cap used to be tiered by reasoning effort (16384/32768/65536) and counted
// in chars/bytes; it is now one value for every run, expressed in estimated
// tokens, so the trip point depends neither on the reasoning_effort sent with
// the request nor on the language of the output.
func TestReasoningOverrunMaxTokens(t *testing.T) {
	if reasoningOverrunMaxTokens != 120000 {
		t.Fatalf("reasoningOverrunMaxTokens = %d, want 120000", reasoningOverrunMaxTokens)
	}
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	trippedAt := 0
	for i := 0; i < 1500 && trippedAt == 0; i++ {
		if d.feed(fmt.Sprintf("chunk-%d ", i)+uniqueASCII(i, 512), false) {
			trippedAt = d.tokens()
		}
	}
	if trippedAt < reasoningOverrunMaxTokens {
		t.Fatalf("tripped at %d est. tokens, before the %d-token budget (or never tripped)", trippedAt, reasoningOverrunMaxTokens)
	}
}

// TestOutputDegradationDetector_NormalizedVariantRepeat covers the 2026-12-05
// degeneration: the model looped through the same few clauses with cosmetic
// mutations ("Okay." / "(Okay.)", reordered sentences), so the trailing
// 2048-byte window never repeats verbatim and the 120k-token budget never
// comes close. The normalized check must catch it well before the budget.
func TestOutputDegradationDetector_NormalizedVariantRepeat(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	lines := []string{
		"I'll produce the final message.",
		"(Ensure no mention of internal tools.)",
		"Let's go. Now. Write. Okay. Here. Now. (Do it.) Emit.",
		"Okay. Writing... Now. Let's go. (Okay.) Emit.",
		"Now. Let's go. (Stop.) Emit.",
		"Now. Let's go. (Okay.) Emit.",
		"Now. Let's go. (Enough.) Emit.",
		"I will now write the final answer.",
	}
	degraded := false
	for i := 0; i < 200 && !degraded; i++ {
		degraded = d.feed(lines[i%len(lines)]+"\n", false)
	}
	if !degraded {
		t.Fatalf("variant loop not flagged (buf=%d bytes)", d.buf.Len())
	}
	if d.reason != "normalized_repeat" {
		t.Fatalf("tripped by %q, want normalized_repeat", d.reason)
	}
	if d.tokens() >= reasoningOverrunMaxTokens {
		t.Fatalf("variant loop only flagged at %d est. tokens; should be far below the %d budget", d.tokens(), reasoningOverrunMaxTokens)
	}
}

// TestOutputDegradationDetector_NormalizedRepeatNoFalsePositive feeds a long,
// genuinely varied reasoning stream and requires the normalized gate to stay
// quiet. The corpus behind the 80-rune/6-occurrence threshold was 293 real
// reasoning transcripts with no such repeat.
func TestOutputDegradationDetector_NormalizedRepeatNoFalsePositive(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	for i := 0; i < 300; i++ {
		chunk := fmt.Sprintf("step %d: inspect module %d, finding %d, next action %d; ", i, i*7, i*13, i*29)
		if d.feed(chunk, false) {
			t.Fatalf("unique reasoning flagged by %q at %d est. tokens", d.reason, d.tokens())
		}
	}
}

// uniqueASCII returns a deterministic pseudo-random ASCII filler. Repetitive
// filler such as strings.Repeat("x", n) now trips the normalized loop check,
// which would mask what the budget-focused tests are measuring.
func uniqueASCII(seed, n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	r := rand.New(rand.NewSource(int64(seed) + 1))
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(b)
}

// uniqueCJK is uniqueASCII for CJK runes, keeping the 3-byte/1-token cost.
func uniqueCJK(seed, n int) string {
	r := rand.New(rand.NewSource(int64(seed) + 1))
	b := make([]rune, n)
	for i := range b {
		b[i] = rune(0x4E00 + r.Intn(20000))
	}
	return string(b)
}

// TestOutputDegradationDetector_CountsTokensNotBytes locks the unit: a CJK
// reasoning stream is billed ≈1 token per rune, not 1 token per byte (the
// earlier cap compared raw byte length against the budget, which tripped a
// Chinese stream after roughly a third of the intended budget).
func TestOutputDegradationDetector_CountsTokensNotBytes(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	// 230 chunks × 500 CJK runes ≈ 116k est. tokens, while the byte length is
	// already ≈347k — a byte-based cap would have tripped at 120k bytes
	// (≈80 chunks) long ago. The runes are random (not one repeated glyph) so
	// the repeat checks stay out of the measurement.
	for i := 0; i < 230; i++ {
		chunk := fmt.Sprintf("思考第%d步：", i) + uniqueCJK(i, 500)
		if d.feed(chunk, false) {
			t.Fatalf("CJK stream tripped at %d est. tokens (buf=%d bytes), want no trip before %d tokens",
				d.tokens(), d.buf.Len(), reasoningOverrunMaxTokens)
		}
	}
	if got := d.tokens(); got < 115_000 || got > reasoningOverrunMaxTokens {
		t.Fatalf("est. tokens after 115k CJK runes = %d, want ~116000", got)
	}
	// Dash to the budget with ASCII and confirm the trip lands at/after it.
	tripped := false
	for i := 0; i < 200 && !tripped; i++ {
		tripped = d.feed(fmt.Sprintf("ascii-%d ", i)+uniqueASCII(i, 512), false)
	}
	if !tripped {
		t.Fatalf("expected a trip once the %d-token budget was crossed", reasoningOverrunMaxTokens)
	}
	if got := d.tokens(); got < reasoningOverrunMaxTokens {
		t.Fatalf("tripped at %d est. tokens, before the %d-token budget", got, reasoningOverrunMaxTokens)
	}
	if d.reason != "token_budget" {
		t.Fatalf("tripped by %q, want token_budget", d.reason)
	}
}
