package message

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// A decision message must still reach the model's own history in a compact
// textual form, otherwise follow-up questions could not reference it.
func TestDecisionPartReplaysIntoContext(t *testing.T) {
	t.Parallel()

	value := true
	msg := Message{ID: "m4", SessionID: "s1", Role: Assistant, Parts: []ContentPart{}}
	msg.SetDecisionResult(DecisionContent{
		Kind:   "bool",
		Mode:   "bool",
		Raw:    `{"type":"bool","value":true,"reason":"robot"}`,
		Reason: "robot",
		Value:  &value,
	}, "")

	ai := msg.ToAIMessage()
	require.Len(t, ai, 1)
	require.Len(t, ai[0].Content, 1)
	text, ok := fantasy.AsMessagePart[fantasy.TextPart](ai[0].Content[0])
	require.True(t, ok)
	// The note must read as a plain footnote, never as an output template:
	// models copy the shape of what they read in their own history, and every
	// schema-like form tried so far (bare marker, marker + JSON) came back
	// verbatim in later normal-mode answers.
	require.Contains(t, text.Text, "Note on my earlier reply:")
	require.Contains(t, text.Text, "yes")
	require.Contains(t, text.Text, "robot")
	require.NotContains(t, text.Text, "decision result (")
	require.NotContains(t, text.Text, `"value"`)
	require.NotContains(t, text.Text, "<agent_decision_result>")
}

// Score bounds must be printed as plain numbers: an earlier implementation
// trimmed trailing zeros and turned 10 into "1" (and 0 into an empty string).
func TestDecisionPartReplaysScoreBounds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		score, min, max float64
		want            string
	}{
		{score: 10, min: 0, max: 10, want: "rating of 10 on a 0 to 10 scale"},
		{score: 0, min: 0, max: 100, want: "rating of 0 on a 0 to 100 scale"},
		{score: 7.5, min: 0, max: 10, want: "rating of 7.5 on a 0 to 10 scale"},
	} {
		score, min, max := tc.score, tc.min, tc.max
		msg := Message{ID: "m6", SessionID: "s1", Role: Assistant, Parts: []ContentPart{}}
		msg.SetDecisionResult(DecisionContent{
			Kind:  "score",
			Mode:  "score",
			Raw:   `{"type":"score"}`,
			Score: &score,
			Min:   &min,
			Max:   &max,
		}, "")

		ai := msg.ToAIMessage()
		require.Len(t, ai, 1)
		require.Len(t, ai[0].Content, 1)
		text, ok := fantasy.AsMessagePart[fantasy.TextPart](ai[0].Content[0])
		require.True(t, ok)
		require.Contains(t, text.Text, tc.want)
	}
}

// A long justification must be clipped, so the note cannot grow without bound
// across a long conversation.
func TestDecisionPartReplaysTruncatesLongReason(t *testing.T) {
	t.Parallel()

	msg := Message{ID: "m7", SessionID: "s1", Role: Assistant, Parts: []ContentPart{}}
	msg.SetDecisionResult(DecisionContent{
		Kind:   "bool",
		Mode:   "bool",
		Raw:    `{"type":"bool"}`,
		Reason: strings.Repeat("x", decisionReasonLimit*2),
	}, "")

	ai := msg.ToAIMessage()
	require.Len(t, ai, 1)
	require.Len(t, ai[0].Content, 1)
	text, ok := fantasy.AsMessagePart[fantasy.TextPart](ai[0].Content[0])
	require.True(t, ok)
	require.Less(t, len([]rune(text.Text)), decisionReasonLimit+200)
	require.Contains(t, text.Text, "…")
}

// A choice decision must name the picked option (and its siblings) in prose, so
// a follow-up like "go with the other one" can be resolved without the JSON.
func TestDecisionPartReplaysChoiceInProse(t *testing.T) {
	t.Parallel()

	msg := Message{ID: "m5", SessionID: "s1", Role: Assistant, Parts: []ContentPart{}}
	msg.SetDecisionResult(DecisionContent{
		Kind:     "choice",
		Mode:     "choice",
		Raw:      `{"type":"choice","selected":"approve","reason":"low risk"}`,
		Selected: "approve",
		Candidates: []DecisionCandidate{
			{Label: "批准"},
			{Label: "驳回"},
		},
		Reason: "low risk",
	}, "")

	ai := msg.ToAIMessage()
	require.Len(t, ai, 1)
	require.Len(t, ai[0].Content, 1)
	text, ok := fantasy.AsMessagePart[fantasy.TextPart](ai[0].Content[0])
	require.True(t, ok)
	require.Contains(t, text.Text, `"approve"`)
	require.Contains(t, text.Text, `"批准"`)
	require.Contains(t, text.Text, `"驳回"`)
	require.NotContains(t, text.Text, "candidates")
	require.NotContains(t, text.Text, "{")
}

func TestSetDecisionResultReplacesTextAndKeepsFinishLast(t *testing.T) {
	t.Parallel()

	value := true
	msg := Message{
		ID:        "m1",
		SessionID: "s1",
		Role:      Assistant,
		Parts: []ContentPart{
			ReasoningContent{Thinking: "hmm"},
			TextContent{Text: `<agent_decision_result>{"type":"bool","value":true}</agent_decision_result>`},
			Finish{Reason: FinishReasonEndTurn},
		},
	}

	msg.SetDecisionResult(DecisionContent{
		Kind:   "bool",
		Mode:   "bool",
		Reason: "robot",
		Value:  &value,
		Raw:    `{"type":"bool","value":true}`,
	}, "")

	require.Empty(t, msg.Content().Text, "the raw result block must not stay in the text")
	require.True(t, msg.HasDecisionResult())
	part, ok := msg.DecisionContent()
	require.True(t, ok)
	require.Equal(t, "bool", part.Kind)
	require.NotNil(t, part.Value)
	require.True(t, *part.Value)
	require.True(t, msg.IsFinished())
	// Reasoning stays, and the decision part is inserted before the finish part.
	require.Len(t, msg.Parts, 3)
	require.IsType(t, ReasoningContent{}, msg.Parts[0])
	require.IsType(t, DecisionContent{}, msg.Parts[1])
	require.IsType(t, Finish{}, msg.Parts[2])

	// Idempotent: a second call replaces rather than duplicates.
	msg.SetDecisionResult(DecisionContent{Kind: "bool", Value: &value}, "")
	require.Len(t, msg.Parts, 3)
}

func TestSetDecisionResultKeepsSurroundingProse(t *testing.T) {
	t.Parallel()

	value := false
	msg := Message{
		ID:        "m2",
		SessionID: "s1",
		Role:      Assistant,
		Parts: []ContentPart{
			TextContent{Text: `开场白 <agent_decision_result>{"type":"bool","value":false}</agent_decision_result>`},
		},
	}
	msg.SetDecisionResult(DecisionContent{Kind: "bool", Value: &value}, "开场白")

	require.Equal(t, "开场白", msg.Content().Text)
	require.Len(t, msg.Parts, 2)
	require.IsType(t, TextContent{}, msg.Parts[0])
	require.IsType(t, DecisionContent{}, msg.Parts[1])
}

// The decision part must survive the persisted JSON round trip so restoring a
// session keeps rendering cards instead of raw JSON.
func TestDecisionPartSerializationRoundTrip(t *testing.T) {
	t.Parallel()

	value := true
	score := 8.5
	msg := Message{
		ID:        "m3",
		SessionID: "s1",
		Role:      Assistant,
		Parts:     []ContentPart{},
	}
	msg.SetDecisionResult(DecisionContent{
		Kind:     "choice",
		Mode:     "auto",
		Reason:   "because",
		Raw:      `{"type":"choice"}`,
		Selected: "approve",
		Candidates: []DecisionCandidate{
			{Value: "approve", Label: "批准", Rationale: "safe"},
		},
		Score: &score,
		Value: &value,
	}, "")

	raw, err := marshalParts(msg.Parts)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"decision"`)

	parts, err := unmarshalParts(raw)
	require.NoError(t, err)
	restored := Message{ID: "m3", SessionID: "s1", Role: Assistant, Parts: parts}
	part, ok := restored.DecisionContent()
	require.True(t, ok)
	require.Equal(t, "choice", part.Kind)
	require.Equal(t, "auto", part.Mode)
	require.Equal(t, "approve", part.Selected)
	require.Len(t, part.Candidates, 1)
	require.Equal(t, "批准", part.Candidates[0].Label)
	require.NotNil(t, part.Score)
	require.Equal(t, 8.5, *part.Score)
	require.NotNil(t, part.Value)
	require.True(t, *part.Value)

	// A hand-written payload (older/newer writer) still decodes.
	var wire struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(`{"type":"decision","data":{"kind":"bool","value":false}}`), &wire))
	require.Equal(t, "decision", wire.Type)
}
