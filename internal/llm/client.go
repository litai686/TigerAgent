package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tigerAgent/tigerAgent/internal/httpproxy"
)

// Default values for the client.
const (
	defaultMaxRetries = 3
	// defaultIdleTimeout is the maximum gap between consecutive SSE chunks.
	// Local models loading a 40k+ context can stay silent for several minutes
	// before the first token, so a short idle timeout aborts healthy turns with
	// a misleading "stream idle timeout" error. 10 minutes is generous enough
	// for that prompt-processing phase while still bounding a truly dead
	// connection. Providers can override it via WithTimeout (or disable it with
	// a non-positive duration).
	defaultIdleTimeout = 10 * time.Minute
	defaultAPIPath     = "/chat/completions"
)

// ErrStreamInterrupted is returned when an SSE stream ends before a terminal
// marker ([DONE] or a finish chunk): the connection was cut mid-chunk (idle
// timeout, connection reset, proxy drop) or the server closed without a clean
// end. It is a plain error (not *Error), so client.Stream does NOT retry it:
// a retry would replay already-delivered deltas into the handler callbacks
// (duplicating content in the caller's accumulated output). The agent loop
// recognizes it and re-queues the step with a fresh assistant message instead.
var ErrStreamInterrupted = errors.New("llm: stream interrupted")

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

	opencodeSessionHeader string
	opencodeSessionID     string
}

type Option func(*Client)

func WithHeaders(h map[string]string) Option {
	return func(c *Client) {
		for k, v := range h {
			c.headers[k] = v
		}
	}
}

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

// WithTimeout sets the idle timeout for streaming responses: the maximum gap
// allowed between consecutive chunks. A stalled stream (server alive but not
// producing tokens) is aborted after this duration, while a slow but active
// stream may run for any length of time. Pass <=0 to disable the idle timeout.
func WithTimeout(d time.Duration) Option { return func(c *Client) { c.timeout = d } }

// IdleTimeout returns the configured idle timeout. It is primarily useful for
// callers that build a Client from Options and want to confirm the effective
// value (e.g. after translating a provider config field).
func (c *Client) IdleTimeout() time.Duration { return c.timeout }

// needsOpenCodeSession reports whether requests to rawURL should carry the
// x-opencode-session header. The header is required by opencode's gateway
// (host opencode.ai, e.g. Console Go at opencode.ai/zen/go) for sticky
// routing; without it the gateway rejects requests with MissingSessionID.
// Detection is host-based rather than path-based so it keeps working if
// opencode adds new path prefixes or users route through a proxy whose URL
// shape differs from the canonical /zen/go/v1 form.
func needsOpenCodeSession(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.Contains(strings.ToLower(u.Host), "opencode.ai")
}

func New(baseURL, apiKey string, opts ...Option) *Client {
	c := &Client{
		baseURL:   strings.TrimRight(baseURL, "/"),
		apiPath:   defaultAPIPath,
		apiKey:    apiKey,
		headers:   map[string]string{},
		extraBody: map[string]any{},
		httpClient: func() *http.Client {
			t := http.DefaultTransport.(*http.Transport).Clone()
			t.Proxy = httpproxy.ProxyFunc()
			return &http.Client{Timeout: 0, Transport: t}
		}(),
		maxRetries: defaultMaxRetries,
		timeout:    defaultIdleTimeout,
	}
	if needsOpenCodeSession(c.baseURL) {
		c.opencodeSessionHeader = "x-opencode-session"
		c.opencodeSessionID = uuid.NewString()
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *Client) SessionHeaderName() string { return c.opencodeSessionHeader }

func (c *Client) SessionID() string { return c.opencodeSessionID }

const (
	thinkingStyleReasoning = "reasoning_effort"
	thinkingStyleObject    = "thinking_object"
	thinkingStyleLow       = "reasoning_effort_low"
)

var thinkingStyleCache sync.Map

var structuredOutputCache sync.Map

func structuredOutputKey(baseURL, model string) string {
	return "response_format\x00" + thinkingStyleKey(baseURL, model)
}

func structuredOutputUnsupported(baseURL, model string) bool {
	v, ok := structuredOutputCache.Load(structuredOutputKey(baseURL, model))
	if !ok {
		return false
	}
	unsupported, _ := v.(bool)
	return unsupported
}

func markStructuredOutputUnsupported(baseURL, model string) {
	structuredOutputCache.Store(structuredOutputKey(baseURL, model), true)
}

func thinkingStyleKey(baseURL, model string) string {
	return baseURL + "\x00" + model
}

var reasoningEffortFallback sync.Map

type reasoningEffortMapping struct {
	effort string
	stored time.Time
}

const reasoningEffortCacheTTL = 30 * time.Minute

func loadReasoningEffortFallback(baseURL, model, requested string) (string, bool) {
	key := reasoningEffortFallbackKey(baseURL, model, requested)
	v, ok := reasoningEffortFallback.Load(key)
	if !ok {
		return "", false
	}
	mapping, ok := v.(reasoningEffortMapping)
	if !ok || time.Since(mapping.stored) > reasoningEffortCacheTTL {
		reasoningEffortFallback.Delete(key)
		return "", false
	}
	return mapping.effort, true
}

func storeReasoningEffortFallback(baseURL, model, requested, mapped string) {
	reasoningEffortFallback.Store(reasoningEffortFallbackKey(baseURL, model, requested), reasoningEffortMapping{
		effort: mapped,
		stored: time.Now(),
	})
}

var reasoningEffortRank = map[string]int{
	"none":    0,
	"off":     0,
	"minimal": 1,
	"low":     2,
	"medium":  3,
	"high":    4,
	"xhigh":   5,
	"max":     6,
}

func reasoningEffortFallbackKey(baseURL, model, requested string) string {
	return "reasoning_effort\x00" + thinkingStyleKey(baseURL, model) + "\x00" +
		strings.ToLower(strings.TrimSpace(requested))
}

func reasoningEffortSupport(err error) ([]string, bool) {
	var providerErr *Error
	if !errors.As(err, &providerErr) {
		return nil, false
	}
	text := strings.ToLower(providerErr.Title + " " + providerErr.Message)
	if !strings.Contains(text, "unexpected reasoning effort") {
		return nil, false
	}
	marker := "supported types are"
	idx := strings.Index(text, marker)
	if idx < 0 {
		marker = "supported values are"
		idx = strings.Index(text, marker)
	}
	if idx < 0 {
		return nil, false
	}
	tail := text[idx+len(marker):]
	if cut := strings.IndexAny(tail, "\"\n"); cut >= 0 {
		tail = tail[:cut]
	}
	var supported []string
	for _, part := range strings.FieldsFunc(tail, func(r rune) bool {
		return r == ',' || r == '.' || r == ';'
	}) {
		part = strings.TrimSpace(part)
		part = strings.TrimPrefix(part, "and ")
		if cut := strings.IndexByte(part, '('); cut >= 0 {
			part = strings.TrimSpace(part[:cut])
		}
		part = strings.Trim(part, " \t\"'")
		if _, ok := reasoningEffortRank[part]; !ok {
			continue
		}
		supported = append(supported, part)
	}
	if len(supported) == 0 {
		return nil, false
	}
	return supported, true
}

func mapReasoningEffort(requested string, supported []string) (string, bool) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" || req == "none" || req == "off" {
		return "", false
	}
	reqRank, ok := reasoningEffortRank[req]
	if !ok {
		return "", false
	}
	best := ""
	bestDist, bestRank := 0, 0
	for _, candidate := range supported {
		rank, ok := reasoningEffortRank[candidate]
		if !ok {
			continue
		}
		dist := rank - reqRank
		if dist < 0 {
			dist = -dist
		}
		if best == "" || dist < bestDist || (dist == bestDist && rank > bestRank) {
			best, bestDist, bestRank = candidate, dist, rank
		}
	}
	if best == "" || best == req {
		return "", false
	}
	return best, true
}

func supportedEffort(supported []string, effort string) bool {
	effort = strings.ToLower(strings.TrimSpace(effort))
	for _, s := range supported {
		if s == effort {
			return true
		}
	}
	return false
}

func adaptiveThinkingStyle(req *Request) (string, bool) {
	if req.Thinking == nil && strings.EqualFold(req.ReasoningEffort, "none") {
		return thinkingStyleReasoning, true
	}
	if req.Thinking != nil && req.Thinking.Type == "disabled" && req.ReasoningEffort == "" {
		return thinkingStyleObject, true
	}
	return "", false
}

func withThinkingStyle(req *Request, style string) *Request {
	copyReq := *req
	switch style {
	case thinkingStyleReasoning:
		copyReq.ReasoningEffort = "none"
		copyReq.Thinking = nil
	case thinkingStyleObject:
		copyReq.ReasoningEffort = ""
		copyReq.Thinking = &Thinking{Type: "disabled"}
	case thinkingStyleLow:
		copyReq.ReasoningEffort = "low"
		copyReq.Thinking = nil
	}
	return &copyReq
}

func thinkingProbeOrder(initial, cached string) []string {
	order := []string{initial}
	if initial == thinkingStyleObject {
		order = append(order, thinkingStyleReasoning)
	} else {
		order = append(order, thinkingStyleObject)
	}
	order = append(order, thinkingStyleLow)
	if cached == "" || cached == order[0] {
		return order
	}
	out := []string{cached}
	for _, style := range order {
		if style != cached {
			out = append(out, style)
		}
	}
	return out
}

func isThinkingParameterError(err error, style string) bool {
	if style == thinkingStyleObject {
		return isUnsupportedParameterError(err, "thinking", false)
	}
	return isUnsupportedParameterError(err, "reasoning_effort", style == thinkingStyleReasoning, "reasoning.effort")
}

func isUnsupportedParameterError(err error, field string, allowNoneHint bool, aliases ...string) bool {
	var providerErr *Error
	if !errors.As(err, &providerErr) || (providerErr.StatusCode != http.StatusBadRequest && providerErr.StatusCode != http.StatusUnprocessableEntity) {
		return false
	}
	message := strings.ToLower(providerErr.Title + " " + providerErr.Message)
	if hasUnrelatedErrorClass(message) {
		return false
	}
	mentionsField := strings.Contains(message, field) || containsAny(message, aliases)
	if !mentionsField && allowNoneHint {
		mentionsField = strings.Contains(message, "none") &&
			(strings.Contains(message, "effort") || strings.Contains(message, "reasoning"))
	}
	invalidMarker := strings.Contains(message, "invalid") ||
		strings.Contains(message, "unsupported") ||
		strings.Contains(message, "not supported") ||
		strings.Contains(message, "unknown") ||
		strings.Contains(message, "unrecognized") ||
		strings.Contains(message, "not allowed")
	if mentionsField {
		return invalidMarker
	}
	for _, otherField := range []string{
		"temperature", "top_p", "top_k", "max_tokens", "messages",
		"tools", "tool_choice", "image", "attachment", "content",
		"response_format", "json_schema", "stop", "user_id",
		"seed", "logprobs",
	} {
		if strings.Contains(message, otherField) {
			return false
		}
	}
	return strings.Contains(message, "invalid_request_error") || strings.Contains(message, "invalid request")
}

func hasUnrelatedErrorClass(message string) bool {
	for _, unrelated := range []string{
		"context length", "maximum context", "too many tokens", "token limit",
		"insufficient balance", "insufficient quota", "quota exceeded",
		"content policy", "content filter", "safety", "rate limit",
		"model not found", "no such model", "permission", "unauthorized",
		"api key", "api_key", "authentication", "authorization",
		"credential", "invalid token", "token expired", "not allowed to access",
	} {
		if strings.Contains(message, unrelated) {
			return true
		}
	}
	return false
}

func containsAny(message string, needles []string) bool {
	for _, needle := range needles {
		if needle != "" && strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

var responseFormatAliases = []string{"json_schema", "json_object", "structured output", "structured_output"}

func StructuredOutputRejection(err error) bool {
	if isUnsupportedParameterError(err, "response_format", false, responseFormatAliases...) {
		return true
	}
	var providerErr *Error
	if !errors.As(err, &providerErr) {
		return false
	}
	if providerErr.StatusCode != http.StatusBadRequest && providerErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	return !hasUnrelatedErrorClass(strings.ToLower(providerErr.Title + " " + providerErr.Message))
}

func ThinkingModeUnsupported(err error) bool {
	var providerErr *Error
	if !errors.As(err, &providerErr) {
		return false
	}
	return providerErr.StatusCode == http.StatusBadRequest &&
		strings.EqualFold(providerErr.Title, "thinking mode unsupported")
}

func summarizeProviderError(err error, limit int) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	var providerErr *Error
	if errors.As(err, &providerErr) {
		if summary := strings.TrimSpace(providerErr.Title + " " + providerErr.Message); summary != "" {
			text = summary
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > limit {
		text = strings.TrimSpace(string(r[:limit])) + "…"
	}
	return text
}

func (c *Client) streamWithRetry(ctx context.Context, body []byte, h Handlers, req *Request) error {
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if attempt > 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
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

		step, err := c.doStream(ctx, body, h, req.Headers)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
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

func (c *Client) Stream(ctx context.Context, req *Request, h Handlers) error {
	req.Stream = true
	if req.StreamOptions == nil {
		req.StreamOptions = &StreamOptions{IncludeUsage: true}
	}

	requestedEffort := strings.TrimSpace(req.ReasoningEffort)
	if requestedEffort != "" {
		if mapped, ok := loadReasoningEffortFallback(c.baseURL, req.Model, requestedEffort); ok && !strings.EqualFold(mapped, requestedEffort) {
			copyReq := *req
			copyReq.ReasoningEffort = mapped
			req = &copyReq
		}
	}

	initialStyle, adaptive := adaptiveThinkingStyle(req)
	style := initialStyle
	cachedStyle := ""
	if adaptive {
		if cached, ok := thinkingStyleCache.Load(thinkingStyleKey(c.baseURL, req.Model)); ok {
			cachedStyle, _ = cached.(string)
			if cachedStyle != "" {
				style = cachedStyle
			}
		}
	}
	structured := req.ResponseFormat != nil
	if structured && structuredOutputUnsupported(c.baseURL, req.Model) {
		structured = false
	}

	var err error
	if adaptive {
		var probeErrs []error
		for i, probe := range thinkingProbeOrder(initialStyle, cachedStyle) {
			style = probe
			if i > 0 {
				lastErr := probeErrs[len(probeErrs)-1]
				if probe == thinkingStyleLow {
					slog.Warn("LLM thinking disable unsupported; retrying with low reasoning effort",
						"model", req.Model, "cached_style", cachedStyle, "previous_error", lastErr)
				} else {
					slog.Warn("LLM thinking disable style rejected; retrying alternative",
						"model", req.Model, "cached_style", cachedStyle, "style", probe, "error", lastErr)
				}
			}
			attemptErr := c.streamAttempt(ctx, req, h, probe, structured)
			if attemptErr == nil {
				thinkingStyleCache.Store(thinkingStyleKey(c.baseURL, req.Model), probe)
				return nil
			}
			if !isThinkingParameterError(attemptErr, probe) {
				err = attemptErr
				break
			}
			probeErrs = append(probeErrs, attemptErr)
		}
		if err == nil {
			slog.Warn("LLM thinking disable styles and low effort all rejected",
				"model", req.Model, "probes", len(probeErrs))
			message := fmt.Sprintf("thinking_mode_unsupported: failed to disable thinking for model %q: neither reasoning_effort=none nor thinking.disabled was accepted", req.Model)
			if len(probeErrs) > 0 {
				message += fmt.Sprintf(" (first error: %s", summarizeProviderError(probeErrs[0], 100))
				if len(probeErrs) > 1 {
					message += fmt.Sprintf("; fallback error: %s", summarizeProviderError(probeErrs[1], 100))
				}
				if len(probeErrs) > 2 {
					message += fmt.Sprintf("; low error: %s", summarizeProviderError(probeErrs[2], 100))
				}
				message += ")"
			}
			return &Error{
				StatusCode: http.StatusBadRequest,
				Title:      "thinking mode unsupported",
				Message:    message,
			}
		}
	} else {
		err = c.streamAttempt(ctx, req, h, style, structured)
		if err == nil {
			return nil
		}
	}

	if structured && isUnsupportedParameterError(err, "response_format", false, responseFormatAliases...) {
		slog.Warn("LLM structured output rejected; retrying without response_format",
			"model", req.Model, "error", err)
		markStructuredOutputUnsupported(c.baseURL, req.Model)
		if retryErr := c.streamAttempt(ctx, req, h, style, false); retryErr != nil {
			return retryErr
		}
		if adaptive {
			thinkingStyleCache.Store(thinkingStyleKey(c.baseURL, req.Model), style)
		}
		return nil
	}

	if supported, ok := reasoningEffortSupport(err); ok {
		requested := requestedEffort
		if strings.EqualFold(requested, "none") || strings.EqualFold(requested, "off") {
			return &Error{
				StatusCode: http.StatusBadRequest,
				Title:      "thinking mode unsupported",
				Message: fmt.Sprintf("thinking_mode_unsupported: model %q rejected reasoning_effort=%s (supported: %s)",
					req.Model, requested, strings.Join(supported, ", ")),
			}
		}
		if mapped, ok := mapReasoningEffort(requested, supported); ok {
			current := strings.TrimSpace(req.ReasoningEffort)
			if strings.EqualFold(mapped, current) {
				reasoningEffortFallback.Delete(reasoningEffortFallbackKey(c.baseURL, req.Model, requested))
				return err
			}
			slog.Warn("LLM reasoning effort rejected by provider; retrying with a supported tier",
				"model", req.Model, "requested", requested, "fallback", mapped,
				"supported", supported, "error", err)
			retryReq := *req
			retryReq.ReasoningEffort = mapped
			if retryErr := c.streamAttempt(ctx, &retryReq, h, style, structured); retryErr != nil {
				return retryErr
			}
			storeReasoningEffortFallback(c.baseURL, req.Model, requested, mapped)
			if adaptive {
				thinkingStyleCache.Store(thinkingStyleKey(c.baseURL, req.Model), style)
			}
			return nil
		}
		if supportedEffort(supported, requested) && !strings.EqualFold(requested, strings.TrimSpace(req.ReasoningEffort)) {
			slog.Warn("LLM cached reasoning tier no longer accepted; retrying with the requested tier",
				"model", req.Model, "requested", requested, "cached", req.ReasoningEffort)
			retryReq := *req
			retryReq.ReasoningEffort = requested
			if retryErr := c.streamAttempt(ctx, &retryReq, h, style, structured); retryErr != nil {
				return retryErr
			}
			reasoningEffortFallback.Delete(reasoningEffortFallbackKey(c.baseURL, req.Model, requested))
			return nil
		}
	}
	return err
}

func (c *Client) streamAttempt(ctx context.Context, req *Request, h Handlers, style string, structured bool) error {
	activeReq := withThinkingStyle(req, style)
	if !structured {
		activeReq.ResponseFormat = nil
	}
	var body []byte
	var err error
	if req.ResponseFormat != nil || req.Thinking != nil || strings.EqualFold(req.ReasoningEffort, "none") {
		body, err = c.buildAdaptiveBody(c.toWire(activeReq))
	} else {
		body, err = c.buildBody(c.toWire(activeReq))
	}
	if err != nil {
		return err
	}
	logLLMRequest(c, activeReq)
	return c.streamWithRetry(ctx, body, h, activeReq)
}

func (c *Client) buildAdaptiveBody(req any) ([]byte, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, &Error{Message: fmt.Sprintf("failed to marshal request: %v", err)}
	}
	if len(c.extraBody) == 0 {
		return raw, nil
	}
	filtered := make(map[string]any, len(c.extraBody))
	for k, v := range c.extraBody {
		if k == "reasoning_effort" || k == "thinking" || k == "response_format" {
			continue
		}
		filtered[k] = v
	}
	if len(filtered) == 0 {
		return raw, nil
	}
	return mergeJSON(raw, filtered)
}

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

type idleTimeoutReader struct {
	rc    io.ReadCloser
	idle  time.Duration
	mu    sync.Mutex
	timer *time.Timer
	done  bool
}

func newIdleTimeoutReader(rc io.ReadCloser, idle time.Duration) *idleTimeoutReader {
	r := &idleTimeoutReader{rc: rc, idle: idle}
	r.reset()
	return r
}

func (r *idleTimeoutReader) reset() {
	if r.idle <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	if r.timer != nil {
		r.timer.Stop()
	}
	r.timer = time.AfterFunc(r.idle, func() {
		r.mu.Lock()
		r.done = true
		r.mu.Unlock()
		_ = r.rc.Close()
	})
}

func (r *idleTimeoutReader) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = true
	if r.timer != nil {
		r.timer.Stop()
	}
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if err == nil {
		r.reset()
		return n, nil
	}
	r.mu.Lock()
	idle := r.done
	r.mu.Unlock()
	if idle {
		return n, fmt.Errorf("stream idle timeout exceeded after %s", r.idle)
	}
	return n, err
}

func (c *Client) doStream(ctx context.Context, body []byte, h Handlers, extraHeaders map[string]string) (StepResult, error) {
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
	for k, v := range extraHeaders {
		httpReq.Header.Set(k, v)
	}
	if c.opencodeSessionHeader != "" && httpReq.Header.Get(c.opencodeSessionHeader) == "" {
		httpReq.Header.Set(c.opencodeSessionHeader, c.opencodeSessionID)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return StepResult{}, ctxErr
		}
		return StepResult{}, &Error{Message: fmt.Sprintf("request failed: %v", err), Retryable: true}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return StepResult{}, readError(resp)
	}

	idle := newIdleTimeoutReader(resp.Body, c.timeout)
	defer idle.stop()
	return c.consumeSSE(idle, h)
}

func (c *Client) consumeSSE(r io.Reader, h Handlers) (StepResult, error) {
	reader := bufio.NewReader(r)
	var step StepResult

	splitter := &thinkTagSplitter{
		emitText: func(text string) error {
			if h.TextDelta != nil {
				if e := h.TextDelta("", text); e != nil {
					return e
				}
			}
			step.Content = appendText(step.Content, text)
			return nil
		},
		emitReasoning: func(text string) error {
			if h.ReasoningDelta != nil {
				return h.ReasoningDelta("", text)
			}
			return nil
		},
	}

	toolAcc := map[int]*toolCallAcc{}
	gotFinish := false
	gotDone := false
	flushTools := func() error {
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
					return e
				}
			}
		}
		return nil
	}

	for {
		line, err := readSSELine(reader)
		if err != nil {
			if err == io.EOF {
				break
			}
			return step, fmt.Errorf("%w: %v", ErrStreamInterrupted, err)
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, ":") {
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
			gotDone = true
			break
		}

		var chunk openAIChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return step, &Error{Message: fmt.Sprintf("failed to parse chunk: %v", err)}
		}

		if chunk.Error != nil {
			if isStreamInterruptEvent(chunk.Error.Type, chunk.Error.Message) {
				detail := strings.TrimSpace(chunk.Error.Message)
				if detail == "" {
					detail = strings.TrimSpace(chunk.Error.Type)
				}
				if detail == "" {
					return step, ErrStreamInterrupted
				}
				return step, fmt.Errorf("%w: %s", ErrStreamInterrupted, detail)
			}
			return step, &Error{Title: chunk.Error.Type, Message: chunk.Error.Message}
		}

		if chunk.Usage != nil {
			step.Usage = Usage{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				CachedTokens:     chunk.Usage.cachedTokens(),
			}
		}

		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		delta := choice.Delta

		if reasoning := delta.reasoningText(); reasoning != "" {
			if e := splitter.disable(); e != nil {
				return step, e
			}
			if h.ReasoningDelta != nil {
				if e := h.ReasoningDelta("", reasoning); e != nil {
					return step, e
				}
			}
		}

		if delta.Content != "" {
			if e := splitter.feed(delta.Content); e != nil {
				return step, e
			}
		}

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

		if choice.FinishReason != "" {
			step.FinishReason = mapFinishReason(choice.FinishReason)
			gotFinish = true
			if e := flushTools(); e != nil {
				return step, e
			}
		}
	}

	if e := splitter.flush(); e != nil {
		return step, e
	}

	if !gotFinish && len(toolAcc) > 0 {
		if !gotDone {
			return step, fmt.Errorf("%w: stream ended prematurely with incomplete tool calls", ErrStreamInterrupted)
		}
		if e := flushTools(); e != nil {
			return step, e
		}
		step.FinishReason = FinishReasonToolCalls
	}

	if step.FinishReason == "" {
		if !gotDone {
			return step, fmt.Errorf("%w: stream ended without [DONE] or finish_reason", ErrStreamInterrupted)
		}
		step.FinishReason = FinishReasonStop
	}
	return step, nil
}

type toolCallAcc struct {
	index int
	id    string
	name  string
	args  strings.Builder
}

const (
	thinkStateStart = iota
	thinkStateInThink
	thinkStateAfterClose
	thinkStatePassthrough
)

const (
	thinkOpenTag  = "<think>"
	thinkCloseTag = "</think>"
)

type thinkTagSplitter struct {
	emitText      func(string) error
	emitReasoning func(string) error
	state         int
	pending       strings.Builder
}

func (s *thinkTagSplitter) feed(chunk string) error {
	for chunk != "" {
		switch s.state {
		case thinkStateStart:
			s.pending.WriteString(chunk)
			buf := s.pending.String()
			trimmed := strings.TrimLeft(buf, " \t\r\n")
			if strings.HasPrefix(trimmed, thinkOpenTag) {
				s.pending.Reset()
				s.state = thinkStateInThink
				chunk = trimmed[len(thinkOpenTag):]
				continue
			}
			if strings.HasPrefix(thinkOpenTag, trimmed) {
				return nil
			}
			s.pending.Reset()
			s.state = thinkStatePassthrough
			chunk = buf
		case thinkStateInThink:
			buf := s.pending.String() + chunk
			s.pending.Reset()
			if i := strings.Index(buf, thinkCloseTag); i >= 0 {
				if i > 0 {
					if e := s.emitReasoning(buf[:i]); e != nil {
						return e
					}
				}
				s.state = thinkStateAfterClose
				chunk = buf[i+len(thinkCloseTag):]
				continue
			}
			keep := partialTagSuffixLen(buf, thinkCloseTag)
			if emit := buf[:len(buf)-keep]; emit != "" {
				if e := s.emitReasoning(emit); e != nil {
					return e
				}
			}
			if keep > 0 {
				s.pending.WriteString(buf[len(buf)-keep:])
			}
			return nil
		case thinkStateAfterClose:
			chunk = strings.TrimLeft(chunk, "\r\n")
			if chunk == "" {
				return nil
			}
			s.state = thinkStatePassthrough
		case thinkStatePassthrough:
			return s.emitText(chunk)
		}
	}
	return nil
}

func (s *thinkTagSplitter) disable() error {
	if s.state != thinkStateStart {
		return nil
	}
	buf := s.pending.String()
	s.pending.Reset()
	s.state = thinkStatePassthrough
	if buf != "" {
		return s.emitText(buf)
	}
	return nil
}

func (s *thinkTagSplitter) flush() error {
	if s.pending.Len() == 0 {
		return nil
	}
	buf := s.pending.String()
	s.pending.Reset()
	switch s.state {
	case thinkStateStart:
		s.state = thinkStatePassthrough
		return s.emitText(buf)
	case thinkStateInThink:
		return s.emitReasoning(buf)
	}
	return nil
}

func partialTagSuffixLen(buf, tag string) int {
	max := len(tag) - 1
	if len(buf) < max {
		max = len(buf)
	}
	for k := max; k > 0; k-- {
		if buf[len(buf)-k:] == tag[:k] {
			return k
		}
	}
	return 0
}

func readSSELine(r *bufio.Reader) (string, error) {
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			if !strings.HasSuffix(line, "\n") {
				trimmed := strings.TrimRight(line, "\r")
				if err == nil || errors.Is(err, io.EOF) {
					return trimmed, io.ErrUnexpectedEOF
				}
				return trimmed, fmt.Errorf("%w: %v", io.ErrUnexpectedEOF, err)
			}
			return strings.TrimRight(line, "\r\n"), nil
		}
		if err != nil {
			return "", err
		}
	}
}

type openAIDelta struct {
	Content          string    `json:"content"`
	ReasoningContent string    `json:"reasoning_content"`
	ReasoningAlias   looseText `json:"reasoning"`
	ToolCalls        []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func (d openAIDelta) reasoningText() string {
	if d.ReasoningContent != "" {
		return d.ReasoningContent
	}
	return string(d.ReasoningAlias)
}

type looseText string

func (t *looseText) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*t = looseText(s)
		return nil
	}
	*t = ""
	return nil
}

type openAIChunk struct {
	Choices []struct {
		Delta        openAIDelta `json:"delta"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

type openAIUsage struct {
	PromptTokens         int `json:"prompt_tokens"`
	CompletionTokens     int `json:"completion_tokens"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *openAIUsage) cachedTokens() int {
	if u == nil {
		return 0
	}
	cached := u.PromptCacheHitTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > cached {
		cached = u.PromptTokensDetails.CachedTokens
	}
	if cached < 0 {
		return 0
	}
	if cached > u.PromptTokens {
		return u.PromptTokens
	}
	return cached
}

func isStreamInterruptEvent(errType, message string) bool {
	text := strings.ToLower(errType + " " + message)
	return strings.Contains(text, "upstream_interrupted") ||
		strings.Contains(text, "upstream interrupted") ||
		strings.Contains(text, "stream interrupted") ||
		strings.Contains(text, "stream_interrupted") ||
		strings.Contains(text, "interrupted before completion")
}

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
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if _, ok := reasoningEffortSupport(err); ok {
		return false
	}
	if e, ok := err.(*Error); ok {
		return e.Retryable
	}
	return false
}

func backoff(attempt int) time.Duration {
	base := math.Pow(2, float64(attempt-1))
	d := time.Duration(base) * time.Second
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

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

func compactJSON(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}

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

func logLLMRequest(c *Client, req *Request) {
	body, _ := json.Marshal(req)
	parsed, _ := url.Parse(c.baseURL)
	slog.Debug("LLM request",
		"evt", "llm.request", "comp", "llm",
		"model", req.Model, "host", parsed.Host,
		"bytes", len(body), "message_count", len(req.Messages), "tool_count", len(req.Tools),
		"parameters", map[string]any{"stream": req.Stream, "max_tokens": req.MaxTokens, "reasoning_effort": req.ReasoningEffort},
	)
	if enabled := os.Getenv("ADMAGENT_LOG_PAYLOAD"); enabled != "" && enabled != "0" && enabled != "false" {
		const chunkSize = 256 << 10
		total := (len(body) + chunkSize - 1) / chunkSize
		if total == 0 {
			total = 1
		}
		for i := 0; i < total; i++ {
			end := min((i+1)*chunkSize, len(body))
			slog.Debug("LLM payload", "evt", "llm.payload", "comp", "llm", "sensitive", true, "payload_seq", i+1, "payload_total", total, "payload", string(body[i*chunkSize:end]))
		}
	}
}
