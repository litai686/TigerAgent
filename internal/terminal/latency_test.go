package terminal

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEchoProbeRecordsStages(t *testing.T) {
	base := time.Now()
	p := newEchoProbe("ws", "t-1", base)

	p.markOutput(base.Add(time.Second)) // no pending input: ignored
	require.Empty(t, p.inputToOutput)

	p.markInput(base)
	p.markOutput(base.Add(3 * time.Millisecond))
	p.markEvent(base.Add(4 * time.Millisecond))

	p.mu.Lock()
	require.Equal(t, []time.Duration{3 * time.Millisecond}, p.inputToOutput)
	require.Equal(t, []time.Duration{time.Millisecond}, p.outputToEvent)
	p.mu.Unlock()
}

func TestEchoProbeDropsStaleInput(t *testing.T) {
	base := time.Now()
	p := newEchoProbe("ws", "t-1", base)

	p.markInput(base)
	p.markOutput(base.Add(2 * latencyStaleAfter))
	p.markEvent(base.Add(2*latencyStaleAfter + time.Millisecond))

	p.mu.Lock()
	require.Empty(t, p.inputToOutput)
	require.Empty(t, p.outputToEvent)
	p.mu.Unlock()
}

func TestEchoProbePercentiles(t *testing.T) {
	sorted := []time.Duration{
		time.Millisecond,
		2 * time.Millisecond,
		3 * time.Millisecond,
		4 * time.Millisecond,
		5 * time.Millisecond,
	}
	require.Equal(t, 3*time.Millisecond, percentile(sorted, 50))
	require.Equal(t, 5*time.Millisecond, percentile(sorted, 95))
}

func TestEchoProbeStatsArgsAreKeyValuePairs(t *testing.T) {
	args := statsArgs("input_to_echo", []time.Duration{time.Millisecond})
	require.Equal(t, 10, len(args), "slog expects key/value pairs")
	require.Equal(t, "input_to_echo_samples", args[0])
	require.Equal(t, 1, args[1])
	require.Equal(t, "input_to_echo_max", args[8])
	require.Equal(t, "1.00ms", args[9])
}

func TestEchoProbeSummaryResetsWindow(t *testing.T) {
	base := time.Now()
	p := newEchoProbe("ws", "t-1", base.Add(-2*latencySummaryInterval))

	p.markInput(base)
	p.markOutput(base.Add(time.Millisecond))
	p.markEvent(base.Add(2 * time.Millisecond))

	p.mu.Lock()
	require.Empty(t, p.inputToOutput, "summary window should reset after logging")
	require.Empty(t, p.outputToEvent)
	p.mu.Unlock()
}

// TestEchoLatencyProbe measures the server-internal keystroke loop: the time
// from Session.Input to the output chunk handed to the event broker. It is a
// measurement, not a regression gate: the numbers are logged so a developer can
// compare them with the client-side total (SSE round-trip) when typing feels
// slow.
func TestEchoLatencyProbe(t *testing.T) {
	t.Setenv(EnvLatencyProbe, "1")
	m := newTestManager(t)

	outputs := make(chan time.Time, 256)
	notify := func(ev Event) {
		if ev.Event != EventOutput {
			return
		}
		select {
		case outputs <- time.Now():
		default:
		}
	}
	target := Target{ID: "local", Name: "Local", Transport: TransportLocal}
	s, err := m.Create(CreateOptions{
		WorkspaceID:   "ws-latency",
		WorkspacePath: t.TempDir(),
		Target:        &target,
		Notify:        notify,
	})
	require.NoError(t, err)
	t.Cleanup(func() { s.Close(context.Background()) })
	require.NotNil(t, s.probe, "probe should be created when the env switch is set")

	drainUntilQuiet(t, outputs, 400*time.Millisecond)

	const rounds = 30
	roundTrip := make([]time.Duration, 0, rounds)
	for i := 0; i < rounds; i++ {
		start := time.Now()
		require.NoError(t, s.Input("probe-client", []byte("a")))
		select {
		case at := <-outputs:
			roundTrip = append(roundTrip, at.Sub(start))
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: no echo within 5s", i)
		}
		time.Sleep(30 * time.Millisecond)
	}

	p := s.probe
	p.mu.Lock()
	inputToOutput := append([]time.Duration(nil), p.inputToOutput...)
	outputToEvent := append([]time.Duration(nil), p.outputToEvent...)
	p.mu.Unlock()

	t.Logf("server-internal input->event: %s", formatLatencyStats(roundTrip))
	t.Logf("stage input->pty-echo: %s", formatLatencyStats(inputToOutput))
	t.Logf("stage pty-echo->event: %s", formatLatencyStats(outputToEvent))
}

// drainUntilQuiet discards output until the session has been silent for the
// given window, so the shell prompt does not count as the first keystroke echo.
func drainUntilQuiet(t *testing.T, outputs <-chan time.Time, quiet time.Duration) {
	t.Helper()
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	for {
		select {
		case <-outputs:
			if !timer.Stop() {
				<-timer.C
			}
			timer.Reset(quiet)
		case <-timer.C:
			return
		case <-time.After(10 * time.Second):
			t.Fatal("session never went quiet")
		}
	}
}

func formatLatencyStats(samples []time.Duration) string {
	if len(samples) == 0 {
		return "no samples"
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var sum time.Duration
	for _, d := range sorted {
		sum += d
	}
	return fmt.Sprintf("n=%d avg=%s p50=%s p95=%s max=%s",
		len(sorted),
		formatLatency(sum/time.Duration(len(sorted))),
		formatLatency(percentile(sorted, 50)),
		formatLatency(percentile(sorted, 95)),
		formatLatency(sorted[len(sorted)-1]))
}
