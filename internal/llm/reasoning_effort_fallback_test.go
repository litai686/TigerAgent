package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A llama.cpp chat template can reject the tier vocabulary itself and return
// the Jinja exception as HTTP 500. The client must retry once with the closest
// accepted tier and remember the mapping for later turns.
func TestStream_ReasoningEffortUnsupportedRemapsAndCaches(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		effort, _ := body["reasoning_effort"].(string)
		if effort != "" && effort != "xhigh" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w,
				`{"error":{"code":500,"message":"\n------------\nWhile executing CallExpression at line 49, column 28 in source:\nError: Jinja Exception: Unexpected reasoning effort %s. Supported types are xhigh (default), medium, and low.","type":"server_error"}}`,
				effort)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + textChunk("ok", "", "stop") + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	// maxRetries > 0: a template rejection must not be retried with the same
	// body (the fallback happens once, immediately).
	c := New(srv.URL, "test-key", WithMaxRetries(3))
	req := &Request{
		Model:           "qwen-xhigh-only",
		Messages:        []Message{{Role: RoleUser, RawText: "hi"}},
		ReasoningEffort: "high",
	}
	for i := 0; i < 2; i++ {
		if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
	}
	mu.Lock()
	captured := append([]string(nil), bodies...)
	mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("requests = %d, want 3: %v", len(captured), captured)
	}
	if !strings.Contains(captured[0], `"reasoning_effort":"high"`) {
		t.Fatalf("first request = %s, want the requested tier", captured[0])
	}
	for _, body := range captured[1:] {
		if !strings.Contains(body, `"reasoning_effort":"xhigh"`) {
			t.Fatalf("fallback request = %s, want xhigh", body)
		}
	}
	if req.ReasoningEffort != "high" {
		t.Fatalf("caller request mutated: %q", req.ReasoningEffort)
	}
}

// "Disable thinking" must not be silently turned into an active tier: it maps
// onto the existing thinking_mode_unsupported contract so decision turns can
// drop the parameter and the UI can tell the user to re-enable thinking.
func TestStream_ReasoningEffortNoneUnsupportedReportsThinkingMode(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":500,"message":"Error: Jinja Exception: Unexpected reasoning effort none. Supported types are xhigh (default), medium, and low.","type":"server_error"}}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(2))
	err := c.Stream(context.Background(), &Request{Model: "qwen-xhigh-only", ReasoningEffort: "none"}, Handlers{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "thinking_mode_unsupported") {
		t.Fatalf("error = %v, want the thinking_mode_unsupported token", err)
	}
	if !ThinkingModeUnsupported(err) {
		t.Fatalf("error = %v, want ThinkingModeUnsupported to match", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestReasoningEffortSupportParsing(t *testing.T) {
	cases := []struct {
		message string
		want    []string
	}{
		{
			message: `Unexpected reasoning effort high. Supported types are xhigh (default), medium, and low.`,
			want:    []string{"xhigh", "medium", "low"},
		},
		{
			message: `unexpected reasoning effort max; supported values are low, medium`,
			want:    []string{"low", "medium"},
		},
		{message: `unexpected reasoning effort high`, want: nil},
		{message: `invalid parameter: temperature`, want: nil},
	}
	for _, tc := range cases {
		got, ok := reasoningEffortSupport(&Error{StatusCode: 500, Message: tc.message})
		if tc.want == nil {
			if ok {
				t.Errorf("reasoningEffortSupport(%q) = %v, want no match", tc.message, got)
			}
			continue
		}
		if !ok {
			t.Errorf("reasoningEffortSupport(%q) did not match", tc.message)
			continue
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("reasoningEffortSupport(%q) = %v, want %v", tc.message, got, tc.want)
		}
	}
}

func TestMapReasoningEffort(t *testing.T) {
	cases := []struct {
		requested string
		supported []string
		want      string
	}{
		{"high", []string{"xhigh", "medium", "low"}, "xhigh"},
		{"medium", []string{"xhigh", "medium", "low"}, ""},
		{"low", []string{"xhigh", "medium", "low"}, ""},
		{"minimal", []string{"low", "medium"}, "low"},
		{"max", []string{"high", "medium"}, "high"},
		{"none", []string{"xhigh", "medium", "low"}, ""},
		{"off", []string{"xhigh", "medium", "low"}, ""},
	}
	for _, tc := range cases {
		got, ok := mapReasoningEffort(tc.requested, tc.supported)
		if tc.want == "" {
			if ok {
				t.Errorf("mapReasoningEffort(%q, %v) = %q, want no remap", tc.requested, tc.supported, got)
			}
			continue
		}
		if !ok || got != tc.want {
			t.Errorf("mapReasoningEffort(%q, %v) = %q/%v, want %q", tc.requested, tc.supported, got, ok, tc.want)
		}
	}
}

// The cached tier must not leak across a model switch on the same endpoint:
// when the new template rejects it but accepts the user-selected tier again,
// the client retries with the original value and drops the stale mapping.
func TestStream_ReasoningEffortStaleCacheSelfHeals(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	switched := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		current := switched
		mu.Unlock()
		effort, _ := body["reasoning_effort"].(string)
		supported := []string{"xhigh", "medium", "low"}
		if current {
			supported = []string{"low", "medium", "high"}
		}
		reject := effort != ""
		for _, s := range supported {
			if s == effort {
				reject = false
			}
		}
		if reject {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w,
				`{"error":{"code":500,"message":"Error: Jinja Exception: Unexpected reasoning effort %s. Supported types are %s.","type":"server_error"}}`,
				effort, strings.Join(supported, ", "))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + textChunk("ok", "", "stop") + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	c := New(srv.URL, "test-key", WithMaxRetries(0))
	req := &Request{Model: "localModel", Messages: []Message{{Role: RoleUser, RawText: "hi"}}, ReasoningEffort: "high"}
	if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
		t.Fatalf("first stream: %v", err)
	}
	mu.Lock()
	switched = true
	mu.Unlock()
	if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
		t.Fatalf("second stream after model switch: %v", err)
	}
	mu.Lock()
	captured := append([]string(nil), bodies...)
	mu.Unlock()
	want := []string{"high", "xhigh", "xhigh", "high"}
	if len(captured) != len(want) {
		t.Fatalf("requests = %d, want %d: %v", len(captured), len(want), captured)
	}
	for i, effort := range want {
		needle := `"reasoning_effort":"` + effort + `"`
		if !strings.Contains(captured[i], needle) {
			t.Fatalf("request %d = %s, want %s", i, captured[i], effort)
		}
	}
}
