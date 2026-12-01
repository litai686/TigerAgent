package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestMiddlewarePreservesFlush pins the SSE/streaming contract through the
// full middleware chain: a handler that writes headers, flushes, then writes
// one event must make that event readable by the client immediately, not only
// after the handler returns.
//
// Regression: recoverResponseWriter (recoverHandler) used to wrap the
// ResponseWriter without implementing http.Flusher. loggingResponseWriter's
// Flush asserted its inner writer to http.Flusher, the assertion failed, and
// the flush silently became a no-op — SSE headers and events then sat in the
// http server's 4 KiB buffer indefinitely, so the browser's EventSource never
// received anything and the chat UI appeared frozen while runs completed
// server-side.
func TestMiddlewarePreservesFlush(t *testing.T) {
	t.Parallel()

	s := &Server{}
	release := make(chan struct{})
	handler := s.recoverHandler(s.loggingHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		_, _ = io.WriteString(w, "data: first-event\n\n")
		_ = http.NewResponseController(w).Flush()
		// Stay open like a real SSE handler so a buffered response would
		// never reach the client before the test's deadline.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})))
	srv := httptest.NewServer(handler)
	defer func() {
		close(release)
		srv.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "response headers must reach the client before the handler returns")
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	buf := make([]byte, len("data: first-event")+2)
	n, err := io.ReadAtLeast(resp.Body, buf, len("data: first-event"))
	require.NoError(t, err, "flushed event must be readable before the stream closes")
	require.Contains(t, string(buf[:n]), "data: first-event")
}
