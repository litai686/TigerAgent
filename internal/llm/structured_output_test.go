package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// structuredOutputServer records request bodies and, when reject is true,
// rejects any request carrying response_format with the kind of 400 real
// gateways return. Model names must be unique per test: the unsupported cache
// is keyed by base URL + model and lives for the process.
func structuredOutputServer(t *testing.T, reject bool) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()

		if reject {
			if _, ok := body["response_format"]; ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid parameter: response_format is not supported","type":"invalid_request_error"}}`))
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

func TestStream_SendsResponseFormat(t *testing.T) {
	srv, bodies := structuredOutputServer(t, false)
	defer srv.Close()

	c := New(srv.URL, "test-key", WithMaxRetries(0))
	req := &Request{
		Model:          "sf-plain-model",
		Messages:       []Message{{Role: RoleUser, RawText: "hi"}},
		ResponseFormat: JSONSchemaResponseFormat("agent_decision_result", map[string]any{"type": "object"}),
	}
	require.NoError(t, c.Stream(context.Background(), req, Handlers{}))

	captured := bodies()
	require.Len(t, captured, 1)
	require.Contains(t, captured[0], `"response_format"`)
	require.Contains(t, captured[0], `"type":"json_schema"`)
	require.Contains(t, captured[0], `"json_schema":{"name":"agent_decision_result"`)
}

// A provider that rejects response_format must get exactly one retry without
// it, and the decision must be remembered for later requests.
func TestStream_StructuredOutputFallsBackAndCaches(t *testing.T) {
	srv, bodies := structuredOutputServer(t, true)
	defer srv.Close()

	c := New(srv.URL, "test-key", WithMaxRetries(0))
	req := &Request{
		Model:          "sf-fallback-model",
		Messages:       []Message{{Role: RoleUser, RawText: "hi"}},
		ResponseFormat: JSONSchemaResponseFormat("agent_decision_result", map[string]any{"type": "object"}),
	}
	require.NoError(t, c.Stream(context.Background(), req, Handlers{}))
	require.NoError(t, c.Stream(context.Background(), req, Handlers{}))

	captured := bodies()
	require.Len(t, captured, 3, "first turn probes once and retries once; second turn skips the probe")
	require.Contains(t, captured[0], `"response_format"`)
	require.NotContains(t, captured[1], `"response_format"`)
	require.NotContains(t, captured[2], `"response_format"`)
}

// The request's schema wins over a globally configured extra_body duplicate.
func TestStream_StructuredOutputWinsOverExtraBody(t *testing.T) {
	srv, bodies := structuredOutputServer(t, false)
	defer srv.Close()

	c := New(srv.URL, "test-key", WithMaxRetries(0),
		WithExtraBody(map[string]any{"response_format": map[string]any{"type": "json_object"}}))
	req := &Request{
		Model:          "sf-extrabody-model",
		Messages:       []Message{{Role: RoleUser, RawText: "hi"}},
		ResponseFormat: JSONSchemaResponseFormat("agent_decision_result", map[string]any{"type": "object"}),
	}
	require.NoError(t, c.Stream(context.Background(), req, Handlers{}))

	captured := bodies()
	require.Len(t, captured, 1)
	require.Contains(t, captured[0], `"json_schema"`)
	require.False(t, strings.Contains(captured[0], `"json_object"`), "extra_body response_format must be dropped: %s", captured[0])
}

// Without a response_format the wire body is untouched (no behaviour change for
// ordinary turns).
func TestStream_NoResponseFormatWhenUnset(t *testing.T) {
	srv, bodies := structuredOutputServer(t, false)
	defer srv.Close()

	c := New(srv.URL, "test-key", WithMaxRetries(0))
	require.NoError(t, c.Stream(context.Background(), &Request{
		Model:    "sf-unset-model",
		Messages: []Message{{Role: RoleUser, RawText: "hi"}},
	}, Handlers{}))

	captured := bodies()
	require.Len(t, captured, 1)
	require.NotContains(t, captured[0], `"response_format"`)
}

// StructuredOutputRejection decides whether a caller may drop response_format
// and retry. Providers phrase the rejection inconsistently, so the check must
// accept every known spelling of it while never swallowing unrelated failures
// (auth, quota, rate limit) that a retry cannot fix.
func TestStructuredOutputRejection(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"field named", &Error{StatusCode: 400, Message: "invalid parameter: response_format is not supported"}, true},
		{"json_schema alias", &Error{StatusCode: 422, Message: `"json_schema" is not supported by this model`}, true},
		{"structured output alias", &Error{StatusCode: 400, Message: "unknown field: structured output"}, true},
		{"bare invalid request", &Error{StatusCode: 400, Title: "invalid_request_error", Message: "unknown parameter"}, true},
		{"insufficient balance", &Error{StatusCode: 400, Message: "insufficient balance"}, false},
		{"rate limit", &Error{StatusCode: 400, Message: "rate limit exceeded, retry later"}, false},
		{"unauthorized", &Error{StatusCode: 401, Message: "invalid api key"}, false},
		{"server error", &Error{StatusCode: 500, Message: "internal error"}, false},
		{"unrelated transport error", errors.New("connection reset"), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, StructuredOutputRejection(tc.err))
		})
	}
}
