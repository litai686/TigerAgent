package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

func tuiImageAttachment(name string, content []byte) message.Attachment {
	return message.Attachment{
		FileName: name,
		MimeType: "image/png",
		Content:  content,
	}
}

type stubDescriber struct {
	mu       sync.Mutex
	recorded []string
	desc     string
	err      error
}

func (s *stubDescriber) describe(_ context.Context, path, hint string) (string, error) {
	s.mu.Lock()
	s.recorded = append(s.recorded, path+"\x00"+hint)
	s.mu.Unlock()
	return s.desc, s.err
}

func (s *stubDescriber) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.recorded...)
}

func ingestForTest(t *testing.T, dataDir string, attachments []message.Attachment, supportsImages bool, prompt string, describe imageDescriber) ([]message.Attachment, string, []fantasy.FilePart) {
	t.Helper()
	return ingestAttachments(context.Background(), dataDir, "sess-1", attachments, supportsImages, prompt, describe)
}

func TestIngestAttachments_ContentSavedToSessionDir(t *testing.T) {
	dataDir := t.TempDir()
	existing := filepath.Join(t.TempDir(), "already.png")
	if err := os.WriteFile(existing, []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
		{FileName: "notes.txt", MimeType: "text/plain", Content: []byte("hello")},
		{FileName: "already.png", MimeType: "image/png", FilePath: existing, Content: []byte("OLD")},
		{FileName: "paste_1.png", MimeType: "image/png", FilePath: "paste_1.png", Content: []byte("PNGDATA2")},
	}
	stub := &stubDescriber{desc: "测试描述"}

	got, hint, _ := ingestForTest(t, dataDir, attachments, false, "", stub.describe)

	if len(got) != 4 {
		t.Fatalf("want 4 attachments, got %d", len(got))
	}
	for i := 0; i < 2; i++ {
		if got[i].FilePath == "" {
			t.Fatalf("attachment %d not saved to disk", i)
		}
		if len(got[i].Content) != 0 {
			t.Fatalf("attachment %d content not cleared after save", i)
		}
	}
	wantDir := filepath.Join(dataDir, "attachments", "sess-1")
	if !strings.HasPrefix(got[0].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("saved path %q not under %q", got[0].FilePath, wantDir)
	}
	if !strings.HasPrefix(got[1].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("saved path %q not under %q", got[1].FilePath, wantDir)
	}
	if got[2].FilePath != existing {
		t.Fatalf("existing real path changed: %q want %q", got[2].FilePath, existing)
	}
	if got[3].FilePath == "paste_1.png" {
		t.Fatalf("virtual path paste_1.png not persisted to disk")
	}
	if !strings.HasPrefix(got[3].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("virtual attachment saved path %q not under %q", got[3].FilePath, wantDir)
	}
	b, err := os.ReadFile(got[0].FilePath)
	if err != nil || string(b) != "PNGDATA" {
		t.Fatalf("saved content mismatch: %q err=%v", b, err)
	}
	b2, err := os.ReadFile(got[3].FilePath)
	if err != nil || string(b2) != "PNGDATA2" {
		t.Fatalf("virtual attachment content mismatch: %q err=%v", b2, err)
	}
	if !strings.Contains(hint, "view 工具分段读取") {
		t.Errorf("hint missing text guidance: %s", hint)
	}
	if !strings.Contains(hint, "图片内容描述") || !strings.Contains(hint, "测试描述") {
		t.Errorf("hint missing server-side image description: %s", hint)
	}
	if !strings.Contains(hint, "notes.txt") || !strings.Contains(hint, "shot.png") {
		t.Errorf("hint missing attachment names: %s", hint)
	}
}

func TestIngestAttachments_VirtualClipboardPathPersisted(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		{FileName: "paste_1.png", MimeType: "image/png", FilePath: "paste_1.png", Content: []byte("PNGDATA")},
	}
	stub := &stubDescriber{desc: "测试描述"}

	got, hint, _ := ingestForTest(t, dataDir, attachments, false, "", stub.describe)

	if len(got) != 1 {
		t.Fatalf("want 1 attachment, got %d", len(got))
	}
	wantDir := filepath.Join(dataDir, "attachments", "sess-1")
	if !strings.HasPrefix(got[0].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("clipboard image not persisted, FilePath=%q", got[0].FilePath)
	}
	if len(got[0].Content) != 0 {
		t.Fatalf("content not cleared: %d bytes", len(got[0].Content))
	}
	if !strings.Contains(hint, "图片内容描述") {
		t.Errorf("hint missing server-side description: %s", hint)
	}
	if !strings.Contains(hint, filepath.ToSlash(got[0].FilePath)) {
		t.Errorf("hint should reference persisted real path %q: %s", got[0].FilePath, hint)
	}
}

func TestIngestAttachments_NonexistentAbsolutePathPersisted(t *testing.T) {
	dataDir := t.TempDir()
	deadPath := filepath.Join(t.TempDir(), "gone.png")
	attachments := []message.Attachment{
		{FileName: "gone.png", MimeType: "image/png", FilePath: deadPath, Content: []byte("PNGDATA")},
	}
	stub := &stubDescriber{desc: "测试描述"}

	got, _, _ := ingestForTest(t, dataDir, attachments, false, "", stub.describe)

	wantDir := filepath.Join(dataDir, "attachments", "sess-1")
	if !strings.HasPrefix(got[0].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("dead absolute path not persisted, FilePath=%q", got[0].FilePath)
	}
	if b, err := os.ReadFile(got[0].FilePath); err != nil || string(b) != "PNGDATA" {
		t.Fatalf("persisted content mismatch: %q err=%v", b, err)
	}
}

func TestIngestAttachments_TextModelDescribesServerSide(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
	}
	stub := &stubDescriber{desc: "一张测试截图"}

	got, hint, inlineFiles := ingestForTest(t, dataDir, attachments, false, "看看这张图", stub.describe)
	if !strings.Contains(hint, "一张测试截图") || !strings.Contains(hint, "shot.png") {
		t.Errorf("hint missing server-side description: %s", hint)
	}
	if strings.Contains(hint, "tigerAgent") || strings.Contains(hint, ` vision "`) {
		t.Errorf("text model must not be given a command to execute, got: %s", hint)
	}
	if len(got) != 1 || len(got[0].Content) != 0 {
		t.Errorf("image Content should be cleared (no inlining), got: %+v", got)
	}
	if len(inlineFiles) != 0 {
		t.Errorf("text model should not produce inlineFiles, got %d", len(inlineFiles))
	}
	if got[0].FilePath == "" {
		t.Errorf("image should be cached to disk")
	}
	calls := stub.calls()
	if len(calls) != 1 {
		t.Fatalf("describe should be called once, got %d", len(calls))
	}
	if !strings.HasSuffix(calls[0], "\x00看看这张图") {
		t.Errorf("describe hint should be the user prompt, got %q", calls[0])
	}
}

func TestIngestAttachments_VisionModelInlinesContent(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
	}
	stub := &stubDescriber{desc: "不应被调用"}

	got, hint, inlineFiles := ingestForTest(t, dataDir, attachments, true, "", stub.describe)
	if len(inlineFiles) != 1 {
		t.Fatalf("want 1 inline file, got %d", len(inlineFiles))
	}
	if !bytes.Equal(inlineFiles[0].Data, []byte("PNGDATA")) {
		t.Errorf("inline data mismatch: %q", inlineFiles[0].Data)
	}
	if inlineFiles[0].MediaType != "image/png" {
		t.Errorf("inline mime mismatch: %s", inlineFiles[0].MediaType)
	}
	if hint != "" {
		t.Errorf("vision model should not get any hint, got: %s", hint)
	}
	if len(stub.calls()) != 0 {
		t.Errorf("vision-capable model should not trigger server-side describe")
	}
	if len(got) != 1 || len(got[0].Content) != 0 {
		t.Errorf("content should be cleared (not persisted), got: %+v", got)
	}
	if got[0].FilePath == "" {
		t.Errorf("image should still be cached to disk")
	}
	if _, err := os.Stat(got[0].FilePath); err != nil {
		t.Errorf("cached file missing: %v", err)
	}
}

func TestIngestAttachments_VisionModelInlinesContent_OnlyThisTurn(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
	}
	stub := &stubDescriber{desc: "再次识别描述"}

	got, _, inlineFiles := ingestForTest(t, dataDir, attachments, true, "", stub.describe)
	if len(inlineFiles) != 1 {
		t.Fatalf("first ingest should inline, got %d", len(inlineFiles))
	}
	next := []message.Attachment{
		{FileName: "shot.png", MimeType: "image/png", FilePath: got[0].FilePath},
	}
	_, hint2, inline2 := ingestForTest(t, dataDir, next, true, "", stub.describe)
	if len(inline2) != 0 {
		t.Errorf("second ingest should not inline (no base64), got %d", len(inline2))
	}
	if !strings.Contains(hint2, "再次识别描述") {
		t.Errorf("second ingest should fall back to server-side describe, got: %s", hint2)
	}
}

func TestIngestAttachments_MixedAttachmentsVisionModel(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
		{FileName: "notes.txt", MimeType: "text/plain", Content: []byte("hello")},
	}
	stub := &stubDescriber{desc: "不应被调用"}

	got, hint, inlineFiles := ingestForTest(t, dataDir, attachments, true, "", stub.describe)
	if len(inlineFiles) != 1 {
		t.Fatalf("want 1 inline file, got %d", len(inlineFiles))
	}
	if !strings.Contains(hint, "view 工具分段读取") || !strings.Contains(hint, "notes.txt") {
		t.Errorf("text guidance missing: %s", hint)
	}
	if strings.Contains(hint, "图片内容描述") {
		t.Errorf("inlined image must not be described server-side, got: %s", hint)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 attachments, got %d", len(got))
	}
	for i := range got {
		if got[i].FilePath == "" {
			t.Errorf("attachment %d not persisted", i)
		}
	}
}

func TestIngestAttachments_VisionModelExistingPathInline(t *testing.T) {
	dataDir := t.TempDir()
	existing := filepath.Join(t.TempDir(), "already.png")
	if err := os.WriteFile(existing, []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	attachments := []message.Attachment{
		{FileName: "already.png", MimeType: "image/png", FilePath: existing, Content: []byte("COMPRESSED")},
	}
	stub := &stubDescriber{desc: "不应被调用"}

	got, _, inlineFiles := ingestForTest(t, dataDir, attachments, true, "", stub.describe)
	if got[0].FilePath != existing {
		t.Errorf("existing path should be kept, got %q want %q", got[0].FilePath, existing)
	}
	if len(inlineFiles) != 1 || string(inlineFiles[0].Data) != "COMPRESSED" {
		t.Errorf("should inline the base64 content, got %+v", inlineFiles)
	}
}

func TestIngestAttachments_VisionModelEmptyContentFallsBack(t *testing.T) {
	dataDir := t.TempDir()
	existing := filepath.Join(t.TempDir(), "x.png")
	if err := os.WriteFile(existing, []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	attachments := []message.Attachment{
		{FileName: "x.png", MimeType: "image/png", FilePath: existing},
	}
	stub := &stubDescriber{desc: "路径兜底描述"}

	_, hint, inlineFiles := ingestForTest(t, dataDir, attachments, true, "", stub.describe)
	if len(inlineFiles) != 0 {
		t.Errorf("no base64 → no inline, got %d", len(inlineFiles))
	}
	if !strings.Contains(hint, "路径兜底描述") {
		t.Errorf("path-only image should be described server-side, got: %s", hint)
	}
}

func TestIngestAttachments_ImageWithNoContentNoPath(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		{FileName: "ghost.png", MimeType: "image/png"},
	}
	stub := &stubDescriber{desc: "不应被调用"}

	got, hint, inlineFiles := ingestForTest(t, dataDir, attachments, true, "", stub.describe)
	if len(inlineFiles) != 0 {
		t.Errorf("no content → no inline, got %d", len(inlineFiles))
	}
	if !strings.Contains(hint, "保存失败") {
		t.Errorf("should report save failure, got: %s", hint)
	}
	if strings.Contains(hint, "图片内容描述") {
		t.Errorf("must not describe a nonexistent image, got: %s", hint)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 attachment, got %d", len(got))
	}
}

func TestIngestAttachments_DescribeInjectionFormat(t *testing.T) {
	dataDir := t.TempDir()
	imgPath := filepath.Join(t.TempDir(), "测试图片.png")
	if err := os.WriteFile(imgPath, []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	attachments := []message.Attachment{
		{FileName: "shot.png", MimeType: "image/png", FilePath: imgPath},
	}
	stub := &stubDescriber{desc: "格式校验描述"}

	_, hint, _ := ingestForTest(t, dataDir, attachments, false, "", stub.describe)
	if strings.Contains(hint, `\`) {
		t.Errorf("hint contains backslash path: %s", hint)
	}
	if !strings.Contains(hint, filepath.ToSlash(imgPath)) {
		t.Errorf("hint should reference the slash path (%s): %s", filepath.ToSlash(imgPath), hint)
	}
	if strings.Contains(hint, ` vision "`) {
		t.Errorf("hint must not carry an executable command: %s", hint)
	}
}

func TestIngestAttachments_DescribeHintFromPrompt(t *testing.T) {
	dataDir := t.TempDir()
	imgPath := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(imgPath, []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	attachments := []message.Attachment{
		{FileName: "a.png", MimeType: "image/png", FilePath: imgPath},
	}

	stub := &stubDescriber{desc: "d"}
	ingestForTest(t, dataDir, attachments, false, "提取报错信息", stub.describe)
	if !strings.HasSuffix(stub.calls()[0], "\x00提取报错信息") {
		t.Errorf("hint should be the user prompt, got %q", stub.calls()[0])
	}

	stub2 := &stubDescriber{desc: "d"}
	ingestForTest(t, dataDir, attachments, false, "   ", stub2.describe)
	if !strings.HasSuffix(stub2.calls()[0], "\x00"+defaultDescribeHint) {
		t.Errorf("empty prompt should use default hint, got %q", stub2.calls()[0])
	}

	long := strings.Repeat("长", maxDescribeHintRunes+100)
	stub3 := &stubDescriber{desc: "d"}
	ingestForTest(t, dataDir, attachments, false, long, stub3.describe)
	parts := strings.SplitN(stub3.calls()[0], "\x00", 2)
	if got := []rune(parts[1]); len(got) != maxDescribeHintRunes {
		t.Errorf("hint should be truncated to %d runes, got %d", maxDescribeHintRunes, len(got))
	}
}

func TestIngestAttachments_DescribeFailureDegradation(t *testing.T) {
	dataDir := t.TempDir()
	imgPath := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(imgPath, []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	attachments := []message.Attachment{
		{FileName: "a.png", MimeType: "image/png", FilePath: imgPath},
	}

	fail := func(context.Context, string, string) (string, error) {
		return "", fmt.Errorf("识别模型不可用")
	}
	_, hint, _ := ingestForTest(t, dataDir, attachments, false, "", fail)
	if !strings.Contains(hint, "图片识别失败") || !strings.Contains(hint, "重新截图上传") {
		t.Errorf("failure should degrade to a hint, got: %s", hint)
	}
	if strings.Contains(hint, "图片内容描述") {
		t.Errorf("failed describe must not inject a description, got: %s", hint)
	}

	empty := func(context.Context, string, string) (string, error) {
		return "   ", nil
	}
	_, hint2, _ := ingestForTest(t, dataDir, attachments, false, "", empty)
	if !strings.Contains(hint2, "识别模型未返回内容") {
		t.Errorf("empty description should degrade, got: %s", hint2)
	}
}

func TestIngestAttachments_MultiImageOrderAndCap(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "attachments", "sess-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var attachments []message.Attachment
	total := maxImagesPerTurn + 2
	for i := 0; i < total; i++ {
		p := filepath.Join(dir, fmt.Sprintf("img%d.png", i))
		if err := os.WriteFile(p, []byte("X"), 0o644); err != nil {
			t.Fatal(err)
		}
		attachments = append(attachments, message.Attachment{
			FileName: fmt.Sprintf("img%d.png", i), MimeType: "image/png", FilePath: p,
		})
	}
	stub := &stubDescriber{desc: "d"}

	_, hint, _ := ingestForTest(t, dataDir, attachments, false, "", stub.describe)

	calls := stub.calls()
	if len(calls) != maxImagesPerTurn {
		t.Fatalf("only first %d images should be described, got %d calls", maxImagesPerTurn, len(calls))
	}
	seen := map[string]bool{}
	for _, call := range calls {
		seen[strings.SplitN(call, "\x00", 2)[0]] = true
	}
	for i := 0; i < maxImagesPerTurn; i++ {
		want := filepath.Join(dir, fmt.Sprintf("img%d.png", i))
		if !seen[want] {
			t.Errorf("img%d should be described, calls: %v", i, calls)
		}
	}
	descLines := strings.Split(hint, "\n")
	var order []string
	for _, line := range descLines {
		if !strings.Contains(line, "图片内容描述") {
			continue
		}
		for i := 0; i < total; i++ {
			if strings.Contains(line, fmt.Sprintf("img%d.png", i)) {
				order = append(order, fmt.Sprintf("img%d", i))
			}
		}
	}
	if len(order) != maxImagesPerTurn {
		t.Fatalf("want %d description lines, got %d: %s", maxImagesPerTurn, len(order), hint)
	}
	for i, name := range order {
		if name != fmt.Sprintf("img%d", i) {
			t.Errorf("description line %d should be %s, got %s (hint: %s)", i, fmt.Sprintf("img%d", i), name, hint)
		}
	}
	if got := strings.Count(hint, "未识别（单轮图片上限"); got != 2 {
		t.Errorf("want 2 over-limit notices, got %d: %s", got, hint)
	}
}

func TestIngestAttachments_MultiImageConcurrency(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "attachments", "sess-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var attachments []message.Attachment
	for i := 0; i < 5; i++ {
		p := filepath.Join(dir, fmt.Sprintf("img%d.png", i))
		if err := os.WriteFile(p, []byte("X"), 0o644); err != nil {
			t.Fatal(err)
		}
		attachments = append(attachments, message.Attachment{
			FileName: fmt.Sprintf("img%d.png", i), MimeType: "image/png", FilePath: p,
		})
	}
	var mu sync.Mutex
	running, peak := 0, 0
	concurrent := func(_ context.Context, _ string, _ string) (string, error) {
		mu.Lock()
		running++
		if running > peak {
			peak = running
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return "d", nil
	}
	_, hint, _ := ingestForTest(t, dataDir, attachments, false, "", concurrent)
	if strings.Count(hint, "图片内容描述") != 5 {
		t.Fatalf("all 5 images should be described: %s", hint)
	}
	mu.Lock()
	defer mu.Unlock()
	if peak < 2 {
		t.Errorf("describes should run concurrently, peak concurrency = %d (serial)", peak)
	}
	if peak > maxImageDescribeConcurrency {
		t.Errorf("peak concurrency %d exceeds limit %d", peak, maxImageDescribeConcurrency)
	}
}

func TestIngestAttachments_UnsupportedAndUnknownMime(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		{FileName: "archive.zip", MimeType: "application/zip", FilePath: "C:/a.zip"},
		{FileName: "mystery.bin", MimeType: "", FilePath: "C:/m.bin"},
	}
	stub := &stubDescriber{desc: "不应被调用"}

	_, hint, _ := ingestForTest(t, dataDir, attachments, false, "", stub.describe)
	if !strings.Contains(hint, "暂不支持") || !strings.Contains(hint, "archive.zip") {
		t.Errorf("unsupported mime hint missing: %s", hint)
	}
	if !strings.Contains(hint, "MIME 类型未知") || !strings.Contains(hint, "mystery.bin") {
		t.Errorf("unknown mime hint missing: %s", hint)
	}
}

func TestIngestAttachments_JSONLinesUsesJQHint(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		{FileName: "app.jsonl", MimeType: "application/jsonl", Content: []byte(`{"level":"INFO"}`)},
	}

	_, hint, _ := ingestForTest(t, dataDir, attachments, false, "", nil)
	if !strings.Contains(hint, "jq") {
		t.Errorf("hint missing jq guidance: %s", hint)
	}
	if strings.Contains(hint, "view 工具分段读取") {
		t.Errorf("JSONL hint should not fall back to view guidance: %s", hint)
	}
}

func TestIngestAttachments_PathTraversalName(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("../../evil.png", []byte("X")),
	}
	stub := &stubDescriber{desc: "d"}

	got, _, _ := ingestForTest(t, dataDir, attachments, false, "", stub.describe)
	dir := filepath.Dir(got[0].FilePath)
	if filepath.Clean(dir) != filepath.Clean(filepath.Join(dataDir, "attachments", "sess-1")) {
		t.Fatalf("path traversal escaped session dir: %q", got[0].FilePath)
	}
	base := filepath.Base(got[0].FilePath)
	if strings.ContainsAny(base, `/\`) {
		t.Fatalf("sanitized name still contains separators: %q", base)
	}
}

func TestEnforceSessionAttachmentCap(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "attachments", "sess-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxSessionAttachments+5; i++ {
		if err := os.WriteFile(filepath.Join(dir, "f"+strconv.Itoa(i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	enforceSessionAttachmentCap(dir)
	entries, _ := os.ReadDir(dir)
	if len(entries) > maxSessionAttachments {
		t.Fatalf("cap not enforced: %d files remain", len(entries))
	}
	if _, err := os.Stat(filepath.Join(dir, "f0")); !os.IsNotExist(err) {
		t.Errorf("oldest file f0 should be removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "f"+strconv.Itoa(maxSessionAttachments+4))); err != nil {
		t.Errorf("newest file should survive: %v", err)
	}
}

func TestSafeAttachmentName(t *testing.T) {
	cases := map[string]string{
		"a.png":      "a.png",
		"../../evil": "_.._evil",
		"a/b\\c:d":   "a_b_c_d",
		"":           "attachment",
		"....":       "attachment",
		"中文名.png":    "___.png",
	}
	for in, want := range cases {
		if got := safeAttachmentName(in); got != want {
			t.Errorf("safeAttachmentName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanupSessionAttachments(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "attachments", "sess-9")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	CleanupSessionAttachments(dataDir, "sess-9")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("session attachment dir should be removed")
	}
}
