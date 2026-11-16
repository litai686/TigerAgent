package terminal

import (
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

// EnvLatencyProbe opts one server process into the interactive echo latency
// probe. Keystroke echo crosses three stages that all look identical from the
// desktop (one POST in, one SSE event out): the HTTP input path, the PTY
// round-trip, and the flush/publish batching. When typing feels slow the only
// way to tell which stage is responsible is to timestamp the boundaries in the
// server and compare them with the client-side total. Off by default: with the
// variable unset every keystroke costs one nil check.
const EnvLatencyProbe = "TIGERAGENT_TERMINAL_LATENCY"

const (
	// latencySummaryInterval bounds the probe to one summary line per session
	// per window so an enabled probe cannot flood the log at typing rate.
	latencySummaryInterval = 5 * time.Second
	// latencySamples caps the retained samples for p50/p95 inside one window.
	latencySamples = 512
	// latencyStaleAfter drops an input timestamp that produced no output, so a
	// keystroke swallowed by a full-screen app is not later paired with
	// unrelated output and reported as a huge echo delay.
	latencyStaleAfter = 5 * time.Second
)

// echoProbe measures two server-side stages of one session:
//
//	input → first output byte read from the PTY (queue + PTY write + shell echo)
//	output read → chunk handed to the workspace event broker (flush batching)
//
// The remainder of the client-perceived delay (HTTP request RTT, SSE delivery,
// desktop IPC/render) is not visible here; the desktop logs its own total.
type echoProbe struct {
	workspaceID string
	terminalID  string

	mu       sync.Mutex
	inputAt  time.Time
	outputAt time.Time

	inputToOutput []time.Duration
	outputToEvent []time.Duration
	lastSummary   time.Time
}

func newEchoProbe(workspaceID, terminalID string, now time.Time) *echoProbe {
	return &echoProbe{workspaceID: workspaceID, terminalID: terminalID, lastSummary: now}
}

// latencyProbeEnabled reports whether EnvLatencyProbe asks for the probe.
func latencyProbeEnabled() bool {
	raw := os.Getenv(EnvLatencyProbe)
	if raw == "" {
		return false
	}
	on, err := strconv.ParseBool(raw)
	return err == nil && on
}

// markInput records when the input bytes reached the session.
func (p *echoProbe) markInput(now time.Time) {
	p.mu.Lock()
	p.inputAt = now
	p.mu.Unlock()
}

// markOutput records when the PTY produced its first output after an input.
// Output that arrives with no pending input (spontaneous program output) is
// ignored: only the echo of a keystroke is meaningful here.
func (p *echoProbe) markOutput(now time.Time) {
	p.mu.Lock()
	if p.inputAt.IsZero() {
		p.mu.Unlock()
		return
	}
	d := now.Sub(p.inputAt)
	p.inputAt = time.Time{}
	if d < 0 || d > latencyStaleAfter {
		p.mu.Unlock()
		return
	}
	p.outputAt = now
	p.inputToOutput = appendSample(p.inputToOutput, d)
	p.mu.Unlock()
}

// markEvent records when the output chunk was handed to the event broker.
func (p *echoProbe) markEvent(now time.Time) {
	p.mu.Lock()
	if !p.outputAt.IsZero() {
		d := now.Sub(p.outputAt)
		p.outputAt = time.Time{}
		if d >= 0 && d <= latencyStaleAfter {
			p.outputToEvent = appendSample(p.outputToEvent, d)
		}
	}
	if now.Sub(p.lastSummary) < latencySummaryInterval {
		p.mu.Unlock()
		return
	}
	in := p.inputToOutput
	out := p.outputToEvent
	p.inputToOutput = nil
	p.outputToEvent = nil
	p.lastSummary = now
	p.mu.Unlock()
	p.logSummary(in, out)
}

func (p *echoProbe) logSummary(inputToOutput, outputToEvent []time.Duration) {
	if len(inputToOutput) == 0 && len(outputToEvent) == 0 {
		return
	}
	args := []any{"workspace", p.workspaceID, "terminal", p.terminalID}
	args = append(args, statsArgs("input_to_echo", inputToOutput)...)
	args = append(args, statsArgs("echo_to_event", outputToEvent)...)
	slog.Info("terminal echo latency", args...)
}

// appendSample keeps at most latencySamples entries per window. Under heavier
// typing the cap only affects the percentiles, never the measurement path.
func appendSample(samples []time.Duration, d time.Duration) []time.Duration {
	if len(samples) >= latencySamples {
		return samples
	}
	return append(samples, d)
}

func statsArgs(prefix string, samples []time.Duration) []any {
	if len(samples) == 0 {
		return []any{prefix + "_samples", 0}
	}
	sorted := make([]time.Duration, len(samples))
	copy(sorted, samples)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var sum time.Duration
	for _, d := range sorted {
		sum += d
	}
	return []any{
		prefix + "_samples", len(sorted),
		prefix + "_avg", formatLatency(sum / time.Duration(len(sorted))),
		prefix + "_p50", formatLatency(percentile(sorted, 50)),
		prefix + "_p95", formatLatency(percentile(sorted, 95)),
		prefix + "_max", formatLatency(sorted[len(sorted)-1]),
	}
}

// percentile uses the nearest-rank method so p95 of five samples is the
// largest one, not the fourth.
func percentile(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := (len(sorted)*p+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func formatLatency(d time.Duration) string {
	return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond))
}
