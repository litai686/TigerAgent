package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Default values for the client.
const (
	defaultMaxRetries = 3
	defaultTimeout    = 5 * time.Minute
	defaultAPIPath    = "/chat/completions"
)

// Client talks to an OpenAI-compatible /chat/completions endpoint.
type Client struct {
	baseURL    string
	apiPath    string
	apiKey     string
	headers    map[string]string
	extraBody  map[string]any
	httpClient *http.Client
	maxRetries int
	timeout    time.Duration
}

// Option configures a Client.
type Option func(*Client)

// WithAPIKey overrides the bearer token / API key.
func WithAPIKey(key string) Option { return func(c *Client) { c.apiKey = key } }

// WithBaseURL overrides the provider base URL (e.g. https://api.openai.com/v1).
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = u } }

// WithHeaders adds static headers sent with every request (e.g. custom auth).
func WithHeaders(h map[string]string) Option {
	return func(c *Client) {
		for k, v := range h {
			c.headers[k] = v
		}
	}
}

// WithExtraBody merges arbitrary JSON fields into every request body. Useful
// for provider-specific extensions (reasoning flags, etc.).
func WithExtraBody(b map[string]any) Option {
	return func(c *Client) {
		for k, v := range b {
			c.extraBody[k] = v
		}
	}
}

// WithHTTPClient injects a custom *http.Client (e.g. for logging / proxies).
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.httpClient = h }
}

// WithMaxRetries sets the maximum number of retries on retryable failures.
func WithMaxRetries(n int) Option { return func(c *Client) { c.maxRetries = n } }

// WithTimeout sets the per-request timeout.
func WithTimeout(d time.Duration) Option { return func(c *Client) { c.timeout = d } }

// New constructs an OpenAI-compatible Client. baseURL should be the API root
// (e.g. https://api.openai.com/v1); apiKey may be empty for unauthenticated
// local endpoints.
func New(baseURL, apiKey string, opts ...Option) *Client {
	c := &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		apiPath:    defaultAPIPath,
		apiKey:     apiKey,
		headers:    map[string]string{},
		extraBody:  map[string]any{},
		httpClient: &http.Client{Timeout: defaultTimeout},
		maxRetries: defaultMaxRetries,
		timeout:    defaultTimeout,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Stream sends req and invokes the handlers as events arrive. It blocks until
// the stream completes, is cancelled via ctx, or a handler/transport error
// occurs. StepFinish is always invoked exactly once on a successful stream.
func (c *Client) Stream(ctx context.Context, req *Request, h Handlers) error {
	req.Stream = true
	if req.StreamOptions == nil {
		req.StreamOptions = &StreamOptions{IncludeUsage: true}
	}

	body, err := c.buildBody(c.toWire(req))
	if err != nil {
		return err
	}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			delay := backoff(attempt)
			if h.Retry != nil {
				h.Retry(&Error{Message: lastErr.Error(), Retryable: true}, delay.Seconds())
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}

		step, err := c.doStream(ctx, body, h)
		if err != nil {
			lastErr = err
			if !isRetryable(err) {
				return err
			}
			continue
		}
		if h.StepFinish != nil {
			if ferr := h.StepFinish(step); ferr != nil {
				return ferr
			}
		}
		return nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("llm: stream failed after %d retries", c.maxRetries)
	}
	return lastErr
}

// buildBody merges the wire request with any configured extra body fields and
// marshals to JSON.
func (c *Client) buildBody(req any) ([]byte, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, &Error{Message: fmt.Sprintf("failed to marshal request: %v", err)}
	}
	if len(c.extraBody) == 0 {
		return raw, nil
	}
	merged, err := mergeJSON(raw, c.extraBody)
	if err != nil {
		return nil, err
	}
	return merged, nil
}

// doStream performs a single HTTP request and processes the SSE stream.
func (c *Client) doStream(ctx context.Context, body []byte, h Handlers) (StepResult, error) {
	url := c.baseURL + c.apiPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return StepResult{}, &Error{Message: fmt.Sprintf("failed to build request: %v", err)}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.apiKey != "" {
		if strings.HasPrefix(c.apiKey, "Bearer ") {
			httpReq.Header.Set("Authorization", c.apiKey)
		} else {
			httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
	}
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return StepResult{}, &Error{Message: fmt.Sprintf("request failed: %v", err), Retryable: true}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return StepResult{}, readError(resp)
	}

	return c.consumeSSE(resp.Body, h)
}

// consumeSSE reads the event stream, dispatches to handlers, and returns the
// final StepResult.
func (c *Client) consumeSSE(r io.Reader, h Handlers) (StepResult, error) {
	reader := bufio.NewReader(r)
	var step StepResult

	// Accumulators for tool calls streamed across multiple chunks.
	toolAcc := map[int]*toolCallAcc{}

	for {
		line, err := readSSELine(reader)
		if err != nil {
			if err == io.EOF {
				break
			}
			return step, &Error{Message: fmt.Sprintf("stream read error: %v", err)}
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, ":") {
			// Comment / keep-alive line.
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var chunk openAIChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return step, &Error{Message: fmt.Sprintf("failed to parse chunk: %v", err)}
		}

		// Usage may arrive on the final chunk.
		if chunk.Usage != nil {
			step.Usage = Usage{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
			}
		}

		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		delta := choice.Delta

		// Reasoning (DeepSeek / Qwen style: reasoning_content).
		if delta.Reasoning != "" {
			if h.ReasoningDelta != nil {
				if e := h.ReasoningDelta("", delta.Reasoning); e != nil {
					return step, e
				}
			}
		}

		// Text content.
		if delta.Content != "" {
			if h.TextDelta != nil {
				if e := h.TextDelta("", delta.Content); e != nil {
					return step, e
				}
			}
			step.Content = appendText(step.Content, delta.Content)
		}

		// Tool calls (may be split across chunks by index).
		for _, tc := range delta.ToolCalls {
			acc, ok := toolAcc[tc.Index]
			if !ok {
				acc = &toolCallAcc{index: tc.Index, id: tc.ID, name: tc.Function.Name}
				toolAcc[tc.Index] = acc
				if acc.name != "" && h.ToolInputStart != nil {
					if e := h.ToolInputStart(acc.id, acc.name); e != nil {
						return step, e
					}
				}
			}
			if tc.ID != "" {
				acc.id = tc.ID
			}
			if tc.Function.Name != "" {
				if acc.name == "" && h.ToolInputStart != nil {
					if e := h.ToolInputStart(acc.id, tc.Function.Name); e != nil {
						return step, e
					}
				}
				acc.name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				acc.args.WriteString(tc.Function.Arguments)
			}
		}

		// Finish reason (only on the terminal chunk).
		if choice.FinishReason != "" {
			step.FinishReason = mapFinishReason(choice.FinishReason)
			// Flush accumulated tool calls in index order.
			idxs := make([]int, 0, len(toolAcc))
			for i := range toolAcc {
				idxs = append(idxs, i)
			}
			sort.Ints(idxs)
			for _, i := range idxs {
				acc := toolAcc[i]
				input := compactJSON(acc.args.String())
				if h.ToolCall != nil {
					if e := h.ToolCall(ToolCallContent{
						ToolCallID: acc.id,
						ToolName:   acc.name,
						Input:      input,
					}); e != nil {
						return step, e
					}
				}
			}
		}
	}

	if step.FinishReason == "" {
		step.FinishReason = FinishReasonStop
	}
	return step, nil
}

// ---- streaming helpers ----

type toolCallAcc struct {
	index int
	id    string
	name  string
	args  strings.Builder
}

// readSSELine reads a single logical SSE line (a "data:" line may be preceded
// by "data:" — we already strip that in the caller). It returns the raw line
// content after the "data:" prefix handling is done by the caller; here we
// just read until newline, tolerating "\r\n".
func readSSELine(r *bufio.Reader) (string, error) {
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			return line, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// ---- OpenAI wire types ----

type openAIChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			ToolCalls []struct {
				Index    int `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// ---- error handling ----

func readError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = resp.Status
	}
	retryable := resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
	return &Error{
		StatusCode: resp.StatusCode,
		Title:      resp.Status,
		Message:    msg,
		Retryable:  retryable,
	}
}

func isRetryable(err error) bool {
	if e, ok := err.(*Error); ok {
		return e.Retryable
	}
	return false
}

func backoff(attempt int) time.Duration {
	// Exponential backoff with a cap: 1s, 2s, 4s, ...
	base := math.Pow(2, float64(attempt-1))
	d := time.Duration(base) * time.Second
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

// ---- small utilities ----

func mapFinishReason(r string) FinishReason {
	switch r {
	case "stop":
		return FinishReasonStop
	case "length":
		return FinishReasonLength
	case "tool_calls", "function_call":
		return FinishReasonToolCalls
	default:
		return FinishReasonUnknown
	}
}

func appendText(parts []ContentPart, s string) []ContentPart {
	if len(parts) > 0 && parts[len(parts)-1].Type == PartText {
		parts[len(parts)-1].Text += s
		return parts
	}
	return append(parts, ContentPart{Type: PartText, Text: s})
}

// compactJSON returns the input unchanged if it's empty, otherwise ensures it
// is valid compact JSON. OpenAI streams arguments as raw JSON, so we keep it
// as-is; if empty we return an empty object.
func compactJSON(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}

// mergeJSON overlays b (a map) on top of base (a JSON object) and returns the
// merged object as compact JSON.
func mergeJSON(base []byte, b map[string]any) ([]byte, error) {
	var baseMap map[string]any
	if err := json.Unmarshal(base, &baseMap); err != nil {
		return nil, &Error{Message: fmt.Sprintf("failed to parse request for merge: %v", err)}
	}
	for k, v := range b {
		baseMap[k] = v
	}
	out, err := json.Marshal(baseMap)
	if err != nil {
		return nil, &Error{Message: fmt.Sprintf("failed to marshal merged request: %v", err)}
	}
	return out, nil
}
