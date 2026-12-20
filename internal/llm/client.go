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

	// opencodeSessionHeader is the HTTP header name this client injects on
	// every request when the endpoint requires a stable session identifier
	// for routing. Empty means no auto-injection. Currently set to
	// "x-opencode-session" for providers pointing at opencode Console Go
	// (https://opencode.ai/zen/go/...) — that gateway rejects requests
	// without the header (MissingSessionID error).
	opencodeSessionHeader string
	// opencodeSessionID is the stable per-Client session identifier used as
	// a fallback when the caller does not provide a per-request override via
	// Request.Headers. Generated once at Client construction so all requests
	// from this Client route to the same backend instance for cache/affinity.
	opencodeSessionID string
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

// New constructs an OpenAI-compatible Client. baseURL should be the API root
// (e.g. https://api.openai.com/v1); apiKey may be empty for unauthenticated
// local endpoints.
func New(baseURL, apiKey string, opts ...Option) *Client {
	c := &Client{
		baseURL:   strings.TrimRight(baseURL, "/"),
		apiPath:   defaultAPIPath,
		apiKey:    apiKey,
		headers:   map[string]string{},
		extraBody: map[string]any{},
		// No overall request timeout: for streaming responses the body read
		// must not be capped by a total deadline (slow local models can take
		// many minutes to generate). Stalled streams are instead handled by
		// the idle timeout in doStream.
		httpClient: func() *http.Client {
			t := http.DefaultTransport.(*http.Transport).Clone()
			t.Proxy = httpproxy.ProxyFunc()
			return &http.Client{Timeout: 0, Transport: t}
		}(),
		maxRetries: defaultMaxRetries,
		timeout:    defaultIdleTimeout,
	}
	// Auto-enable x-opencode-session for any endpoint hosted on opencode.ai.
	// The gateway rejects requests without the header (MissingSessionID).
	// Generate a stable per-Client UUID as the fallback value so callers
	// that don't override per-request still get a valid header (at the cost
	// of coarser-than-per-conversation affinity).
	if needsOpenCodeSession(c.baseURL) {
		c.opencodeSessionHeader = "x-opencode-session"
		c.opencodeSessionID = uuid.NewString()
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// SessionHeaderName returns the HTTP header name this Client auto-injects
// for opencode Console Go routing (currently "x-opencode-session"), or ""
// if the endpoint does not need it. Callers that have a stable
// per-conversation identifier (e.g. the agent session ID) should write it
// into Request.Headers under this name to get per-conversation affinity.
func (c *Client) SessionHeaderName() string { return c.opencodeSessionHeader }

// SessionID returns the stable per-Client fallback value used when the
// caller does not supply a per-request session header override.
func (c *Client) SessionID() string { return c.opencodeSessionID }

const (
	thinkingStyleReasoning = "reasoning_effort"
	thinkingStyleObject    = "thinking_object"
	// thinkingStyleLow is the last-resort downgrade for adaptive-only
	// thinking models: they reject every spelling of "stop reasoning" but
	// still accept a reduced effort tier. It is not a faithful "off", yet
	// continuing with low reasoning beats failing the whole call.
	thinkingStyleLow = "reasoning_effort_low"
)

var thinkingStyleCache sync.Map

// structuredOutputCache remembers, per base URL + model, that the provider
// rejected response_format (true = unsupported), so later requests skip the
// probe instead of paying a failed round trip every turn.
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

// reasoningEffortFallback remembers, per base URL + model + requested effort,
// the value a provider actually accepts. Some GGUF chat templates use their own
// reasoning tier vocabulary (e.g. "xhigh (default), medium, and low") and abort
// rendering with a Jinja exception for anything else, so the first request has
// to probe the template and later requests can skip the failing round trip.
// Entries expire: the same endpoint (llama-server's 127.0.0.1:port + localModel
// alias) can serve a different GGUF after a model switch, and its template may
// accept the original tier again.
var reasoningEffortFallback sync.Map

// reasoningEffortMapping is the cached accepted tier for one requested value.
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

// reasoningEffortRank orders the known tiers so a rejected value can be mapped
// to the closest accepted one. xhigh sits above high (llama.cpp templates that
// expose xhigh treat it as the top tier).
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

// reasoningEffortSupport reports whether err is a provider/template rejection of
// the reasoning effort value and which values the provider says it supports.
// llama.cpp surfaces Jinja template exceptions as HTTP 500 with a message like
// "Unexpected reasoning effort high. Supported types are xhigh (default),
// medium, and low." (wrapped in the generic server_error body).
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

// mapReasoningEffort picks the closest supported tier for a rejected effort.
// Ties prefer the higher tier so an explicit "high" becomes "xhigh" instead of
// silently dropping to "medium". "none"/"off" are never remapped: turning a
// "disable thinking" request into an active tier would contradict the user's
// choice, so callers report the existing thinking_mode_unsupported contract.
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

// thinkingProbeOrder returns the request-body spellings to try, in order, when
// the caller asked to disable thinking. The caller's own spelling goes first,
// then the alternative, and finally reasoning_effort=low: adaptive-only models
// (e.g. MiniMax M3.1) reject both "off" spellings but accept a reduced tier,
// and continuing with low is better than aborting the turn (or, for tool-result
// compression, losing the summary to deterministic truncation).
//
// cached is a style this endpoint previously accepted; when set it moves to the
// front so later requests skip probes that are already known to fail.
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

// isThinkingParameterError reports whether err rejects the thinking-disable
// parameter pair currently in use (reasoning_effort=none / thinking.disabled).
func isThinkingParameterError(err error, style string) bool {
	if style == thinkingStyleObject {
		return isUnsupportedParameterError(err, "thinking", false)
	}
	// Some providers phrase an unsupported reasoning_effort=none without naming
	// the field ("none is not a valid reasoning effort"). MiniMax spells it
	// "reasoning.effort" in its adaptive-thinking rejection, so accept that
	// alias for every effort style (none and low included).
	return isUnsupportedParameterError(err, "reasoning_effort", style == thinkingStyleReasoning, "reasoning.effort")
}

// isUnsupportedParameterError reports whether err is a 400/422 naming the given
// parameter (and no unrelated one). allowNoneHint additionally accepts messages
// that mention "none" together with effort/reasoning; aliases list alternative
// provider spellings of the same parameter (e.g. "json_schema is not
// supported" for response_format).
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

// hasUnrelatedErrorClass reports whether a provider message describes a failure
// that must never trigger a parameter-fallback retry: auth, quota, rate limit,
// context size, safety filtering or a missing model.
func hasUnrelatedErrorClass(message string) bool {
	for _, unrelated := range []string{
		"context length", "maximum context", "too many tokens", "token limit",
		"insufficient balance", "insufficient quota", "quota exceeded",
		"content policy", "content filter", "safety", "rate limit",
		"model not found", "no such model", "permission", "unauthorized",
		// 鉴权/凭据类 400：与思考参数无关，不能触发回退重试
		"api key", "api_key", "authentication", "authorization",
		"credential", "invalid token", "token expired", "not allowed to access",
	} {
		if strings.Contains(message, unrelated) {
			return true
		}
	}
	return false
}

// containsAny reports whether message contains any of needles.
func containsAny(message string, needles []string) bool {
	for _, needle := range needles {
		if needle != "" && strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

// responseFormatAliases are provider spellings of the structured-output
// parameter that do not name response_format itself.
var responseFormatAliases = []string{"json_schema", "json_object", "structured output", "structured_output"}

// StructuredOutputRejection reports whether err looks like the provider
// rejecting the structured-output request rather than failing for an unrelated
// reason (auth, quota, rate limit, context size…). Providers phrase this
// inconsistently and some reject the whole body without naming the field, so any
// parameter-class 400/422 that is not a known unrelated failure counts. Callers
// retry once without response_format; a false positive only costs that one extra
// request, and the prompt contract still enforces the output shape.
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

// ThinkingModeUnsupported reports whether err is the combined error the
// thinking-disable probe produces when a provider rejected both
// reasoning_effort=none and thinking.disabled. Callers that must not reason
// regardless of provider support can drop the parameter and carry on instead of
// failing the turn.
func ThinkingModeUnsupported(err error) bool {
	var providerErr *Error
	if !errors.As(err, &providerErr) {
		return false
	}
	return providerErr.StatusCode == http.StatusBadRequest &&
		strings.EqualFold(providerErr.Title, "thinking mode unsupported")
}

// summarizeProviderError renders a short single-line summary of a provider
// error. The combined thinking-compatibility error is user visible, so keep
// each underlying cause bounded instead of pasting two full stack-ish errors.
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

// Stream sends req and invokes the handlers as events arrive. It blocks until
// the stream completes, is cancelled via ctx, or a handler/transport error
// occurs. StepFinish is always invoked exactly once on a successful stream.
func (c *Client) Stream(ctx context.Context, req *Request, h Handlers) error {
	req.Stream = true
	if req.StreamOptions == nil {
		req.StreamOptions = &StreamOptions{IncludeUsage: true}
	}

	// Reuse the tier learned from an earlier "Unexpected reasoning effort"
	// rejection so only the first request pays the failed round trip. Keep the
	// original value: if a model switch makes the cached tier invalid, the
	// fallback below re-maps from what the user actually selected.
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
	// Structured output (response_format) is probed the same way as the thinking
	// disable styles: send it, and if the provider rejects the parameter, retry
	// once without it and remember that decision per base URL + model.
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
			// The provider rejects every spelling of "stop reasoning" and the
			// low-effort downgrade too. There is no request body that satisfies
			// the caller's "no thinking" choice, so fail with a stable,
			// machine-readable title and keep the real causes in the message:
			// clients surface a "this model cannot disable thinking, switch it
			// back" prompt instead of retrying forever.
			slog.Warn("LLM thinking disable styles and low effort all rejected",
				"model", req.Model, "probes", len(probeErrs))
			// thinking_mode_unsupported is a front/back contract token: the
			// desktop classifies on it to tell the user the model cannot
			// disable reasoning (the wrapped provider text otherwise reads as
			// a generic network/upstream failure). Keep the token.
			message := fmt.Sprintf("thinking_mode_unsupported: failed to disable thinking for model %q: neither reasoning_effort=none nor thinking.disabled was accepted", req.Model)
			if len(probeErrs) > 0 {
				// Each cause is capped tightly so the user-visible line stays
				// bounded even with three providers' error bodies.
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

	// Some chat templates reject the tier vocabulary itself (llama.cpp returns
	// the Jinja exception as HTTP 500). Retry once with the closest tier the
	// template accepts and remember the mapping for later turns. "none"/"off"
	// are not remapped to an active tier here: silently enabling reasoning
	// would contradict the user's choice, so they surface as the existing
	// thinking_mode_unsupported contract (the agent's decision turns drop the
	// parameter on that token). The explicit low-effort downgrade for
	// adaptive-only providers is handled above, before this block.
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
				// The template rejected the cached fallback too (model switched):
				// drop the stale mapping and report the original failure.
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
		// mapReasoningEffort reports "no remap" when the requested value is
		// itself supported. That happens after a model switch: the cached tier
		// was rejected but the user's original tier is accepted now, so retry
		// with the original value and drop the stale mapping.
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

// streamAttempt builds and streams one request for the given thinking-disable
// style and structured-output choice.
func (c *Client) streamAttempt(ctx context.Context, req *Request, h Handlers, style string, structured bool) error {
	activeReq := withThinkingStyle(req, style)
	if !structured {
		activeReq.ResponseFormat = nil
	}
	var body []byte
	var err error
	if req.ResponseFormat != nil || req.Thinking != nil || strings.EqualFold(req.ReasoningEffort, "none") {
		// Managed parameters (thinking style and/or response_format) win over
		// any extra-body duplicates for this request.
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

// buildBody merges the wire request with any configured extra body fields and
// marshals to JSON.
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
		// Managed parameters: the request's own values win, so drop duplicates
		// configured globally through extra_body.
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

// idleTimeoutReader aborts a streaming body read if no data arrives within
// idle. Unlike http.Client.Timeout, it does not cap the total transfer time,
// so a slow but continuously-producing stream is never cut off. When the idle
// deadline elapses it interrupts the blocked Read by closing the underlying
// ReadCloser.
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

// reset restarts the idle timer. It is called after every successful read.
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
		// Interrupt the blocked Read by closing the body.
		_ = r.rc.Close()
	})
}

// stop cancels the idle timer without closing the body.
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
		// Activity on the stream: restart the idle timer.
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

// doStream performs a single HTTP request and processes the SSE stream.
// extraHeaders are per-request headers merged on top of the client's static
// headers (req.Headers take precedence over c.headers); if the Client is
// configured for opencode Console Go and no override is supplied, the
// stable per-Client opencode session ID is injected as a last resort.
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
	// Auto-inject opencode Console Go session header last so the caller's
	// per-request value (when present) wins. Without this the gateway
	// rejects the request with MissingSessionID.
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

	// Wrap the body with an idle timeout so a stalled stream is aborted, while
	// a slow-but-active stream can run for any length of time. http.Client has
	// no overall timeout (set to 0 in New), so this is the only transfer guard.
	idle := newIdleTimeoutReader(resp.Body, c.timeout)
	defer idle.stop()
	return c.consumeSSE(idle, h)
}

// consumeSSE reads the event stream, dispatches to handlers, and returns the
// final StepResult.
func (c *Client) consumeSSE(r io.Reader, h Handlers) (StepResult, error) {
	reader := bufio.NewReader(r)
	var step StepResult

	// Splits MiniMax-style inline <think>...</think> blocks out of the content
	// stream and routes them to the reasoning channel. Providers that use the
	// dedicated reasoning_content field disable it on first sight (see below).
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

	// Accumulators for tool calls streamed across multiple chunks.
	toolAcc := map[int]*toolCallAcc{}
	// flushTools dispatches accumulated tool calls in index order. It is
	// normally triggered by the finish_reason chunk; gotFinish records that.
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
			// Truncated or stalled stream (idle timeout / reset / premature
			// close). Surface it as a dedicated interruption error instead of
			// a misleading JSON parse failure so callers can retry safely.
			return step, fmt.Errorf("%w: %v", ErrStreamInterrupted, err)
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
			gotDone = true
			break
		}

		var chunk openAIChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return step, &Error{Message: fmt.Sprintf("failed to parse chunk: %v", err)}
		}

		// Mid-stream error events (data: {"error": {...}}) are how OpenAI
		// compatible gateways report failures after the stream started; treat
		// them as hard errors instead of letting the stream end "cleanly".
		if chunk.Error != nil {
			return step, &Error{Title: chunk.Error.Type, Message: chunk.Error.Message}
		}

		// Usage may arrive on the final chunk.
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

		// Reasoning. DeepSeek and Qwen stream it in "reasoning_content",
		// SenseNova in "reasoning"; reasoningText() accepts either so a backend
		// swap inside the model pool cannot silently drop thinking. A provider
		// streaming either field never wraps thinking in content tags, so tag
		// parsing is disabled to keep any literal <think> text intact.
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

		// Text content (routed through the <think> splitter).
		if delta.Content != "" {
			if e := splitter.feed(delta.Content); e != nil {
				return step, e
			}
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
			gotFinish = true
			// Flush accumulated tool calls in index order.
			if e := flushTools(); e != nil {
				return step, e
			}
		}
	}

	// Flush any partial-tag bytes the splitter held back (e.g. an unclosed
	// <think> whose closing tag never arrived, or a lone "<thi" prefix).
	if e := splitter.flush(); e != nil {
		return step, e
	}

	if !gotFinish && len(toolAcc) > 0 {
		if !gotDone {
			// Bare EOF with tool calls still buffered: the connection died
			// mid-stream. Surface an error instead of persisting a
			// half-assembled step as a success. Not retryable at this layer:
			// handlers already received deltas, and a transport-level retry
			// would replay them (duplicating content). The agent loop owns
			// recovery for mid-stream failures: wrap ErrStreamInterrupted so
			// this cut goes through the same discard-and-re-queue path as a
			// bare EOF without buffered tool calls, instead of ending the turn.
			return step, fmt.Errorf("%w: stream ended prematurely with incomplete tool calls", ErrStreamInterrupted)
		}
		// [DONE] arrived without a finish_reason chunk (some implementations
		// omit it): flush what we accumulated so the calls are not lost.
		if e := flushTools(); e != nil {
			return step, e
		}
		step.FinishReason = FinishReasonToolCalls
	}

	if step.FinishReason == "" {
		if !gotDone {
			// Stream ended (EOF) without [DONE] or finish_reason: the
			// upstream connection was cleanly closed (proxy/firewall/NAT
			// timeout) mid-stream. A compliant OpenAI-compatible endpoint
			// always sends at least one of the two terminal markers, so
			// their absence is unambiguous evidence of interruption.
			// Return ErrStreamInterrupted so the agent loop re-queues the
			// step with a fresh request instead of silently treating it
			// as a normal stop (which loses the incomplete output and
			// surfaces an empty run_complete with no error).
			return step, fmt.Errorf("%w: stream ended without [DONE] or finish_reason", ErrStreamInterrupted)
		}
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

// thinkTagSplitter state machine states.
const (
	// Deciding whether the step's content begins with <think>.
	thinkStateStart = iota
	// Inside a <think>...</think> block: content goes to the reasoning channel.
	thinkStateInThink
	// Closing tag consumed: skipping the newlines models emit right after it.
	thinkStateAfterClose
	// Plain text passthrough (no tag matched, tag closed, or disabled).
	thinkStatePassthrough
)

const (
	thinkOpenTag  = "<think>"
	thinkCloseTag = "</think>"
)

// thinkTagSplitter routes an inline <think>...</think> block to the reasoning
// channel. Some models (MiniMax M-series, or local servers without a
// reasoning parser) stream thinking inside the content field wrapped in
// <think> tags instead of using reasoning_content; without splitting, the raw
// tags and the full thinking text render as ordinary message text.
//
// To avoid swallowing legitimate literal "<think>" text, the tag only
// triggers at the very start of a step's content (leading whitespace
// tolerated); anything later passes through untouched. Tags may be split
// across chunks, so undecided bytes are buffered in pending and must be
// flushed via flush() when the stream ends.
type thinkTagSplitter struct {
	emitText      func(string) error
	emitReasoning func(string) error
	state         int
	pending       strings.Builder
}

// feed consumes one content delta, dispatching decided bytes to emitText /
// emitReasoning and buffering bytes that could still be part of a tag.
func (s *thinkTagSplitter) feed(chunk string) error {
	for chunk != "" {
		switch s.state {
		case thinkStateStart:
			s.pending.WriteString(chunk)
			buf := s.pending.String()
			trimmed := strings.TrimLeft(buf, " \t\r\n")
			if strings.HasPrefix(trimmed, thinkOpenTag) {
				// Opening tag matched: drop it (and any leading whitespace).
				s.pending.Reset()
				s.state = thinkStateInThink
				chunk = trimmed[len(thinkOpenTag):]
				continue
			}
			if strings.HasPrefix(thinkOpenTag, trimmed) {
				// Still a possible tag prefix (e.g. "<thi"): keep buffering.
				return nil
			}
			// Diverged: this step does not start with <think>.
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
			// Hold back the longest suffix that could begin the closing tag
			// (it may complete in the next chunk); emit the rest as reasoning.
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
			// Models emit "</think>\n\n" before the answer; drop that padding.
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

// disable turns tag parsing off for the rest of the stream. Called when the
// provider is seen using the dedicated reasoning_content field, so a literal
// "<think>" in its content is kept as ordinary text. A block already being
// split keeps splitting — it cannot be retracted.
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

// flush releases bytes held back for an undecided tag when the stream ends:
// a partial opening tag was ordinary text after all; a partial closing tag
// inside an unclosed <think> block belongs to the reasoning channel.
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

// partialTagSuffixLen returns the length of the longest proper prefix of tag
// that is also a suffix of buf — i.e. the bytes that could complete into tag
// with the next chunk.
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

// readSSELine reads a single logical SSE line (a "data:" line may be preceded
// by "data:" — we already strip that in the caller). It returns the raw line
// content after the "data:" prefix handling is done by the caller; here we
// just read until newline, tolerating "\r\n". A line that ends without a
// newline (stream cut mid-chunk) is reported as io.ErrUnexpectedEOF instead
// of being handed to the JSON parser as if it were a complete event.
func readSSELine(r *bufio.Reader) (string, error) {
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			if !strings.HasSuffix(line, "\n") {
				// Partial line, no terminator: the stream was cut mid-chunk
				// (connection reset, idle timeout, or a close without [DONE]).
				// Keep a non-EOF cause (e.g. idle timeout) attached so callers
				// can tell WHY the stream died; a bare io.EOF or nil means a
				// plain premature close and is reported as truncation.
				trimmed := strings.TrimRight(line, "\r")
				if err == nil || errors.Is(err, io.EOF) {
					return trimmed, io.ErrUnexpectedEOF
				}
				return trimmed, fmt.Errorf("%w: %v", io.ErrUnexpectedEOF, err)
			}
			// Complete line. A non-nil err here (usually io.EOF read just
			// after the newline) belongs to the *next* read; swallow it so
			// the caller processes this line and sees the error next round.
			return strings.TrimRight(line, "\r\n"), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// ---- OpenAI wire types ----

// openAIDelta is one streaming delta. Chain-of-thought text has two spellings
// in the wild: the dedicated "reasoning_content" field (DeepSeek, Qwen and the
// gateways that proxy them) and a plain "reasoning" field (SenseNova). Both
// carry thinking only; neither is user-visible content.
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

// reasoningText returns the delta's chain-of-thought text. reasoning_content
// wins when a gateway mirrors the same text into both fields, so nothing is
// emitted twice; otherwise the alias carries it alone.
func (d openAIDelta) reasoningText() string {
	if d.ReasoningContent != "" {
		return d.ReasoningContent
	}
	return string(d.ReasoningAlias)
}

// looseText decodes a JSON string and degrades every other JSON type to "".
// The "reasoning" key is sometimes an object (an OpenAI-style effort/summary
// passthrough); a strict string would make json.Unmarshal reject the whole
// chunk and abort the stream, which is worse than ignoring a payload this
// transport cannot render.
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

// openAIUsage is the usage object of the final stream chunk. Providers disagree
// on how they report prompt-cache hits, so both shapes are accepted:
// DeepSeek/Volcengine send prompt_cache_hit_tokens, OpenAI-compatible gateways
// send prompt_tokens_details.cached_tokens.
type openAIUsage struct {
	PromptTokens         int `json:"prompt_tokens"`
	CompletionTokens     int `json:"completion_tokens"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// cachedTokens returns the cached part of the prompt, clamped to PromptTokens
// so a chatty gateway cannot make the uncached remainder negative.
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

// ---- debug logging ----

// logLLMRequest emits metadata only. Prompt and tool payloads are never logged.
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
