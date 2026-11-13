package agent

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

var toolImageBytes = []byte("\x89PNG\r\n\x1a\nfake-image-bytes")

func toolImageResponse() fantasy.ToolResponse {
	return fantasy.NewImageResponse(toolImageBytes, "image/png")
}

func expectedDataURI() string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(toolImageBytes)
}

// A tool that returns an image must reach a vision-capable model, which the
// OpenAI-compatible protocol only allows through a user message. Missing this
// hoist is silent: the tool result travels as plain text and the image is lost.
func TestToolResultWireMessagesHoistsImageForVisionModel(t *testing.T) {
	t.Parallel()

	msgs := toolResultWireMessages(toolImageResponse(), "call-1", true)
	require.Len(t, msgs, 2, "tool message plus the synthetic image message")

	require.Equal(t, llm.RoleTool, msgs[0].Role)
	require.Equal(t, "call-1", msgs[0].ToolCallID)
	require.Empty(t, msgs[0].Content)

	require.Equal(t, llm.RoleUser, msgs[1].Role)
	require.Len(t, msgs[1].Content, 2)
	require.Equal(t, llm.PartText, msgs[1].Content[0].Type)
	require.Equal(t, llm.PartImage, msgs[1].Content[1].Type)
	require.Equal(t, expectedDataURI(), msgs[1].Content[1].ImageURL)
}

func TestToolResultWireMessagesSkipsImageForTextOnlyModel(t *testing.T) {
	t.Parallel()

	msgs := toolResultWireMessages(toolImageResponse(), "call-1", false)
	require.Len(t, msgs, 1, "text-only models must not receive image parts")
	require.Equal(t, llm.RoleTool, msgs[0].Role)
}

func TestToolResultWireMessagesLeavesTextResultsAlone(t *testing.T) {
	t.Parallel()

	msgs := toolResultWireMessages(fantasy.NewTextResponse("plain output"), "call-2", true)
	require.Len(t, msgs, 1)
	require.Equal(t, "plain output", msgs[0].RawText)
}

// History reloaded on the next turn stores tool images base64-encoded inside
// the tool result part; they must be re-hoisted, otherwise the image is only
// visible during the turn that produced it.
func TestFantasyMessagesToLLMHoistsToolResultImages(t *testing.T) {
	t.Parallel()

	history := []fantasy.Message{
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{
			fantasy.ToolCallPart{ToolCallID: "call-1", ToolName: "view", Input: `{"file_path":"a.png"}`},
		}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			fantasy.ToolResultPart{
				ToolCallID: "call-1",
				Output: fantasy.ToolResultOutputContentMedia{
					Data:      base64.StdEncoding.EncodeToString(toolImageBytes),
					MediaType: "image/png",
				},
			},
		}},
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{
			fantasy.TextPart{Text: "I can see the image."},
		}},
	}

	got := fantasyMessagesToLLM(history, true)
	require.Len(t, got, 4, "tool message, hoisted image message, then the assistant reply")
	require.Equal(t, llm.RoleTool, got[1].Role)
	require.Equal(t, "call-1", got[1].ToolCallID)
	require.Equal(t, llm.RoleUser, got[2].Role)
	require.Len(t, got[2].Content, 2)
	require.Equal(t, llm.PartImage, got[2].Content[1].Type)
	require.Equal(t, expectedDataURI(), got[2].Content[1].ImageURL)
	require.Equal(t, llm.RoleAssistant, got[3].Role)
}

func TestFantasyMessagesToLLMDropsToolImagesForTextOnlyModel(t *testing.T) {
	t.Parallel()

	history := []fantasy.Message{
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			fantasy.ToolResultPart{
				ToolCallID: "call-1",
				Output: fantasy.ToolResultOutputContentMedia{
					Data:      base64.StdEncoding.EncodeToString(toolImageBytes),
					MediaType: "image/png",
				},
			},
		}},
	}

	got := fantasyMessagesToLLM(history, false)
	require.Len(t, got, 1, "no synthetic image message for text-only models")
	require.Equal(t, llm.RoleTool, got[0].Role)
}

// Several tools returning images in one step must yield exactly one synthetic
// user message, placed after all of their tool messages: splitting the tool run
// would break the assistant tool_call / tool result pairing.
func TestFantasyMessagesToLLMKeepsToolRunContiguous(t *testing.T) {
	t.Parallel()

	history := []fantasy.Message{
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			fantasy.ToolResultPart{
				ToolCallID: "call-1",
				Output: fantasy.ToolResultOutputContentMedia{
					Data:      base64.StdEncoding.EncodeToString(toolImageBytes),
					MediaType: "image/png",
				},
			},
		}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			fantasy.ToolResultPart{
				ToolCallID: "call-2",
				Output: fantasy.ToolResultOutputContentMedia{
					Data:      base64.StdEncoding.EncodeToString(toolImageBytes),
					MediaType: "image/jpeg",
				},
			},
		}},
	}

	got := fantasyMessagesToLLM(history, true)
	require.Len(t, got, 3)
	require.Equal(t, llm.RoleTool, got[0].Role)
	require.Equal(t, llm.RoleTool, got[1].Role)
	require.Equal(t, llm.RoleUser, got[2].Role)
	require.Len(t, got[2].Content, 3, "placeholder text plus both images")
	require.Equal(t, "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(toolImageBytes), got[2].Content[2].ImageURL)
}
