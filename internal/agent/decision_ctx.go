package agent

import (
	"context"

	"github.com/tigerAgent/tigerAgent/internal/decision"
)

// decisionSpecCtxKey carries a per-run decision spec from the API boundary
// (backend.SendMessage) down to coordinator.run, which stamps it on the
// SessionAgentCall it builds. Context carriage keeps the long-standing
// Run/RunAccepted signatures (used by the API, the TUI client and the
// in-process paths) unchanged, mirroring how agent.WithRunID already passes
// per-run metadata.
type decisionSpecCtxKey struct{}

// WithDecisionSpec attaches spec to ctx. A nil spec is a no-op, so callers can
// pass `msg.Decision.ToSpec()` unconditionally.
func WithDecisionSpec(ctx context.Context, spec *decision.Spec) context.Context {
	if spec == nil {
		return ctx
	}
	return context.WithValue(ctx, decisionSpecCtxKey{}, spec)
}

// decisionSpecFromContext returns the spec attached by WithDecisionSpec, or nil
// for ordinary turns.
func decisionSpecFromContext(ctx context.Context) *decision.Spec {
	if ctx == nil {
		return nil
	}
	spec, _ := ctx.Value(decisionSpecCtxKey{}).(*decision.Spec)
	return spec
}
