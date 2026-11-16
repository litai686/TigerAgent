package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/notify"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/proto"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
	"github.com/tigerAgent/tigerAgent/internal/skills"
	"github.com/tigerAgent/tigerAgent/internal/terminal"
)

// TestMessageToProtoToolResult ensures that ToolResult metadata,
// data, and MIME type survive the conversion to proto. Without these
// fields the TUI cannot render rich tool output (e.g. syntax-
// highlighted code from view, diffs from edit, images, etc.) and
// falls back to the raw LLM-facing string.
func TestMessageToProtoToolResult(t *testing.T) {
	t.Parallel()

	src := message.Message{
		ID:   "m1",
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{
				ToolCallID: "call-1",
				Name:       "view",
				Content:    "<file>\n  1| hi\n</file>",
				Data:       "base64data",
				MIMEType:   "image/png",
				Metadata:   `{"file_path":"/tmp/x","content":"hi"}`,
				IsError:    false,
			},
		},
	}

	got := messageToProto(src)
	require.Len(t, got.Parts, 1)
	tr, ok := got.Parts[0].(proto.ToolResult)
	require.True(t, ok, "expected proto.ToolResult, got %T", got.Parts[0])
	require.Equal(t, "call-1", tr.ToolCallID)
	require.Equal(t, "view", tr.Name)
	require.Equal(t, "<file>\n  1| hi\n</file>", tr.Content)
	require.Equal(t, "base64data", tr.Data)
	require.Equal(t, "image/png", tr.MIMEType)
	require.Equal(t, `{"file_path":"/tmp/x","content":"hi"}`, tr.Metadata)
	require.False(t, tr.IsError)
}

// A decision result must survive messageToProto and the JSON round trip: the
// desktop only sees the wire payload, so a dropped part makes the client
// report "no valid decision result" even though the turn succeeded.
func TestMessageToProtoDecision(t *testing.T) {
	t.Parallel()

	value := true
	score := 8.25
	src := message.Message{
		ID:   "m2",
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.DecisionContent{
				Kind:       "choice",
				Mode:       "auto",
				Reason:     "robot",
				Selected:   "approve",
				Candidates: []message.DecisionCandidate{{Value: "approve", Label: "批准", Rationale: "safe"}},
				Value:      &value,
				Score:      &score,
				Min:        new(float64),
				Max:        &score,
				Level:      "high",
				Raw:        `{"type":"choice"}`,
			},
			message.Finish{Reason: message.FinishReasonEndTurn},
		},
	}

	got := messageToProto(src)
	require.Len(t, got.Parts, 2)
	dc, ok := got.Parts[0].(proto.DecisionContent)
	require.True(t, ok, "expected proto.DecisionContent, got %T", got.Parts[0])
	require.Equal(t, "choice", dc.Kind)
	require.Equal(t, "auto", dc.Mode)
	require.Equal(t, "approve", dc.Selected)
	require.Len(t, dc.Candidates, 1)
	require.Equal(t, "批准", dc.Candidates[0].Label)
	require.NotNil(t, dc.Value)
	require.True(t, *dc.Value)
	require.NotNil(t, dc.Score)
	require.Equal(t, 8.25, *dc.Score)

	// Wire shape: the part must be serialisable with its type tag.
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"decision"`)
	require.Contains(t, string(raw), `"kind":"choice"`)

	var back proto.Message
	require.NoError(t, json.Unmarshal(raw, &back))
	require.IsType(t, proto.DecisionContent{}, back.Parts[0])
}

// TestSkillsEventToProto_RoundTrip verifies that a pubsub.Event[skills.Event]
// can be wrapped, marshaled, and unmarshaled back through the SSE
// envelope without losing state values or error messages.
func TestSkillsEventToProto_RoundTrip(t *testing.T) {
	t.Parallel()

	src := pubsub.Event[skills.Event]{
		Type: pubsub.UpdatedEvent,
		Payload: skills.Event{
			States: []*skills.SkillState{
				{Name: "ok", Path: "/p/ok", State: skills.StateNormal},
				{Name: "broken", Path: "/p/broken", State: skills.StateError, Err: errors.New("bad frontmatter")},
			},
		},
	}

	env := wrapEvent(src)
	require.NotNil(t, env)
	require.Equal(t, pubsub.PayloadTypeSkillsEvent, env.Type)

	var decoded pubsub.Event[proto.SkillsEvent]
	require.NoError(t, json.Unmarshal(env.Payload, &decoded))
	require.Equal(t, pubsub.UpdatedEvent, decoded.Type)
	require.Len(t, decoded.Payload.States, 2)

	require.Equal(t, "ok", decoded.Payload.States[0].Name)
	require.Equal(t, "/p/ok", decoded.Payload.States[0].Path)
	require.Equal(t, proto.SkillStateNormal, decoded.Payload.States[0].State)
	require.Empty(t, decoded.Payload.States[0].Error)

	require.Equal(t, "broken", decoded.Payload.States[1].Name)
	require.Equal(t, proto.SkillStateError, decoded.Payload.States[1].State)
	require.Equal(t, "bad frontmatter", decoded.Payload.States[1].Error)
}

// TestRunCompleteToProto_RoundTrip verifies that the authoritative
// per-run completion event survives the SSE envelope conversion with
// all reconciliation fields intact. SessionID, MessageID, and Text
// are what non-interactive clients rely on to
// terminate the run loop and guarantee final text on stdout when
// message events arrive out of order.
func TestRunCompleteToProto_RoundTrip(t *testing.T) {
	t.Parallel()

	src := pubsub.Event[notify.RunComplete]{
		Type: pubsub.UpdatedEvent,
		Payload: notify.RunComplete{
			SessionID: "S",
			RunID:     "run-42",
			MessageID: "M",
			Text:      "VERDICT: APPROVED",
			Error:     "",
			Cancelled: false,
		},
	}

	env := wrapEvent(src)
	require.NotNil(t, env)
	require.Equal(t, pubsub.PayloadTypeRunComplete, env.Type)

	var decoded pubsub.Event[proto.RunComplete]
	require.NoError(t, json.Unmarshal(env.Payload, &decoded))
	require.Equal(t, pubsub.UpdatedEvent, decoded.Type)
	require.Equal(t, "S", decoded.Payload.SessionID)
	require.Equal(t, "run-42", decoded.Payload.RunID,
		"RunID must survive the SSE envelope so clients can correlate "+
			"this event with the SendMessage call that produced it")
	require.Equal(t, "M", decoded.Payload.MessageID)
	require.Equal(t, "VERDICT: APPROVED", decoded.Payload.Text)
	require.Empty(t, decoded.Payload.Error)
	require.False(t, decoded.Payload.Cancelled)
}

// TestAgentErrorToProto_PreservesRunID verifies that an async agent
// error notification carries its originating RunID (and SessionID)
// through the SSE envelope. Without these correlators, non-interactive clients
// cannot tell whether an error event belongs to their own run and
// would abort on any unrelated workspace failure.
func TestAgentErrorToProto_PreservesRunID(t *testing.T) {
	t.Parallel()

	src := pubsub.Event[notify.Notification]{
		Type: pubsub.CreatedEvent,
		Payload: notify.Notification{
			SessionID: "S",
			RunID:     "run-99",
			Type:      notify.TypeAgentError,
			Message:   "boom",
		},
	}

	env := wrapEvent(src)
	require.NotNil(t, env)
	require.Equal(t, pubsub.PayloadTypeAgentEvent, env.Type)

	var decoded pubsub.Event[proto.AgentEvent]
	require.NoError(t, json.Unmarshal(env.Payload, &decoded))
	require.Equal(t, proto.AgentEventTypeError, decoded.Payload.Type)
	require.Equal(t, "S", decoded.Payload.SessionID)
	require.Equal(t, "run-99", decoded.Payload.RunID,
		"RunID must survive so observers can attribute the error to its run")
	require.NotNil(t, decoded.Payload.Error)
	require.Equal(t, "boom", decoded.Payload.Error.Error())
}

// TestRunCompleteToProto_Error verifies that error- and cancel-shaped
// RunComplete events round-trip cleanly so clients can distinguish
// "agent failed" (returns non-zero from a non-interactive client) from "agent
// cancelled by user" (clean exit).
func TestRunCompleteToProto_Error(t *testing.T) {
	t.Parallel()

	src := pubsub.Event[notify.RunComplete]{
		Type: pubsub.UpdatedEvent,
		Payload: notify.RunComplete{
			SessionID: "S",
			MessageID: "M",
			Text:      "partial",
			Error:     "context canceled",
			Cancelled: true,
		},
	}

	env := wrapEvent(src)
	require.NotNil(t, env)
	var decoded pubsub.Event[proto.RunComplete]
	require.NoError(t, json.Unmarshal(env.Payload, &decoded))
	require.Equal(t, "context canceled", decoded.Payload.Error)
	require.True(t, decoded.Payload.Cancelled)
}

// TestRunCompleteToProto_EmptyOutput verifies that the empty-output flag
// set on a normally-ended but output-less run survives the SSE envelope,
// so interactive clients can tell the user "the model produced nothing"
// instead of treating the turn as a silent success.
func TestRunCompleteToProto_EmptyOutput(t *testing.T) {
	t.Parallel()

	src := pubsub.Event[notify.RunComplete]{
		Type: pubsub.UpdatedEvent,
		Payload: notify.RunComplete{
			SessionID:   "S",
			RunID:       "run-empty",
			EmptyOutput: true,
		},
	}

	env := wrapEvent(src)
	require.NotNil(t, env)
	require.Equal(t, pubsub.PayloadTypeRunComplete, env.Type)

	var decoded pubsub.Event[proto.RunComplete]
	require.NoError(t, json.Unmarshal(env.Payload, &decoded))
	require.Equal(t, "run-empty", decoded.Payload.RunID)
	require.Empty(t, decoded.Payload.Error)
	require.False(t, decoded.Payload.Cancelled)
	require.True(t, decoded.Payload.EmptyOutput,
		"EmptyOutput must survive the SSE envelope so clients can surface it")

	// Error/cancel-shaped completions must never carry the flag.
	raw, err := json.Marshal(decoded.Payload)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"empty_output":true`)
}

// TestRunCompleteToProto_IncompleteTodos verifies that the leftover todo count
// set when a turn ends with unfinished task-list items survives the SSE
// envelope, so the desktop can warn instead of letting the final message
// ("all done") contradict the todo panel (0/N).
func TestRunCompleteToProto_IncompleteTodos(t *testing.T) {
	t.Parallel()

	src := pubsub.Event[notify.RunComplete]{
		Type: pubsub.UpdatedEvent,
		Payload: notify.RunComplete{
			SessionID:       "S",
			RunID:           "run-todos",
			IncompleteTodos: 4,
		},
	}

	env := wrapEvent(src)
	require.NotNil(t, env)
	require.Equal(t, pubsub.PayloadTypeRunComplete, env.Type)

	var decoded pubsub.Event[proto.RunComplete]
	require.NoError(t, json.Unmarshal(env.Payload, &decoded))
	require.Equal(t, "run-todos", decoded.Payload.RunID)
	require.Equal(t, 4, decoded.Payload.IncompleteTodos,
		"IncompleteTodos must survive the SSE envelope so clients can warn about it")

	raw, err := json.Marshal(decoded.Payload)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"incomplete_todos":4`)
}

// TestAgentThinkingToProto verifies that a "still thinking" notification
// maps to the SSE agent_event with its progress hint preserved, so the
// UI can reassure the user during long silent reasoning phases.
func TestAgentThinkingToProto(t *testing.T) {
	t.Parallel()

	src := pubsub.Event[notify.Notification]{
		Type: pubsub.CreatedEvent,
		Payload: notify.Notification{
			SessionID: "S",
			RunID:     "run-77",
			Type:      notify.TypeAgentThinking,
			Message:   "模型仍在思考… 已持续 60 秒",
		},
	}

	env := wrapEvent(src)
	require.NotNil(t, env)
	require.Equal(t, pubsub.PayloadTypeAgentEvent, env.Type)

	var decoded pubsub.Event[proto.AgentEvent]
	require.NoError(t, json.Unmarshal(env.Payload, &decoded))
	require.Equal(t, proto.AgentEventTypeThinking, decoded.Payload.Type)
	require.Equal(t, "S", decoded.Payload.SessionID)
	require.Equal(t, "run-77", decoded.Payload.RunID)
	require.Equal(t, "模型仍在思考… 已持续 60 秒", decoded.Payload.Progress)
	require.Nil(t, decoded.Payload.Error)
}

// TestSessionFromProtoKeepsWireFields guards the PUT /sessions decode path:
// the request body is proto.Session (snake_case json tags) while
// session.Session has no tags at all, so a direct decode drops every
// multi-word field and the following save writes those zeros back.
func TestSessionFromProtoKeepsWireFields(t *testing.T) {
	var wire proto.Session
	raw := []byte(`{"id":"s1","prompt_tokens":11,"completion_tokens":22,"summary_message_id":"m9","cost":0.5,"todos":[{"content":"t","status":"pending","active_form":"doing t"}]}`)
	require.NoError(t, json.Unmarshal(raw, &wire))

	got := sessionFromProto(wire)
	require.Equal(t, "s1", got.ID)
	require.EqualValues(t, 11, got.PromptTokens)
	require.EqualValues(t, 22, got.CompletionTokens)
	require.Equal(t, "m9", got.SummaryMessageID)
	require.InDelta(t, 0.5, got.Cost, 1e-9)
	require.Len(t, got.Todos, 1)
	require.Equal(t, "t", got.Todos[0].Content)
	require.Equal(t, "pending", string(got.Todos[0].Status))
}

func TestWrapTerminalEventBase64(t *testing.T) {
	t.Parallel()
	ev := pubsub.Event[terminal.Event]{
		Type: pubsub.UpdatedEvent,
		Payload: terminal.Event{
			TerminalID: "t-1",
			Kind:       terminal.KindPTY,
			Event:      terminal.EventOutput,
			Chunk:      &terminal.Chunk{Seq: 7, Stream: terminal.StreamStdout, Data: "\xff\x00"},
		},
	}
	wrapped := wrapEvent(ev)
	require.NotNil(t, wrapped)
	require.Equal(t, pubsub.PayloadTypeTerminalEvent, wrapped.Type)

	var inner pubsub.Event[proto.TerminalEvent]
	require.NoError(t, json.Unmarshal(wrapped.Payload, &inner))
	require.NotNil(t, inner.Payload.Chunk)
	require.Equal(t, "base64", inner.Payload.Chunk.Encoding)
	require.Equal(t, int64(7), inner.Payload.Chunk.Seq)
	require.Equal(t, terminal.StreamStdout, inner.Payload.Chunk.Stream)

	decoded, err := base64.StdEncoding.DecodeString(inner.Payload.Chunk.Data)
	require.NoError(t, err)
	require.Equal(t, []byte{0xff, 0x00}, decoded)
}
