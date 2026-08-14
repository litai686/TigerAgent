package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
		Tools: []Tool{{Name: "f", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`)}},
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
	if len(w.Tools) != 1 || w.Tools[0].Function.Parameters == nil {
		t.Errorf("tools wrong: %#v", w.Tools)
	}
}
