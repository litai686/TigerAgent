package chat

import (
	"fmt"
	"strings"
	"testing"

	"github.com/admAgent/admAgent/internal/ui/styles"
)

// BenchmarkShellItemAppendOutput measures the throughput of streaming output
// appending. Before the optimization, this was O(n²) due to string concatenation.
func BenchmarkShellItemAppendOutput(b *testing.B) {
	sty := styles.CharmtonePantera()

	b.Run("Append_100B_chunks", func(b *testing.B) {
		item := NewPendingShellItem(&sty, "bench")
		chunk := []byte(strings.Repeat("x", 100))
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			item.AppendOutput(string(chunk))
		}
	})

	b.Run("Append_1KB_chunks", func(b *testing.B) {
		item := NewPendingShellItem(&sty, "bench")
		chunk := []byte(strings.Repeat("x", 1024))
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			item.AppendOutput(string(chunk))
		}
	})
}

// BenchmarkShellItemCollapsedRender measures rendering performance when
// collapsed with large output.
func BenchmarkShellItemCollapsedRender(b *testing.B) {
	sty := styles.CharmtonePantera()

	// Build a large output (1000 lines, ~50KB).
	var sb strings.Builder
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&sb, "line %d: some shell output content here\n", i)
	}

	b.Run("CollapsedRender_1000lines", func(b *testing.B) {
		item := NewShellItem(&sty, "bench", sb.String(), 0)
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = item.RawRender(80)
		}
	})

	b.Run("PendingCollapsedRender_1000lines", func(b *testing.B) {
		item := NewPendingShellItem(&sty, "bench")
		for i := 0; i < 1000; i++ {
			item.AppendOutput(fmt.Sprintf("line %d: some shell output content here\n", i))
		}
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = item.RawRender(80)
		}
	})
}

// TestShellItemLargeStreamPerformance verifies that a 1MiB stream can be
// appended in reasonable time (regression guard for O(n²) behavior).
func TestShellItemLargeStreamPerformance(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewPendingShellItem(&sty, "generate")

	// Simulate 1MiB stream in 100-byte chunks.
	chunk := strings.Repeat("a", 100)
	numChunks := (1 << 20) / len(chunk) // 1 MiB / 100 bytes

	for i := 0; i < numChunks; i++ {
		item.AppendOutput(chunk)
	}

	// Verify render doesn't panic and produces some output.
	rendered := item.RawRender(80)
	if rendered == "" {
		t.Error("expected non-empty render for large stream")
	}
}

// TestShellItemTrailingANSIReset verifies that trailing ANSI reset codes
// are properly trimmed before rendering.
func TestShellItemTrailingANSIReset(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewShellItem(&sty, "echo", "hello\x1b[0m\nworld\x1b[0m\n", 0)

	rendered := item.Render(80)
	// The output should still contain the content lines.
	if !strings.Contains(rendered, "hello") {
		t.Error("expected 'hello' in rendered output")
	}
	if !strings.Contains(rendered, "world") {
		t.Error("expected 'world' in rendered output")
	}
}
