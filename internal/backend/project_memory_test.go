package backend

import (
	"testing"

	"github.com/stretchr/testify/require"
	railctx "github.com/tigerAgent/tigerAgent/internal/context"
)

func TestNormalizeProjectAnchors(t *testing.T) {
	t.Parallel()

	out := normalizeProjectAnchors([]railctx.Anchor{
		{Kind: railctx.KindConstraint, Value: "  keep me  ", Key: "  "},
		{Kind: railctx.KindDecision, Value: "decide", UpdatedAt: 42},
		{Kind: railctx.KindFact, Value: "dropped: not durable"},
		{Kind: railctx.KindConstraint, Value: "   "},
	})

	require.Len(t, out, 2)
	require.Equal(t, "keep me", out[0].Value, "values are trimmed")
	require.Empty(t, out[0].Key, "blank keys are cleared so the store derives kind:value")
	require.NotZero(t, out[0].UpdatedAt, "updated_at is stamped for the UI")
	require.EqualValues(t, 42, out[1].UpdatedAt, "existing timestamps are kept")
}
