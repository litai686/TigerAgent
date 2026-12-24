package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/tigerAgent/tigerAgent/internal/llm"
)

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
