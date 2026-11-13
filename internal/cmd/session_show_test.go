package cmd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// TestConvertPartsDecision pins the decision part of `tigerAgent session show`. The
// switch has an "unknown" default, so a missing case does not fail loudly: the
// structured result silently degrades into an empty placeholder and the user
// loses the only terminal way to inspect what the decision turn answered.
func TestConvertPartsDecision(t *testing.T) {
	t.Parallel()

	value := true
	score := 6.5
	parts := []message.ContentPart{
		message.TextContent{Text: "hi"},
		message.DecisionContent{
			Kind:       "score",
			Mode:       "auto",
			Reason:     "meh",
			Value:      &value,
			Score:      &score,
			Min:        new(float64),
			Max:        &score,
			Level:      "medium",
			Candidates: []message.DecisionCandidate{{Value: "a", Label: "A", Rationale: "r"}},
			Raw:        `{"type":"score"}`,
		},
		message.Finish{Reason: message.FinishReasonEndTurn},
	}

	got := convertParts(parts)
	require.Len(t, got, 3)
	require.Equal(t, "text", got[0].Type)
	require.Equal(t, "decision", got[1].Type)
	require.Equal(t, "finish", got[2].Type)

	dc := got[1].Decision
	require.NotNil(t, dc)
	require.Equal(t, "score", dc.Kind)
	require.Equal(t, "auto", dc.Mode)
	require.Equal(t, "meh", dc.Reason)
	require.Equal(t, "medium", dc.Level)
	require.Len(t, dc.Candidates, 1)
	require.Equal(t, "A", dc.Candidates[0].Label)
	require.NotNil(t, dc.Score)
	require.Equal(t, 6.5, *dc.Score)
	require.NotNil(t, dc.Value)
	require.True(t, *dc.Value)

	// The serialised part must carry the structured result rather than an
	// empty object, so scripts consuming the JSON keep working.
	raw, err := json.Marshal(got[1])
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"decision"`)
	require.Contains(t, string(raw), `"kind":"score"`)
	require.Contains(t, string(raw), `"raw":"{\"type\":\"score\"}"`)
}
