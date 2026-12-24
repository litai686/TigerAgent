package agent

import (
	"context"

	"github.com/tigerAgent/tigerAgent/internal/decision"
)

type decisionSpecCtxKey struct{}

func WithDecisionSpec(ctx context.Context, spec *decision.Spec) context.Context {
	if spec == nil {
		return ctx
	}
	return context.WithValue(ctx, decisionSpecCtxKey{}, spec)
}

func decisionSpecFromContext(ctx context.Context) *decision.Spec {
	if ctx == nil {
		return nil
	}
	spec, _ := ctx.Value(decisionSpecCtxKey{}).(*decision.Spec)
	return spec
}
