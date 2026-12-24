package agent

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func TestOutputDegradationDetector_SoftCapTrips(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	degraded := false
	for i := 0; i < 1200 && !degraded; i++ {
		degraded = d.feed(fmt.Sprintf("chunk-%d ", i)+uniqueASCII(i, 512), false)
	}
	if !degraded {
		t.Fatalf("expected soft-cap trip after exceeding %d est. tokens with no usable result", d.maxTokens)
	}
	if d.reason != "token_budget" {
		t.Fatalf("tripped by %q, want token_budget", d.reason)
	}
}

func TestOutputDegradationDetector_UnboundedWhenZero(t *testing.T) {
	d := &outputDegradationDetector{}
	for i := 0; d.buf.Len() < 100_000; i++ {
		if d.feed(fmt.Sprintf("step-%d analysis of module %d yields finding %d; ", i, i*7, i*13), false) {
			t.Fatalf("unique long reasoning must not be flagged without a cap (buf=%d bytes)", d.buf.Len())
		}
	}
}

func TestOutputDegradationDetector_VerbatimRepeat(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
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

func TestOutputDegradationDetector_UsableSuppresses(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	big := strings.Repeat("r", 600_000)
	if d.feed(big, true) {
		t.Fatalf("a usable result must never be flagged")
	}
	if d.feed(big, true) {
		t.Fatalf("a usable result must suppress detection on follow-up chunks")
	}
}

func TestOutputDegradationDetector_NoFalsePositiveOnShort(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	if d.feed("some brief reasoning before answering", false) {
		t.Fatalf("short output without a usable result should not be flagged")
	}
}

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

func TestOutputDegradationDetector_NormalizedRepeatNoFalsePositive(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
	for i := 0; i < 300; i++ {
		chunk := fmt.Sprintf("step %d: inspect module %d, finding %d, next action %d; ", i, i*7, i*13, i*29)
		if d.feed(chunk, false) {
			t.Fatalf("unique reasoning flagged by %q at %d est. tokens", d.reason, d.tokens())
		}
	}
}

func uniqueASCII(seed, n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	r := rand.New(rand.NewSource(int64(seed) + 1))
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(b)
}

func uniqueCJK(seed, n int) string {
	r := rand.New(rand.NewSource(int64(seed) + 1))
	b := make([]rune, n)
	for i := range b {
		b[i] = rune(0x4E00 + r.Intn(20000))
	}
	return string(b)
}

func TestOutputDegradationDetector_CountsTokensNotBytes(t *testing.T) {
	d := &outputDegradationDetector{maxTokens: reasoningOverrunMaxTokens}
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
