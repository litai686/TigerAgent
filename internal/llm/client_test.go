package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// sseServer returns an httptest server that replays the given SSE chunks and
// then [DONE].
func sseServer(t *testing.T, chunks ...string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, c := range chunks {
			_, _ = w.Write([]byte("data: " + c + "\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
}

func textChunk(content, reasoning, finish string) string {
	v := map[string]any{
		"choices": []map[string]any{
			{"delta": map[string]any{}, "finish_reason": finish},
		},
	}
	if content != "" {
		v["choices"].([]map[string]any)[0]["delta"] = map[string]any{"content": content}
	}
	if reasoning != "" {
		v["choices"].([]map[string]any)[0]["delta"] = map[string]any{"reasoning_content": reasoning}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func toolChunk(args string, finish string) string {
	v := map[string]any{
		"choices": []map[string]any{
			{
				"delta": map[string]any{
					"tool_calls": []map[string]any{
						{"index": 0, "id": "call_1", "function": map[string]any{"name": "read_file", "arguments": args}},
					},
				},
				"finish_reason": finish,
			},
		},
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func usageChunk() string {
	v := map[string]any{
		"choices": []map[string]any{},
		"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 3},
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func TestStream_TextAndReasoning(t *testing.T) {
	srv := sseServer(t,
		textChunk("", "", ""),
		textChunk("Hello ", "", ""),
		textChunk("world", "", ""),
		textChunk("", "thinking", ""),
		textChunk("", "", "stop"),
		usageChunk(),
	)
	defer srv.Close()

	c := New(srv.URL, "test-key")
	var text, reasoning strings.Builder
	var finish FinishReason
	var usage Usage
	h := Handlers{
		TextDelta:      func(_ string, s string) error { text.WriteString(s); return nil },
		ReasoningDelta: func(_ string, s string) error { reasoning.WriteString(s); return nil },
		StepFinish:     func(s StepResult) error { finish = s.FinishReason; usage = s.Usage; return nil },
	}

	req := &Request{Model: "gpt-test", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	if err := c.Stream(context.Background(), req, h); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if got := text.String(); got != "Hello world" {
		t.Errorf("text = %q, want %q", got, "Hello world")
	}
	if got := reasoning.String(); got != "thinking" {
		t.Errorf("reasoning = %q, want %q", got, "thinking")
	}
	if finish != FinishReasonStop {
		t.Errorf("finish = %q, want stop", finish)
	}
	if usage.PromptTokens != 5 || usage.CompletionTokens != 3 {
		t.Errorf("usage = %+v, want {5 3}", usage)
	}
}

// collectSplit runs a stream against srv and returns the accumulated text
// and reasoning, failing the test on any stream error.
func collectSplit(t *testing.T, srv *httptest.Server) (string, string) {
	t.Helper()
	c := New(srv.URL, "test-key")
	var text, reasoning strings.Builder
	h := Handlers{
		TextDelta:      func(_ string, s string) error { text.WriteString(s); return nil },
		ReasoningDelta: func(_ string, s string) error { reasoning.WriteString(s); return nil },
	}
	req := &Request{Model: "m", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	if err := c.Stream(context.Background(), req, h); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	return text.String(), reasoning.String()
}

// A whole <think> block arriving in a single content delta is split into
// reasoning + text, with the tags and post-tag padding dropped.
func TestStream_ThinkTagSingleChunk(t *testing.T) {
	srv := sseServer(t,
		textChunk("<think>plan the fix</think>\n\nHello world", "", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "plan the fix" {
		t.Errorf("reasoning = %q, want %q", reasoning, "plan the fix")
	}
	if text != "Hello world" {
		t.Errorf("text = %q, want %q", text, "Hello world")
	}
}

// Opening and closing tags split across chunk boundaries must still be
// recognized; held-back partial-tag bytes must not leak or get lost.
func TestStream_ThinkTagSplitAcrossChunks(t *testing.T) {
	srv := sseServer(t,
		textChunk("<th", "", ""),
		textChunk("ink>rea", "", ""),
		textChunk("soning</th", "", ""),
		textChunk("ink>\n", "", ""),
		textChunk("\nanswer", "", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "reasoning" {
		t.Errorf("reasoning = %q, want %q", reasoning, "reasoning")
	}
	if text != "answer" {
		t.Errorf("text = %q, want %q", text, "answer")
	}
}

// A <think> block whose closing tag never arrives ends the stream inside the
// block: everything (including a held-back partial closing tag) must be
// flushed to the reasoning channel, losing no bytes.
func TestStream_ThinkTagUnclosedAtEOF(t *testing.T) {
	srv := sseServer(t,
		textChunk("<think>half a thought</thi", "", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "half a thought</thi" {
		t.Errorf("reasoning = %q, want %q", reasoning, "half a thought</thi")
	}
	if text != "" {
		t.Errorf("text = %q, want empty", text)
	}
}

// A partial opening tag that never completes ("<thi" then divergence) is
// ordinary text and must be flushed as such.
func TestStream_ThinkTagFalseOpenPrefix(t *testing.T) {
	srv := sseServer(t,
		textChunk("<thi", "", ""),
		textChunk("ng> is a word", "", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "" {
		t.Errorf("reasoning = %q, want empty", reasoning)
	}
	if text != "<thing> is a word" {
		t.Errorf("text = %q, want %q", text, "<thing> is a word")
	}
}

// A literal <think> that is not at the start of the step's content is normal
// text and must pass through untouched.
func TestStream_ThinkTagMidTextNotSplit(t *testing.T) {
	srv := sseServer(t,
		textChunk("The tag ", "", ""),
		textChunk("<think>foo</think> is literal", "", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "" {
		t.Errorf("reasoning = %q, want empty", reasoning)
	}
	want := "The tag <think>foo</think> is literal"
	if text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
}

// Once reasoning_content has been seen, tag parsing is disabled: a literal
// <think> at the start of content stays in the text channel.
func TestStream_ThinkTagDisabledByReasoningContent(t *testing.T) {
	srv := sseServer(t,
		textChunk("", "real reasoning", ""),
		textChunk("<think>not a tag here", "", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "real reasoning" {
		t.Errorf("reasoning = %q, want %q", reasoning, "real reasoning")
	}
	if text != "<think>not a tag here" {
		t.Errorf("text = %q, want %q", text, "<think>not a tag here")
	}
}

func TestStream_ToolCall(t *testing.T) {
	// Arguments arrive in two pieces to exercise incremental accumulation.
	srv := sseServer(t,
		toolChunk(`{"path"`, ""),
		toolChunk(`:"/etc/hosts"}`, "tool_calls"),
		usageChunk(),
	)
	defer srv.Close()

	c := New(srv.URL, "test-key")
	var started, called bool
	var name, input string
	h := Handlers{
		ToolInputStart: func(_, n string) error { started = true; name = n; return nil },
		ToolCall: func(tc ToolCallContent) error {
			called = true
			name = tc.ToolName
			input = string(tc.Input)
			return nil
		},
		StepFinish: func(s StepResult) error {
			if s.FinishReason != FinishReasonToolCalls {
				t.Errorf("finish = %q, want tool_calls", s.FinishReason)
			}
			return nil
		},
	}

	req := &Request{Model: "gpt-test", Messages: []Message{{Role: RoleUser, RawText: "read"}}}
	if err := c.Stream(context.Background(), req, h); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if !started || !called {
		t.Fatalf("tool start/call not fired: start=%v call=%v", started, called)
	}
	if name != "read_file" {
		t.Errorf("tool name = %q, want read_file", name)
	}
	want := `{"path":"/etc/hosts"}`
	if strings.TrimSpace(input) != want {
		t.Errorf("tool input = %q, want %q", input, want)
	}
}

func TestStream_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "bad")
	h := Handlers{}
	req := &Request{Model: "m", Messages: []Message{{Role: RoleUser, RawText: "x"}}}
	err := c.Stream(context.Background(), req, h)
	if err == nil {
		t.Fatal("expected error for 500")
	}
	if e, ok := err.(*Error); !ok || !e.Retryable {
		t.Errorf("expected retryable *Error, got %v", err)
	}
}

// A stream cut mid-chunk (connection closed without [DONE] while a JSON chunk
// is still in flight) must surface as ErrStreamInterrupted, not as a bogus
// "failed to parse chunk" error, so the caller can diagnose and retry safely.
func TestStream_TruncatedChunk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"He`))
	}))
	defer srv.Close()

	c := New(srv.URL, "test-key")
	h := Handlers{
		TextDelta: func(_ string, s string) error { return nil },
	}
	req := &Request{Model: "m", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	err := c.Stream(context.Background(), req, h)
	if err == nil {
		t.Fatal("expected error for truncated stream")
	}
	if !errors.Is(err, ErrStreamInterrupted) {
		t.Errorf("expected ErrStreamInterrupted, got %v", err)
	}
	if strings.Contains(err.Error(), "failed to parse chunk") {
		t.Errorf("truncation must not surface as a JSON parse error: %v", err)
	}
}

// A stream that stalls (no data for the idle timeout) must be aborted and
// reported as ErrStreamInterrupted so callers can distinguish a dead
// connection from a provider error.
func TestStream_IdleTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: " + textChunk("hi", "", "") + "\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Stall: never send [DONE] and never close until the client hangs up.
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := New(srv.URL, "test-key", WithTimeout(100*time.Millisecond))
	h := Handlers{}
	req := &Request{Model: "m", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	err := c.Stream(context.Background(), req, h)
	if err == nil {
		t.Fatal("expected idle timeout error")
	}
	if !errors.Is(err, ErrStreamInterrupted) {
		t.Errorf("expected ErrStreamInterrupted, got %v", err)
	}
	if !strings.Contains(err.Error(), "idle timeout") {
		t.Errorf("expected idle timeout in message, got %v", err)
	}
}

// A stream that stalls mid-chunk (partial line delivered, then silence) must
// surface the real cause (idle timeout) rather than a bare truncation, since
// this is exactly the failure seen in production: a connection cut while a
// chunk is still in flight after a long silent stall.
func TestStream_IdleTimeoutMidChunk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Partial chunk with NO trailing newline, then stall forever.
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"He`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := New(srv.URL, "test-key", WithTimeout(200*time.Millisecond))
	h := Handlers{}
	req := &Request{Model: "m", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	err := c.Stream(context.Background(), req, h)
	if err == nil {
		t.Fatal("expected idle timeout error")
	}
	if !errors.Is(err, ErrStreamInterrupted) {
		t.Errorf("expected ErrStreamInterrupted, got %v", err)
	}
	if !strings.Contains(err.Error(), "idle timeout") {
		t.Errorf("expected idle timeout cause in message, got %v", err)
	}
}

// A stream that closes cleanly (EOF) after delivering content chunks but
// without ever sending [DONE] or a finish_reason chunk is indistinguishable
// from a proxy/firewall/NAT idle timeout: the connection was cut mid-generation.
// consumeSSE must surface ErrStreamInterrupted (not a silent FinishReasonStop)
// so the agent loop can discard the dangling assistant message and re-queue.
func TestStream_BareEOFWithoutDoneOrFinish(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Deliver real content deltas with NO finish_reason, then close.
		// No [DONE] sentinel is written.
		_, _ = w.Write([]byte("data: " + textChunk("Hello ", "", "") + "\n\n"))
		_, _ = w.Write([]byte("data: " + textChunk("world", "", "") + "\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "test-key")
	var text strings.Builder
	h := Handlers{
		TextDelta: func(_ string, s string) error { text.WriteString(s); return nil },
	}
	req := &Request{Model: "m", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	err := c.Stream(context.Background(), req, h)
	if err == nil {
		t.Fatal("expected ErrStreamInterrupted for bare EOF without [DONE]/finish_reason")
	}
	if !errors.Is(err, ErrStreamInterrupted) {
		t.Errorf("expected ErrStreamInterrupted, got %v", err)
	}
	// Deltas delivered before the cut still reached the handler; the error
	// signals the step is incomplete so the caller can recover safely.
	if got := text.String(); got != "Hello world" {
		t.Errorf("text = %q, want %q (deltas before the cut must still arrive)", got, "Hello world")
	}
}

// A cut right after the model started emitting a tool call (arguments still
// streaming, no finish_reason, no [DONE]) must surface as ErrStreamInterrupted
// too: the agent loop only re-queues steps matching that sentinel, so an
// unwrapped error here would end the turn instead of retrying it.
func TestStream_BareEOFWithIncompleteToolCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Tool call started (id, name and partial arguments) but the stream
		// is cut before any finish_reason chunk; [DONE] is never sent.
		_, _ = w.Write([]byte("data: " + toolChunk(`{"path"`, "") + "\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "test-key")
	var started bool
	h := Handlers{
		ToolInputStart: func(_, _ string) error { started = true; return nil },
	}
	req := &Request{Model: "m", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	err := c.Stream(context.Background(), req, h)
	if err == nil {
		t.Fatal("expected ErrStreamInterrupted for a cut mid tool call")
	}
	if !errors.Is(err, ErrStreamInterrupted) {
		t.Errorf("expected ErrStreamInterrupted, got %v", err)
	}
	if !strings.Contains(err.Error(), "incomplete tool calls") {
		t.Errorf("expected incomplete-tool-call detail in message, got %v", err)
	}
	if !started {
		t.Error("ToolInputStart must have fired before the cut")
	}
}

func TestToWire_MessageShapes(t *testing.T) {
	c := New("http://x", "")
	req := &Request{
		Model: "m",
		Messages: []Message{
			{Role: RoleSystem, RawText: "sys"},
			{Role: RoleUser, Content: []ContentPart{{Type: PartText, Text: "hi"}}},
			{Role: RoleUser, Content: []ContentPart{
				{Type: PartText, Text: "look"},
				{Type: PartImage, ImageURL: "https://x/i.png"},
			}},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "f", Input: json.RawMessage(`{"a":1}`)}}},
			{Role: RoleTool, ToolCallID: "c1", RawText: "result"},
		},
		Tools:           []Tool{{Name: "f", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		ReasoningEffort: "none",
	}
	w := c.toWire(req)
	if len(w.Messages) != 5 {
		t.Fatalf("messages = %d, want 5", len(w.Messages))
	}
	if w.Messages[0].Content != "sys" {
		t.Errorf("system content not string: %#v", w.Messages[0].Content)
	}
	// Image message must be an array with an image_url part.
	arr, ok := w.Messages[2].Content.([]wireContentPart)
	if !ok || arr[1].ImageURL == nil || arr[1].ImageURL.URL != "https://x/i.png" {
		t.Errorf("user image content wrong: %#v", w.Messages[2].Content)
	}
	if len(w.Messages[3].ToolCalls) != 1 || w.Messages[3].ToolCalls[0].Function.Arguments != `{"a":1}` {
		t.Errorf("assistant tool_calls wrong: %#v", w.Messages[3].ToolCalls)
	}
	if w.Messages[4].ToolCallID != "c1" {
		t.Errorf("tool message id wrong: %#v", w.Messages[4])
	}
	if w.Tools == nil || w.Tools[0].Function.Parameters == nil {
		t.Errorf("tools wrong: %#v", w.Tools)
	}
	data, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"reasoning_effort":"none"`) {
		t.Fatalf("wire request missing reasoning_effort=none: %s", data)
	}
}

func TestToWire_Thinking(t *testing.T) {
	c := New("http://x", "")
	cases := []struct {
		name     string
		thinking *Thinking
		want     string
	}{
		{"omitted", nil, ""},
		{"disabled", &Thinking{Type: "disabled"}, `"thinking":{"type":"disabled"}`},
		{"enabled", &Thinking{Type: "enabled"}, `"thinking":{"type":"enabled"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(c.toWire(&Request{Model: "m", Thinking: tc.thinking}))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if strings.Contains(string(data), `"thinking"`) {
					t.Fatalf("wire request unexpectedly contains thinking: %s", data)
				}
				return
			}
			if !strings.Contains(string(data), tc.want) {
				t.Fatalf("wire request missing %s: %s", tc.want, data)
			}
		})
	}
}

func newAdaptiveThinkingServer(t *testing.T, objectOnly bool) (*httptest.Server, func() []string) {
	t.Helper()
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
		if objectOnly {
			if _, ok := body["reasoning_effort"]; ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid parameter: reasoning_effort is not supported","type":"invalid_request_error"}}`))
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + textChunk("ok", "", "stop") + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

func TestStream_AdaptiveThinkingCachesReasoningEffort(t *testing.T) {
	srv, bodies := newAdaptiveThinkingServer(t, false)
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(0))
	req := &Request{Model: "adaptive-reasoning-only", Messages: []Message{{Role: RoleUser, RawText: "hi"}}, ReasoningEffort: "none"}
	if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
		t.Fatal(err)
	}
	captured := bodies()
	if len(captured) != 2 {
		t.Fatalf("requests = %d, want 2", len(captured))
	}
	for _, body := range captured {
		if !strings.Contains(body, `"reasoning_effort":"none"`) || strings.Contains(body, `"thinking"`) {
			t.Fatalf("unexpected adaptive body: %s", body)
		}
	}
}

func TestStream_AdaptiveThinkingFallsBackAndCachesThinkingObject(t *testing.T) {
	srv, bodies := newAdaptiveThinkingServer(t, true)
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(0))
	req := &Request{Model: "adaptive-thinking-object-only", Messages: []Message{{Role: RoleUser, RawText: "hi"}}, ReasoningEffort: "none"}
	for i := 0; i < 2; i++ {
		if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
			t.Fatal(err)
		}
	}
	captured := bodies()
	if len(captured) != 3 {
		t.Fatalf("requests = %d, want 3", len(captured))
	}
	if !strings.Contains(captured[0], `"reasoning_effort":"none"`) {
		t.Fatalf("first request = %s, want reasoning_effort probe", captured[0])
	}
	for _, body := range captured[1:] {
		if strings.Contains(body, `"reasoning_effort"`) || !strings.Contains(body, `"thinking":{"type":"disabled"}`) {
			t.Fatalf("unexpected fallback body: %s", body)
		}
	}
}

// Adaptive-only thinking models (MiniMax M3.1) reject thinking.disabled and
// reasoning_effort=none but accept a reduced effort. The client must downgrade
// to reasoning_effort=low and remember that decision instead of failing the
// call (tool-result compression used to lose its summary to this rejection).
func TestStream_AdaptiveThinkingFallsBackToLowEffort(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		reject := func() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid params, model \"adaptive-low-only\" requires adaptive thinking; thinking.type=\"disabled\" (including reasoning.effort=none) is not allowed (2013)","type":"bad_request_error"}}`))
		}
		if _, ok := body["thinking"]; ok {
			reject()
			return
		}
		if effort, _ := body["reasoning_effort"].(string); strings.EqualFold(effort, "none") {
			reject()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + textChunk("ok", "", "stop") + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(0))
	req := &Request{Model: "adaptive-low-only", Messages: []Message{{Role: RoleUser, RawText: "hi"}}, ReasoningEffort: "none"}
	for i := 0; i < 2; i++ {
		if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
	}
	mu.Lock()
	captured := append([]string(nil), bodies...)
	mu.Unlock()
	// First call probes none → thinking.disabled → low; the second reuses the
	// cached low style without paying the two rejected probes again.
	if len(captured) != 4 {
		t.Fatalf("requests = %d, want 4", len(captured))
	}
	for _, i := range []int{2, 3} {
		if !strings.Contains(captured[i], `"reasoning_effort":"low"`) || strings.Contains(captured[i], `"thinking"`) {
			t.Fatalf("request %d = %s, want reasoning_effort=low", i, captured[i])
		}
	}

	// The tool-result compressor asks with thinking.disabled (no effort field);
	// it must reach the same low-effort downgrade.
	thinkingReq := &Request{
		Model:    "adaptive-low-only-thinking-object",
		Messages: []Message{{Role: RoleUser, RawText: "hi"}},
		Thinking: &Thinking{Type: "disabled"},
	}
	if err := c.Stream(context.Background(), thinkingReq, Handlers{}); err != nil {
		t.Fatalf("thinking.disabled request: %v", err)
	}
	mu.Lock()
	last := bodies[len(bodies)-1]
	mu.Unlock()
	if !strings.Contains(last, `"reasoning_effort":"low"`) || strings.Contains(last, `"thinking"`) {
		t.Fatalf("last request = %s, want reasoning_effort=low", last)
	}
}

func TestStream_AdaptiveThinkingFallsBackOnGenericInvalidRequest(t *testing.T) {
	var requests int
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		requests++
		bodies = append(bodies, string(raw))
		mu.Unlock()
		if _, ok := body["reasoning_effort"]; ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Upstream request failed: [invalid_request_error] invalid request","type":"invalid_request_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + textChunk("ok", "", "stop") + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(0))
	req := &Request{Model: "adaptive-generic-invalid", Messages: []Message{{Role: RoleUser, RawText: "hi"}}, ReasoningEffort: "none"}
	if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if !strings.Contains(bodies[0], `"reasoning_effort":"none"`) {
		t.Fatalf("first request = %s, want reasoning_effort probe", bodies[0])
	}
	if strings.Contains(bodies[1], `"reasoning_effort"`) || !strings.Contains(bodies[1], `"thinking":{"type":"disabled"}`) {
		t.Fatalf("fallback request = %s, want thinking.disabled", bodies[1])
	}
}

func TestStream_AdaptiveThinkingIgnoresManagedExtraBody(t *testing.T) {
	srv, bodies := newAdaptiveThinkingServer(t, true)
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(0), WithExtraBody(map[string]any{"reasoning_effort": "medium"}))
	req := &Request{Model: "adaptive-extra-body", Messages: []Message{{Role: RoleUser, RawText: "hi"}}, ReasoningEffort: "none"}
	if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
		t.Fatal(err)
	}
	captured := bodies()
	if len(captured) != 2 {
		t.Fatalf("requests = %d, want 2", len(captured))
	}
	if !strings.Contains(captured[0], `"reasoning_effort":"none"`) || strings.Contains(captured[0], `"medium"`) {
		t.Fatalf("adaptive request should use managed style, got: %s", captured[0])
	}
	if strings.Contains(captured[1], `"reasoning_effort"`) {
		t.Fatalf("fallback request kept managed extra_body field: %s", captured[1])
	}
	if !strings.Contains(captured[1], `"thinking":{"type":"disabled"}`) {
		t.Fatalf("fallback body missing thinking.disabled: %s", captured[1])
	}
}

func TestStream_AdaptiveThinkingReportsBothUnsupported(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		message := "invalid parameter: reasoning_effort is not supported"
		if _, ok := body["thinking"]; ok {
			message = "invalid parameter: thinking is not supported"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(fmt.Sprintf(`{"error":{"message":%q,"type":"invalid_request_error"}}`, message)))
	}))
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(0))
	err := c.Stream(context.Background(), &Request{Model: "adaptive-both-unsupported", ReasoningEffort: "none"}, Handlers{})
	if err == nil {
		t.Fatal("expected combined thinking compatibility error")
	}
	message := err.Error()
	if !strings.Contains(message, "failed to disable thinking for model") ||
		!strings.Contains(message, "adaptive-both-unsupported") ||
		!strings.Contains(message, "neither reasoning_effort=none nor thinking.disabled") ||
		!strings.Contains(message, "first error") ||
		!strings.Contains(message, "fallback error") ||
		!strings.Contains(message, "low error") {
		t.Fatalf("unexpected compatibility error: %s", message)
	}
	// 前端按这个 token 分类并提示"本模型不支持关闭思考"，改文案必须保留它
	if !strings.Contains(message, "thinking_mode_unsupported") {
		t.Fatalf("compatibility error lost its classification token: %s", message)
	}
	// Two disable spellings plus the low-effort downgrade.
	if requests != 3 {
		t.Fatalf("requests = %d, want 3", requests)
	}
}

func TestStream_AdaptiveThinkingDoesNotRetryUnrelatedBadRequest(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid value for temperature: none","type":"invalid_request_error"}}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(0))
	err := c.Stream(context.Background(), &Request{Model: "adaptive-unrelated-400", ReasoningEffort: "none"}, Handlers{})
	if err == nil {
		t.Fatal("expected error")
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

// A 400 that mentions credentials (or other non-thinking parameters) must not
// be mistaken for a rejected thinking-disable style, otherwise the client
// repeats a request that can never succeed.
func TestStream_AdaptiveThinkingDoesNotRetryCredentialError(t *testing.T) {
	for _, message := range []string{
		`invalid api key`,
		`authentication failed: invalid credentials`,
	} {
		t.Run(message, func(t *testing.T) {
			var requests int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(fmt.Sprintf(`{"error":{"message":%q,"type":"invalid_request_error"}}`, message)))
			}))
			defer srv.Close()
			c := New(srv.URL, "test-key", WithMaxRetries(0))
			err := c.Stream(context.Background(), &Request{Model: "adaptive-credential-400", ReasoningEffort: "none"}, Handlers{})
			if err == nil {
				t.Fatal("expected error")
			}
			if requests != 1 {
				t.Fatalf("requests = %d, want 1", requests)
			}
		})
	}
}

// The combined compatibility error is user visible: keep it on one line and
// bounded even when the provider returns a long error body.
func TestStream_AdaptiveThinkingCombinedErrorStaysBounded(t *testing.T) {
	long := strings.Repeat("invalid parameter: ", 40)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		message := long + "reasoning_effort is not supported"
		if _, ok := body["thinking"]; ok {
			message = long + "thinking is not supported"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(fmt.Sprintf(`{"error":{"message":%q,"type":"invalid_request_error"}}`, message)))
	}))
	defer srv.Close()
	c := New(srv.URL, "test-key", WithMaxRetries(0))
	err := c.Stream(context.Background(), &Request{Model: "adaptive-long-error", ReasoningEffort: "none"}, Handlers{})
	if err == nil {
		t.Fatal("expected combined thinking compatibility error")
	}
	message := err.Error()
	if strings.Contains(message, "\n") {
		t.Fatalf("combined error should be single line: %s", message)
	}
	if len(message) > 600 {
		t.Fatalf("combined error not bounded (%d bytes): %s", len(message), message)
	}
	if !strings.Contains(message, "first error") || !strings.Contains(message, "fallback error") {
		t.Fatalf("combined error lost its two causes: %s", message)
	}
}

// headerCaptureServer is an httptest server that records the x-opencode-session
// (and Authorization) headers from every request and replies with a minimal SSE
// stream so the client's stream machinery completes without error.
type headerCaptureServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	sessions []string
	auths    []string
}

func newHeaderCaptureServer(t *testing.T) *headerCaptureServer {
	t.Helper()
	hc := &headerCaptureServer{}
	hc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hc.mu.Lock()
		hc.sessions = append(hc.sessions, r.Header.Get("x-opencode-session"))
		hc.auths = append(hc.auths, r.Header.Get("Authorization"))
		hc.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: " + textChunk("ok", "", "stop") + "\n\n"))
		_, _ = w.Write([]byte("data: " + usageChunk() + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	return hc
}

func (h *headerCaptureServer) close() { h.srv.Close() }

func streamOnce(t *testing.T, c *Client) {
	t.Helper()
	var finish FinishReason
	h := Handlers{StepFinish: func(s StepResult) error { finish = s.FinishReason; return nil }}
	req := &Request{Model: "m", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
	if err := c.Stream(context.Background(), req, h); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if finish != FinishReasonStop {
		t.Fatalf("finish = %q, want stop", finish)
	}
}

// newOpenCodeRoutedClient builds a Client whose baseURL host is "opencode.ai"
// (so the opencode-session auto-detection triggers) but whose HTTP transport
// routes the connection back to the local test server on 127.0.0.1. This
// lets end-to-end tests exercise the production host-based detection logic
// without depending on real DNS for opencode.ai.
func newOpenCodeRoutedClient(t *testing.T, hc *headerCaptureServer, apiKey string) *Client {
	t.Helper()
	addr := hc.srv.Listener.Addr().(*net.TCPAddr)
	baseURL := fmt.Sprintf("http://opencode.ai:%d", addr.Port)
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return net.Dial("tcp", addr.String())
		},
	}
	return New(baseURL, apiKey, WithHTTPClient(&http.Client{Transport: transport}))
}

func TestNeedsOpenCodeSession(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want bool
	}{
		{"opencode.ai root", "https://opencode.ai/v1", true},
		{"opencode.ai console go", "https://opencode.ai/zen/go/v1", true},
		{"subdomain", "https://api.opencode.ai/v1", true},
		{"uppercase host", "https://OpenCode.AI/v1", true},
		{"localhost", "http://127.0.0.1:8080/v1", false},
		{"unrelated provider", "https://api.openai.com/v1", false},
		{"wanjiedata (user's other provider)", "https://maas-openapi.wanjiedata.com/api/v1", false},
		{"path only, wrong host", "https://example.com/zen/go/v1", false},
		{"empty", "", false},
		{"unparseable", "://bad", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := needsOpenCodeSession(tc.url); got != tc.want {
				t.Errorf("needsOpenCodeSession(%q) = %v, want %v", tc.url, got, tc.want)
			}
		})
	}
}

func TestStream_OpenCodeSessionHeaderAuto(t *testing.T) {
	hc := newHeaderCaptureServer(t)
	defer hc.close()

	// Host "opencode.ai" → New auto-enables x-opencode-session and
	// generates a stable UUID per Client. Traffic is routed to the local
	// test server via the custom transport.
	c := newOpenCodeRoutedClient(t, hc, "test-key")
	if name := c.SessionHeaderName(); name != "x-opencode-session" {
		t.Fatalf("SessionHeaderName = %q, want x-opencode-session", name)
	}
	id := c.SessionID()
	if id == "" {
		t.Fatal("SessionID is empty")
	}

	streamOnce(t, c)
	streamOnce(t, c)
	streamOnce(t, c)

	if len(hc.sessions) != 3 {
		t.Fatalf("captured %d requests, want 3", len(hc.sessions))
	}
	for i, got := range hc.sessions {
		if got != id {
			t.Errorf("request %d: x-opencode-session = %q, want stable %q", i, got, id)
		}
	}
}

func TestStream_OpenCodeSessionHeaderOverride(t *testing.T) {
	hc := newHeaderCaptureServer(t)
	defer hc.close()

	c := newOpenCodeRoutedClient(t, hc, "test-key")
	autoID := c.SessionID()
	if autoID == "" {
		t.Fatal("SessionID is empty")
	}

	const convID = "conv-stable-id-123"
	req := &Request{
		Model:    "m",
		Messages: []Message{{Role: RoleUser, RawText: "hi"}},
		Headers:  map[string]string{"x-opencode-session": convID},
	}
	var finish FinishReason
	h := Handlers{StepFinish: func(s StepResult) error { finish = s.FinishReason; return nil }}
	if err := c.Stream(context.Background(), req, h); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if finish != FinishReasonStop {
		t.Fatalf("finish = %q, want stop", finish)
	}
	if len(hc.sessions) != 1 || hc.sessions[0] != convID {
		t.Errorf("x-opencode-session = %v, want [%q] (per-request override must beat auto UUID)", hc.sessions, convID)
	}
}

func TestStream_NoOpenCodeHeaderWhenEndpointUnrelated(t *testing.T) {
	hc := newHeaderCaptureServer(t)
	defer hc.close()

	// baseURL host is 127.0.0.1 (not opencode.ai) → no auto-injection.
	c := New(hc.srv.URL, "test-key")
	if name := c.SessionHeaderName(); name != "" {
		t.Errorf("SessionHeaderName = %q, want empty", name)
	}

	streamOnce(t, c)

	if len(hc.sessions) != 1 {
		t.Fatalf("captured %d requests, want 1", len(hc.sessions))
	}
	if got := hc.sessions[0]; got != "" {
		t.Errorf("x-opencode-session = %q, want empty (non-opencode endpoint)", got)
	}
}

func TestStream_RequestHeadersMergedOnTopOfClientHeaders(t *testing.T) {
	hc := newHeaderCaptureServer(t)
	defer hc.close()

	c := New(hc.srv.URL, "test-key", WithHeaders(map[string]string{
		"X-Trace-Id": "static-1",
	}))
	req := &Request{
		Model:    "m",
		Messages: []Message{{Role: RoleUser, RawText: "hi"}},
		Headers:  map[string]string{"X-Request-Id": "dyn-1"},
	}
	var seenStatic, seenRequest string
	hc.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenStatic = r.Header.Get("X-Trace-Id")
		seenRequest = r.Header.Get("X-Request-Id")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: " + textChunk("ok", "", "stop") + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})

	if err := c.Stream(context.Background(), req, Handlers{}); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if seenStatic != "static-1" {
		t.Errorf("static header missing: %q", seenStatic)
	}
	if seenRequest != "dyn-1" {
		t.Errorf("request header missing: %q", seenRequest)
	}
}

// reasoningAliasChunk is the SenseNova spelling: the chain-of-thought arrives
// in "reasoning" instead of "reasoning_content".
func reasoningAliasChunk(text, finish string) string {
	v := map[string]any{
		"choices": []map[string]any{
			{"delta": map[string]any{"reasoning": text}, "finish_reason": finish},
		},
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// The alias field must reach the reasoning channel and stay out of the text
// channel, across several chunks.
func TestStream_ReasoningAlias(t *testing.T) {
	srv := sseServer(t,
		reasoningAliasChunk("the plan", ""),
		textChunk("answer", "", ""),
		reasoningAliasChunk(" continues", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "the plan continues" {
		t.Errorf("reasoning = %q, want %q", reasoning, "the plan continues")
	}
	if text != "answer" {
		t.Errorf("text = %q, want %q", text, "answer")
	}
}

// Seeing the alias disables <think> tag parsing exactly like reasoning_content
// does: a literal tag stays in the text channel.
func TestStream_ReasoningAliasDisablesThinkTags(t *testing.T) {
	srv := sseServer(t,
		reasoningAliasChunk("real reasoning", ""),
		textChunk("<think>literal</think>", "", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "real reasoning" {
		t.Errorf("reasoning = %q, want %q", reasoning, "real reasoning")
	}
	if text != "<think>literal</think>" {
		t.Errorf("text = %q, want %q", text, "<think>literal</think>")
	}
}

// When a gateway mirrors the same text into both fields, only
// reasoning_content is emitted, so thinking is never duplicated.
func TestStream_ReasoningAliasPrefersReasoningContent(t *testing.T) {
	srv := sseServer(t,
		`{"choices":[{"delta":{"reasoning_content":"kept","reasoning":"discarded"},"finish_reason":""}]}`,
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	_, reasoning := collectSplit(t, srv)
	if reasoning != "kept" {
		t.Errorf("reasoning = %q, want %q", reasoning, "kept")
	}
}

// A non-string "reasoning" payload is ignored rather than failing the chunk:
// the stream must survive providers that redefine the key.
func TestStream_ReasoningAliasNonStringIgnored(t *testing.T) {
	srv := sseServer(t,
		`{"choices":[{"delta":{"reasoning":{"summary":"x"}},"finish_reason":""}]}`,
		textChunk("ok", "", ""),
		textChunk("", "", "stop"),
	)
	defer srv.Close()
	text, reasoning := collectSplit(t, srv)
	if reasoning != "" {
		t.Errorf("reasoning = %q, want empty", reasoning)
	}
	if text != "ok" {
		t.Errorf("text = %q, want %q", text, "ok")
	}
}

// TestStream_PromptCacheAccounting locks prompt-cache reporting. Both provider
// shapes must map onto Usage.CachedTokens, because that field is the only
// evidence that the stable request prefix is being served from cache: without
// it a broken prefix (cache never hits) looks exactly like a healthy one and
// the full prompt is re-billed at the uncached input rate.
func TestStream_PromptCacheAccounting(t *testing.T) {
	cases := []struct {
		name  string
		usage map[string]any
		want  Usage
	}{
		{
			name: "openai prompt_tokens_details.cached_tokens",
			usage: map[string]any{
				"prompt_tokens": 100, "completion_tokens": 7,
				"prompt_tokens_details": map[string]any{"cached_tokens": 80},
			},
			want: Usage{PromptTokens: 100, CompletionTokens: 7, CachedTokens: 80},
		},
		{
			name: "deepseek prompt_cache_hit_tokens",
			usage: map[string]any{
				"prompt_tokens": 100, "completion_tokens": 7,
				"prompt_cache_hit_tokens": 64,
			},
			want: Usage{PromptTokens: 100, CompletionTokens: 7, CachedTokens: 64},
		},
		{
			name:  "provider without cache reporting",
			usage: map[string]any{"prompt_tokens": 100, "completion_tokens": 7},
			want:  Usage{PromptTokens: 100, CompletionTokens: 7},
		},
		{
			name: "cached above prompt is clamped",
			usage: map[string]any{
				"prompt_tokens": 10, "completion_tokens": 7,
				"prompt_cache_hit_tokens": 42,
			},
			want: Usage{PromptTokens: 10, CompletionTokens: 7, CachedTokens: 10},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			usage, err := json.Marshal(map[string]any{"choices": []any{}, "usage": tc.usage})
			if err != nil {
				t.Fatalf("marshal usage chunk: %v", err)
			}
			srv := sseServer(t, textChunk("", "", "stop"), string(usage))
			defer srv.Close()

			c := New(srv.URL, "test-key")
			var got Usage
			h := Handlers{
				StepFinish: func(s StepResult) error { got = s.Usage; return nil },
			}
			req := &Request{Model: "gpt-test", Messages: []Message{{Role: RoleUser, RawText: "hi"}}}
			if err := c.Stream(context.Background(), req, h); err != nil {
				t.Fatalf("stream error: %v", err)
			}
			if got != tc.want {
				t.Errorf("usage = %+v, want %+v", got, tc.want)
			}
		})
	}
}
