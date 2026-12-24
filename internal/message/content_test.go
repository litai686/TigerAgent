package message

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

func makeTestAttachments(n int, contentSize int) []Attachment {
	attachments := make([]Attachment, n)
	content := []byte(strings.Repeat("x", contentSize))
	for i := range n {
		attachments[i] = Attachment{
			FilePath: fmt.Sprintf("/path/to/file%d.txt", i),
			MimeType: "text/plain",
			Content:  content,
		}
	}
	return attachments
}

func TestToAIMessage_CorruptedMediaData(t *testing.T) {
	t.Parallel()

	msg := &Message{
		Role: Tool,
		Parts: []ContentPart{
			ToolResult{
				ToolCallID: "call_123",
				Name:       "screenshot",
				Content:    "Loaded image/png content",
				Data:       "abc\x80def",
				MIMEType:   "image/png",
			},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)

	part, ok := messages[0].Content[0].(fantasy.ToolResultPart)
	require.True(t, ok)

	require.Equal(t, "call_123", part.ToolCallID)

	textContent, ok := part.Output.(fantasy.ToolResultOutputContentText)
	require.True(t, ok, "corrupted media should be downgraded to text")
	require.Equal(t, mediaLoadFailedPlaceholder, textContent.Text)
}

func TestToAIMessage_ValidMediaData(t *testing.T) {
	t.Parallel()

	validBase64 := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4E, 0x47})

	msg := &Message{
		Role: Tool,
		Parts: []ContentPart{
			ToolResult{
				ToolCallID: "call_456",
				Name:       "screenshot",
				Content:    "Loaded image/png content",
				Data:       validBase64,
				MIMEType:   "image/png",
			},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)

	part, ok := messages[0].Content[0].(fantasy.ToolResultPart)
	require.True(t, ok)

	require.Equal(t, "call_456", part.ToolCallID)

	mediaContent, ok := part.Output.(fantasy.ToolResultOutputContentMedia)
	require.True(t, ok, "valid media should remain as media")
	require.Equal(t, validBase64, mediaContent.Data)
	require.Equal(t, "image/png", mediaContent.MediaType)
}

func TestToAIMessage_ASCIIButInvalidBase64(t *testing.T) {
	t.Parallel()

	msg := &Message{
		Role: Tool,
		Parts: []ContentPart{
			ToolResult{
				ToolCallID: "call_789",
				Name:       "screenshot",
				Content:    "Loaded image/png content",
				Data:       "not-valid-base64!!!",
				MIMEType:   "image/png",
			},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)

	part, ok := messages[0].Content[0].(fantasy.ToolResultPart)
	require.True(t, ok)

	require.Equal(t, "call_789", part.ToolCallID)

	textContent, ok := part.Output.(fantasy.ToolResultOutputContentText)
	require.True(t, ok, "ASCII but invalid base64 should be downgraded to text")
	require.Equal(t, mediaLoadFailedPlaceholder, textContent.Text)
}

func BenchmarkPromptWithTextAttachments(b *testing.B) {
	cases := []struct {
		name        string
		numFiles    int
		contentSize int
	}{
		{"1file_100bytes", 1, 100},
		{"5files_1KB", 5, 1024},
		{"10files_10KB", 10, 10 * 1024},
		{"20files_50KB", 20, 50 * 1024},
	}

	for _, tc := range cases {
		attachments := makeTestAttachments(tc.numFiles, tc.contentSize)
		prompt := "Process these files"

		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				_ = PromptWithTextAttachments(prompt, attachments)
			}
		})
	}
}

func TestToAIMessage_UserImageBinaryContentEmptyDataNotReplayed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	img := filepath.Join(dir, "img.png")
	require.NoError(t, os.WriteFile(img, []byte("PNG"), 0o644))

	msg := &Message{
		Role: User,
		Parts: []ContentPart{
			TextContent{Text: "分析这张图"},
			BinaryContent{Path: img, MIMEType: "image/png", Data: nil},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	for _, p := range messages[0].Content {
		if _, ok := p.(fantasy.FilePart); ok {
			t.Fatalf("image with empty Data must not be replayed as FilePart: %+v", p)
		}
	}
	textPart, ok := messages[0].Content[0].(fantasy.TextPart)
	require.True(t, ok, "first part should be text")
	require.Contains(t, textPart.Text, "img.png")
	require.Contains(t, textPart.Text, "重新发送")
	require.NotContains(t, textPart.Text, "vision")
	msgOnlyImg := &Message{
		Role: User,
		Parts: []ContentPart{
			BinaryContent{Path: filepath.Join(dir, "b.png"), MIMEType: "image/png", Data: nil},
		},
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.png"), []byte("PNG"), 0o644))
	messages2 := msgOnlyImg.ToAIMessage()
	require.Len(t, messages2, 1)
	tp, ok := messages2[0].Content[0].(fantasy.TextPart)
	require.True(t, ok, "pure-image message should still carry the replay placeholder")
	require.Contains(t, tp.Text, "b.png")
	require.NotContains(t, tp.Text, "vision")
}

func TestToAIMessage_StaleImageCacheSkipsReplayHint(t *testing.T) {
	t.Parallel()

	msg := &Message{
		Role: User,
		Parts: []ContentPart{
			TextContent{Text: "看下这张图"},
			BinaryContent{Path: filepath.Join(t.TempDir(), "gone.png"), MIMEType: "image/png", Data: nil},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	textPart, ok := messages[0].Content[0].(fantasy.TextPart)
	require.True(t, ok)
	require.Equal(t, "看下这张图", textPart.Text)
	require.NotContains(t, textPart.Text, "vision")
}
