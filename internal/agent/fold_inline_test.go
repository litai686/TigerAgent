package agent

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// 折叠插入（fold-in）图片回归：coordinator 的 ingestAttachments 在 agent.Run
// 判定会话 busy 之前就已执行，多模态主模型的图片 base64 被搬进
// SessionAgentCall.InlineFiles（附件 Content 清空、且不注入识别引导）。
// 因此折叠进来的 prompt 必须把 InlineFiles 交给 wire 消息，否则该图片对模型
// 完全不可见：既没有 image part，也没有服务端识别描述。
func TestFoldPathQueuedInlineFilesReachWireMessage(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	ingested, hint, inline := ingestAttachments(
		t.Context(), dataDir, "sess-fold",
		[]message.Attachment{tuiImageAttachment("shot.png", []byte("PNGDATA"))}, true, "",
		func(context.Context, string, string) (string, error) {
			return "", fmt.Errorf("describe should not be called for inlined images")
		})
	require.Len(t, inline, 1, "vision-capable model should move the image into InlineFiles")
	require.Empty(t, hint, "inlined images must not fall back to vision guidance")
	require.Empty(t, ingested[0].Content, "attachment content is cleared once inlined")

	sa, _ := newStreamTestAgent(t)
	sess, err := sa.sessions.Create(t.Context(), "fold")
	require.NoError(t, err)

	// 模拟 busy 会话下入队的无 RunID prompt（桌面端折叠插入）。
	sa.enqueueCall(SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "看这张图",
		Attachments:     ingested,
		InlineFiles:     inline,
		MaxOutputTokens: 1000,
	})

	fold, canceled := sa.drainQueueForStep(sess.ID)
	require.Empty(t, canceled)
	require.Len(t, fold, 1)
	require.Len(t, fold[0].InlineFiles, 1, "queued call must retain InlineFiles through the queue")

	msg := sa.wireMessageForFolded(fold[0])
	var images []llm.ContentPart
	for _, part := range msg.Content {
		if part.Type == llm.PartImage {
			images = append(images, part)
		}
	}
	require.Len(t, images, 1, "the folded prompt must carry the image inline on the wire")
	require.Contains(t, images[0].ImageURL, "data:image/png;base64,", "image part must be a data URI")
}
