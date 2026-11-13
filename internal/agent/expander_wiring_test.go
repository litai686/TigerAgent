package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/tigerAgent/tigerAgent/internal/llm"
)

// fakeRunner is a minimal llm.ModelRunner stub that captures the request and
// emits a fixed string via the TextDelta handler. It lets us exercise the
// expansion completion closure without a live model.
type fakeRunner struct {
	resp     string
	gotModel string
	gotMax   *int64
	gotTemp  *float64
}

func (f *fakeRunner) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	f.gotModel = req.Model
	f.gotMax = req.MaxTokens
	f.gotTemp = req.Temperature
	if h.TextDelta != nil {
		_ = h.TextDelta("id", f.resp)
	}
	return nil
}

// TestNewExpanderCompletion verifies the production recall-expansion seam:
// the closure forwards the right model id, keeps the side-task cheap
// (low token cap, cool temperature), and returns the model's text so the
// LLMExpander can parse variants.
func TestNewExpanderCompletion(t *testing.T) {
	runner := &fakeRunner{resp: "revert HEAD~1\ncheckout the previous commit"}
	fn := newExpanderCompletion(runner, "local-model-x")
	out, err := fn(context.Background(), "undo my last commit")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "revert HEAD~1") {
		t.Fatalf("completion closure did not return model text, got %q", out)
	}
	if runner.gotModel != "local-model-x" {
		t.Fatalf("model id not forwarded: got %q", runner.gotModel)
	}
	if runner.gotMax == nil || *runner.gotMax > 512 {
		t.Fatalf("expansion must stay cheap; MaxTokens=%v", runner.gotMax)
	}
	if runner.gotTemp == nil || *runner.gotTemp > 0.5 {
		t.Fatalf("expansion should be cool/deterministic; Temperature=%v", runner.gotTemp)
	}
}
