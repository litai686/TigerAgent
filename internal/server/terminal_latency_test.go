package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/tigerAgent/tigerAgent/internal/proto"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
)

// TestTerminalEchoLatencyE2E measures the full server round-trip a keystroke
// makes: POST .../input → PTY echo → workspace SSE → in-process HTTP reader.
// It runs on loopback with the real HTTP stack, so the numbers are the floor
// the desktop adds its own IPC/render on top of; a remote server adds one
// network RTT per direction on top. Run with -v to see the split.
func TestTerminalEchoLatencyE2E(t *testing.T) {
	h := newE2EHarness(t)
	base := "/v1/workspaces/" + h.workspace.ID

	clientID := uuid.New().String()
	code, created := doJSON[proto.TerminalCreateResponse](t, h, http.MethodPost, base+"/terminals",
		proto.TerminalCreateRequest{Kind: "pty", TargetID: "local", ClientID: clientID})
	require.Equal(t, http.StatusCreated, code)
	tid := created.Terminal.ID
	// Close the shell before the harness tears down the workspace: on Windows
	// an open cwd blocks TempDir cleanup. t.Context() is already canceled when
	// cleanups run, so issue the DELETE with a fresh context.
	t.Cleanup(func() {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete,
			h.httpSrv.URL+base+"/terminals/"+tid, nil)
		if err != nil {
			return
		}
		if resp, err := h.httpSrv.Client().Do(req); err == nil {
			resp.Body.Close()
		}
	})

	outputs := subscribeTerminalOutput(t, h, clientID)
	drainOutputs(t, outputs, 400*time.Millisecond)

	const rounds = 20
	roundTrips := make([]time.Duration, 0, rounds)
	posts := make([]time.Duration, 0, rounds)
	for i := 0; i < rounds; i++ {
		start := time.Now()
		code, _ := doJSON[proto.TerminalInputResponse](t, h, http.MethodPost,
			base+"/terminals/"+tid+"/input",
			proto.TerminalInputRequest{ClientID: clientID, Data: "a"})
		require.Equal(t, http.StatusAccepted, code)
		posted := time.Now()
		select {
		case at := <-outputs:
			roundTrips = append(roundTrips, at.Sub(start))
			posts = append(posts, posted.Sub(start))
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: no terminal output event within 5s", i)
		}
		time.Sleep(30 * time.Millisecond)
	}

	t.Logf("e2e input POST -> SSE output: %s", summarizeDurations(roundTrips))
	t.Logf("input POST response time:    %s", summarizeDurations(posts))
}

// subscribeTerminalOutput opens the workspace event stream and forwards the
// arrival time of every terminal output chunk.
func subscribeTerminalOutput(t *testing.T, h *e2eHarness, clientID string) <-chan time.Time {
	t.Helper()
	streamCtx, cancel := context.WithCancel(t.Context())
	q := url.Values{"client_id": []string{clientID}}
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet,
		h.httpSrv.URL+"/v1/workspaces/"+h.workspace.ID+"/events?"+q.Encode(), nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := h.httpSrv.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	out := make(chan time.Time, 256)
	h.sseWG.Go(func() {
		defer resp.Body.Close()
		defer cancel()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			data, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data:"))
			if !ok {
				continue
			}
			var payload pubsub.Payload
			if err := json.Unmarshal(bytes.TrimSpace(data), &payload); err != nil {
				continue
			}
			if payload.Type != pubsub.PayloadTypeTerminalEvent {
				continue
			}
			var ev pubsub.Event[proto.TerminalEvent]
			if err := json.Unmarshal(payload.Payload, &ev); err != nil {
				continue
			}
			if ev.Payload.Event != "output" {
				continue
			}
			select {
			case out <- time.Now():
			case <-streamCtx.Done():
				return
			}
		}
	})
	return out
}

// drainOutputs discards output until the session has been silent for quiet.
func drainOutputs(t *testing.T, outputs <-chan time.Time, quiet time.Duration) {
	t.Helper()
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case <-outputs:
			if !timer.Stop() {
				<-timer.C
			}
			timer.Reset(quiet)
		case <-timer.C:
			return
		case <-deadline:
			t.Fatal("terminal never went quiet")
		}
	}
}

func summarizeDurations(samples []time.Duration) string {
	if len(samples) == 0 {
		return "no samples"
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var sum time.Duration
	for _, d := range sorted {
		sum += d
	}
	return fmt.Sprintf("n=%d avg=%.2fms p50=%.2fms p95=%.2fms max=%.2fms",
		len(sorted),
		float64(sum/time.Duration(len(sorted)))/float64(time.Millisecond),
		float64(sorted[(len(sorted)-1)/2])/float64(time.Millisecond),
		float64(sorted[(len(sorted)*95+99)/100-1])/float64(time.Millisecond),
		float64(sorted[len(sorted)-1])/float64(time.Millisecond))
}
