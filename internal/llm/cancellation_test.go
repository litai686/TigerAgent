package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestStream_ContextCancelStopsRetries(t *testing.T) {
	var requests atomic.Int32
	started := make(chan struct{})
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		<-unblock
	}))
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()

	retries := 0
	req := &Request{Model: "gpt-test", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	c := New(srv.URL, "test-key", WithMaxRetries(3))
	err := c.Stream(ctx, req, Handlers{
		Retry: func(_ *Error, _ float64) {
			retries++
		},
	})
	close(unblock)
	srv.Close()
	cancel()

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Stream error = %v, want context.Canceled", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1 (cancel must stop retries)", got)
	}
	if retries != 0 {
		t.Fatalf("Retry callback called %d times after cancel, want 0", retries)
	}
}
