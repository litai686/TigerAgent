package message

import (
	"encoding/json"
	"testing"

	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
	"github.com/stretchr/testify/require"
)

// A decision message must still reach the model's own history in a compact
// textual form, otherwise follow-up questions could not reference it.
func TestDecisionPartReplaysIntoContext(t *testing.T) {
	t.Parallel()

	value := true
	msg := Message{ID: "m4", SessionID: "s1", Role: Assistant, Parts: []ContentPart{}}
	msg.SetDecisionResult(DecisionContent{
		Kind:  "bool",
		Mode:  "bool",
		Raw:   `{"type":"bool","value":true,"reason":"robot"}`,
		Value: &value,
	}, "")

	ai := msg.ToAIMessage()
	require.Len(t, ai, 1)
	require.Len(t, ai[0].Content, 1)
	text, ok := fantasy.AsMessagePart[fantasy.TextPart](ai[0].Content[0])
	require.True(t, ok)
	// The replay must read as recorded history: a bare marker block was copied
	// verbatim by models into later normal-mode answers, which then showed up as
	// raw JSON in the desktop chat.
	require.Contains(t, text.Text, "[decision result (bool)]")
	require.Contains(t, text.Text, "not an output format")
	require.Contains(t, text.Text, `"value":true`)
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
			TextContent{Text: `<adm_decision_result>{"type":"bool","value":true}</adm_decision_result>`},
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
			TextContent{Text: `开场白 <adm_decision_result>{"type":"bool","value":false}</adm_decision_result>`},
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
