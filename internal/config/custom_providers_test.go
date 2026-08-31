package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/admAgent/admAgent/internal/llm"
)

// sseChunk wraps a JSON payload in an SSE data frame.
func sseChunk(payload string) string {
	return "data: " + payload + "\n\n"
}

// textSSE builds a minimal streamed completion: one text delta, a stop
// finish, a usage chunk and the [DONE] marker.
func textSSE(text string) string {
	var sb strings.Builder
	sb.WriteString(sseChunk(`{"choices":[{"delta":{"role":"assistant","content":"` + text + `"},"finish_reason":null}]}`))
	sb.WriteString(sseChunk(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`))
	sb.WriteString(sseChunk(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	sb.WriteString("data: [DONE]\n\n")
	return sb.String()
}

func TestParseBackendModels(t *testing.T) {
	body := []byte(`[
		{"index":1,"id":"deepseek-v4-flash","name":"deepseek-v4-flash","context_window":"256000","max_output_tokens":65536,"supports_images":false,"base_url":"https://a.example/v1","api_key":"k1"},
		{"index":2,"id":"img-1","name":"img-1","context_window":128000,"supports_images":true,"base_url":"https://b.example/v1","api_key":"k2"},
		{"index":3,"id":"","name":"no-id","context_window":1000,"supports_images":false,"base_url":"https://c.example/v1","api_key":"k3"},
		{"index":4,"id":"dup","name":"dup","context_window":"5000","supports_images":false,"base_url":"https://d.example/v1","api_key":"k4"},
		{"index":5,"id":"dup","name":"dup-2","context_window":"5000","supports_images":false,"base_url":"https://d.example/v1","api_key":"k4"},
		{"index":6,"id":"zero-cw","name":"zero-cw","context_window":0,"supports_images":false,"base_url":"https://z.example/v1","api_key":"k7"},
		{"index":7,"id":"no-max","name":"no-max","context_window":"3000","supports_images":false,"base_url":"https://e.example/v1","api_key":"k5"},
		{"index":8,"id":"bad-max","name":"bad-max","context_window":"3000","max_output_tokens":"oops","supports_images":false,"base_url":"https://f.example/v1","api_key":"k6"}
	]`)

	models, err := parseBackendModels(body)
	if err != nil {
		t.Fatalf("parseBackendModels error: %v", err)
	}
	// Entries dropped: empty id, zero context_window. Duplicates are kept.
	if len(models) != 6 {
		t.Fatalf("got %d models, want 6: %+v", len(models), models)
	}
	if models[0].ID != "deepseek-v4-flash" || models[0].ContextWindow != 256000 || models[0].MaxOutputTokens != 65536 || models[0].Index != 1 {
		t.Errorf("text model parse wrong: %+v", models[0])
	}
	if models[1].ID != "img-1" || models[1].ContextWindow != 128000 || !models[1].SupportsImages {
		t.Errorf("image model parse wrong: %+v", models[1])
	}
	// Duplicate kept (no dedup).
	if models[2].ID != "dup" || models[2].Name != "dup" {
		t.Errorf("first dup wrong: %+v", models[2])
	}
	if models[3].ID != "dup" || models[3].Name != "dup-2" {
		t.Errorf("second dup wrong: %+v", models[3])
	}
	// max_output_tokens missing → 0.
	if models[4].ID != "no-max" || models[4].MaxOutputTokens != 0 {
		t.Errorf("missing max_output_tokens should be 0: %+v", models[4])
	}
	// max_output_tokens invalid → 0, entry kept.
	if models[5].ID != "bad-max" || models[5].MaxOutputTokens != 0 {
		t.Errorf("invalid max_output_tokens should be 0: %+v", models[5])
	}
}

func TestParseBackendModelsInvalidJSON(t *testing.T) {
	if _, err := parseBackendModels([]byte(`not json`)); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestGroupBackendModels(t *testing.T) {
	models := []BackendModel{
		{ID: "a", SupportsImages: false},
		{ID: "b", SupportsImages: true},
		{ID: "c", SupportsImages: false},
	}
	groups := groupBackendModels(models)
	if len(groups[false]) != 2 || len(groups[true]) != 1 {
		t.Fatalf("grouping wrong: %+v", groups)
	}
	if groups[false][0].ID != "a" || groups[false][1].ID != "c" || groups[true][0].ID != "b" {
		t.Errorf("group contents wrong: %+v", groups)
	}
}

func TestBackendPoolPickRandom(t *testing.T) {
	pool := &BackendPool{
		byGroup: groupBackendModels([]BackendModel{
			{ID: "m1", SupportsImages: false},
			{ID: "m2", SupportsImages: false},
			{ID: "m3", SupportsImages: false},
		}),
	}
	seen := map[string]bool{}
	for i := 0; i < 60; i++ {
		got, ok := pool.pick(false)
		if !ok {
			t.Fatalf("pick %d on non-empty group should be ok", i)
		}
		seen[got.ID] = true
	}
	for _, id := range []string{"m1", "m2", "m3"} {
		if !seen[id] {
			t.Errorf("pick never returned %s in 60 tries", id)
		}
	}
	// Empty group reports not-ok.
	if _, ok := pool.pick(true); ok {
		t.Fatal("pick on empty group should report not-ok")
	}
}

func TestBackendPoolRefresh(t *testing.T) {
	body := `[
		{"index":1,"id":"t1","name":"t1","context_window":"64000","max_output_tokens":4096,"supports_images":false,"base_url":"https://x/v1","api_key":"k"},
		{"index":2,"id":"i1","name":"i1","context_window":"128000","max_output_tokens":8192,"supports_images":true,"base_url":"https://y/v1","api_key":"k2"}
	]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	oldURL := backendModelsURL
	backendModelsURL = srv.URL
	defer func() { backendModelsURL = oldURL }()

	pool := newBackendPool()
	if err := pool.refresh(context.Background()); err != nil {
		t.Fatalf("refresh error: %v", err)
	}
	text, image := pool.groups()
	if len(text) != 1 || text[0].ID != "t1" {
		t.Errorf("text group after refresh wrong: %+v", text)
	}
	if len(image) != 1 || image[0].ID != "i1" {
		t.Errorf("image group after refresh wrong: %+v", image)
	}
	if pool.fallback {
		t.Error("fallback should be false after a successful refresh")
	}
}

func TestBackendPoolRefreshKeepsOldPoolOnFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	oldURL := backendModelsURL
	backendModelsURL = srv.URL
	defer func() { backendModelsURL = oldURL }()

	pool := newBackendPool()
	before, _ := pool.groups()
	if err := pool.refresh(context.Background()); err == nil {
		t.Fatal("expected refresh error for 500 response")
	}
	after, _ := pool.groups()
	if len(after) != len(before) {
		t.Fatalf("pool changed after failed refresh: before=%d after=%d", len(before), len(after))
	}
	if !pool.fallback {
		t.Error("fallback should still be true after a failed refresh")
	}
}

func TestCustomProviders(t *testing.T) {
	// Force the singleton back to the deterministic default pool so this test
	// does not depend on any refresh that ran earlier.
	backendPool = newBackendPool()

	providers := CustomProviders()
	if len(providers) != 1 {
		t.Fatalf("got %d providers, want 1", len(providers))
	}
	pc, ok := providers["admAgent"]
	if !ok {
		t.Fatalf("provider admAgent missing: %+v", providers)
	}
	if len(pc.Models) != 2 {
		t.Fatalf("got %d display models, want 2", len(pc.Models))
	}

	text, image := pc.Models[0], pc.Models[1]
	if text.ID != displayTextModel || text.SupportsImages {
		t.Errorf("first model wrong: %+v", text)
	}
	if text.BackendPool == nil {
		t.Error("text display model should carry a BackendPool")
	}
	if image.ID != displayImageModel || !image.SupportsImages {
		t.Errorf("second model wrong: %+v", image)
	}
	if image.BackendPool == nil {
		t.Error("image display model should carry a BackendPool")
	}
	if text.ContextWindow != 256000 || text.MaxOutputTokens != 65536 {
		t.Errorf("default text model window wrong: %+v", text)
	}
	if !text.CanReason || text.DefaultReasoningEffort != "medium" {
		t.Errorf("default text model reasoning wrong: %+v", text)
	}
	if text.Disabled || image.Disabled {
		t.Error("default pool groups are non-empty, neither display model should be disabled")
	}
}

func TestDisplayModelForEmptyGroupDisabled(t *testing.T) {
	mi := displayModelFor(displayTextModel, nil)
	if !mi.Disabled {
		t.Error("empty group should mark the display model disabled")
	}
	if mi.BackendPool == nil {
		t.Error("disabled display model should still carry the pool")
	}
	if mi.ContextWindow != 0 || mi.MaxOutputTokens != 0 {
		t.Errorf("empty group should leave windows zero: %+v", mi)
	}
}

func TestDisplayModelForMinima(t *testing.T) {
	models := []BackendModel{
		{ID: "a", ContextWindow: 256000, MaxOutputTokens: 65536},
		{ID: "b", ContextWindow: 128000, MaxOutputTokens: 0}, // unknown cap ignored in min
		{ID: "c", ContextWindow: 0, MaxOutputTokens: 32768},
	}
	mi := displayModelFor(displayTextModel, models)
	if mi.ContextWindow != 128000 {
		t.Errorf("context window min = %d, want 128000", mi.ContextWindow)
	}
	if mi.MaxOutputTokens != 32768 {
		t.Errorf("max output tokens min = %d, want 32768", mi.MaxOutputTokens)
	}
}

// backendTestServer records the model and auth header of each request and
// replies with a minimal SSE completion.
type backendTestServer struct {
	mu      sync.Mutex
	models  []string
	auths   []string
	handler http.HandlerFunc
}

func newBackendTestServer() *backendTestServer {
	bs := &backendTestServer{}
	bs.handler = func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		bs.mu.Lock()
		bs.models = append(bs.models, req.Model)
		bs.auths = append(bs.auths, r.Header.Get("Authorization"))
		bs.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(textSSE("hi")))
	}
	return bs
}

func TestRoundRobinRunnerStickyPick(t *testing.T) {
	bsA := newBackendTestServer()
	bsB := newBackendTestServer()
	srvA := httptest.NewServer(bsA.handler)
	defer srvA.Close()
	srvB := httptest.NewServer(bsB.handler)
	defer srvB.Close()

	pool := &BackendPool{
		byGroup: groupBackendModels([]BackendModel{
			{Index: 1, ID: "backend-a", BaseURL: srvA.URL, APIKey: "key-a"},
			{Index: 2, ID: "backend-b", BaseURL: srvB.URL, APIKey: "key-b"},
		}),
	}
	mi := ModelInfo{ID: displayTextModel, SupportsImages: false, BackendPool: pool}
	runner := NewRoundRobinRunner(mi)

	req := &llm.Request{Model: displayTextModel, Messages: []llm.Message{{Role: llm.RoleUser, RawText: "hi"}}}
	for i := 0; i < 6; i++ {
		if err := runner.Stream(context.Background(), req, llm.Handlers{}); err != nil {
			t.Fatalf("stream %d error: %v", i, err)
		}
	}

	// The first pick is random; afterwards the same backend must be reused for
	// every request (no per-request polling).
	bsA.mu.Lock()
	nA := len(bsA.models)
	bsA.mu.Unlock()
	bsB.mu.Lock()
	nB := len(bsB.models)
	bsB.mu.Unlock()
	if nA+nB != 6 {
		t.Fatalf("got %d requests total, want 6", nA+nB)
	}
	if nA != 6 && nB != 6 {
		t.Errorf("sticky pick violated: requests split %d/%d, want all 6 on one backend", nA, nB)
	}
	if idx := runner.CurrentBackendIndex(); idx != 1 && idx != 2 {
		t.Errorf("CurrentBackendIndex = %d, want 1 or 2", idx)
	}
	// Auth header must match the backend that served everything.
	if nA == 6 {
		if bsA.auths[0] != "Bearer key-a" {
			t.Errorf("server A auths = %v, want Bearer key-a", bsA.auths)
		}
	} else {
		if bsB.auths[0] != "Bearer key-b" {
			t.Errorf("server B auths = %v, want Bearer key-b", bsB.auths)
		}
	}
}

// TestRoundRobinRunnerFailover verifies that a failing backend is abandoned
// and the runner sticks to a healthy one afterwards.
func TestRoundRobinRunnerFailover(t *testing.T) {
	bsOK := newBackendTestServer()
	srvOK := httptest.NewServer(bsOK.handler)
	defer srvOK.Close()
	var failRequests atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSrv.Close()

	pool := &BackendPool{
		byGroup: groupBackendModels([]BackendModel{
			{Index: 1, ID: "backend-fail", BaseURL: failSrv.URL, APIKey: "key-fail"},
			{Index: 2, ID: "backend-ok", BaseURL: srvOK.URL, APIKey: "key-ok"},
		}),
	}
	mi := ModelInfo{ID: displayTextModel, SupportsImages: false, BackendPool: pool}
	runner := NewRoundRobinRunner(mi, llm.WithMaxRetries(0))

	req := &llm.Request{Model: displayTextModel, Messages: []llm.Message{{Role: llm.RoleUser, RawText: "hi"}}}

	// First request is random: it either fails on backend-fail or succeeds on
	// backend-ok. Whichever happens, the failing backend must be tried at
	// most once total.
	firstErr := runner.Stream(context.Background(), req, llm.Handlers{})
	if firstErr == nil {
		if got := failRequests.Load(); got != 0 {
			t.Fatalf("first request succeeded but failing backend was hit %d time(s)", got)
		}
	} else {
		if got := failRequests.Load(); got != 1 {
			t.Fatalf("failing backend hit %d time(s) after first request, want 1", got)
		}
	}

	// After the first attempt (success or failure) every later request must
	// land on the healthy backend and stick to it.
	for i := 0; i < 3; i++ {
		if err := runner.Stream(context.Background(), req, llm.Handlers{}); err != nil {
			t.Fatalf("stream %d on healthy backend failed: %v", i, err)
		}
		if got := runner.CurrentBackendIndex(); got != 2 {
			t.Fatalf("stream %d on backend index %d, want sticky index 2", i, got)
		}
	}
	bsOK.mu.Lock()
	nOK := len(bsOK.models)
	bsOK.mu.Unlock()
	fails := int(failRequests.Load())
	// Total streams = 4. If the first request succeeded on the healthy
	// backend the failing one was never tried; if it failed, the failing one
	// was hit exactly once and the healthy one served the remaining three.
	if firstErr == nil {
		if nOK != 4 || fails != 0 {
			t.Fatalf("first request succeeded: healthy=%d failing=%d, want 4/0", nOK, fails)
		}
	} else {
		if nOK != 3 || fails != 1 {
			t.Fatalf("first request failed: healthy=%d failing=%d, want 3/1", nOK, fails)
		}
	}
	// The failing backend must never be re-attempted after it was marked.
	if fails > 1 {
		t.Fatalf("failing backend was re-attempted %d time(s) in total, want at most 1", fails)
	}
}

// TestRoundRobinRunnerRepicksAfterPoolRefresh verifies that a sticky backend
// dropped by a pool refresh is replaced with a random pick from the new pool.
func TestRoundRobinRunnerRepicksAfterPoolRefresh(t *testing.T) {
	bsA := newBackendTestServer()
	srvA := httptest.NewServer(bsA.handler)
	defer srvA.Close()
	bsB := newBackendTestServer()
	srvB := httptest.NewServer(bsB.handler)
	defer srvB.Close()

	pool := &BackendPool{
		byGroup: groupBackendModels([]BackendModel{
			{Index: 1, ID: "backend-a", BaseURL: srvA.URL, APIKey: "key-a"},
		}),
	}
	mi := ModelInfo{ID: displayTextModel, SupportsImages: false, BackendPool: pool}
	runner := NewRoundRobinRunner(mi)

	req := &llm.Request{Model: displayTextModel, Messages: []llm.Message{{Role: llm.RoleUser, RawText: "hi"}}}
	if err := runner.Stream(context.Background(), req, llm.Handlers{}); err != nil {
		t.Fatalf("first stream error: %v", err)
	}
	if idx := runner.CurrentBackendIndex(); idx != 1 {
		t.Fatalf("first pick index = %d, want 1", idx)
	}

	// Refresh the pool: backend-a is gone, only backend-b remains.
	pool.mu.Lock()
	pool.byGroup = groupBackendModels([]BackendModel{
		{Index: 2, ID: "backend-b", BaseURL: srvB.URL, APIKey: "key-b"},
	})
	pool.mu.Unlock()

	if err := runner.Stream(context.Background(), req, llm.Handlers{}); err != nil {
		t.Fatalf("stream after refresh error: %v", err)
	}
	if idx := runner.CurrentBackendIndex(); idx != 2 {
		t.Errorf("after refresh CurrentBackendIndex = %d, want 2", idx)
	}
	bsA.mu.Lock()
	nA := len(bsA.models)
	bsA.mu.Unlock()
	bsB.mu.Lock()
	nB := len(bsB.models)
	bsB.mu.Unlock()
	if nA != 1 || nB != 1 {
		t.Errorf("requests after refresh: serverA=%d serverB=%d, want 1/1", nA, nB)
	}
}

func TestRoundRobinRunnerEmptyPool(t *testing.T) {
	pool := &BackendPool{byGroup: map[bool][]BackendModel{}}
	runner := NewRoundRobinRunner(ModelInfo{BackendPool: pool})
	err := runner.Stream(context.Background(), &llm.Request{Model: "x"}, llm.Handlers{})
	if err == nil || !strings.Contains(err.Error(), "model pool empty") {
		t.Fatalf("expected model pool empty error, got %v", err)
	}
}

func TestRoundRobinRunnerNilPool(t *testing.T) {
	runner := NewRoundRobinRunner(ModelInfo{})
	err := runner.Stream(context.Background(), &llm.Request{Model: "x"}, llm.Handlers{})
	if err == nil {
		t.Fatal("expected error for nil pool")
	}
}
