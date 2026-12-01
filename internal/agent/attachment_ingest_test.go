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

// 构造一个 base64 附件（TUI 粘贴图片场景：Content 非空、无 FilePath）。
func tuiImageAttachment(name string, content []byte) message.Attachment {
	return message.Attachment{
		FileName: name,
		MimeType: "image/png",
		Content:  content,
	}
}

// stubDescriber 返回记录调用的桩实现：每次调用把 path 和 hint 追加到 recorded
// （互斥锁保护，并发识别场景安全），并返回固定描述 / 错误。
type stubDescriber struct {
	mu       sync.Mutex
	recorded []string // 每项 "path\x00hint"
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
	// 已存在于磁盘的真实绝对路径附件（ADM 桌面端 save_attachment_file 场景：
	// Content 为空；这里模拟带 Content 的 drag&drop 场景，路径应原样保留）。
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
	// 1) 前两个 Content 已落盘并设置 FilePath
	for i := 0; i < 2; i++ {
		if got[i].FilePath == "" {
			t.Fatalf("attachment %d not saved to disk", i)
		}
		if len(got[i].Content) != 0 {
			t.Fatalf("attachment %d content not cleared after save", i)
		}
	}
	// 落盘目录 = <data_dir>/attachments/sess-1/
	wantDir := filepath.Join(dataDir, "attachments", "sess-1")
	if !strings.HasPrefix(got[0].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("saved path %q not under %q", got[0].FilePath, wantDir)
	}
	if !strings.HasPrefix(got[1].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("saved path %q not under %q", got[1].FilePath, wantDir)
	}
	// 已存在磁盘的真实绝对路径附件不被移动、不改路径
	if got[2].FilePath != existing {
		t.Fatalf("existing real path changed: %q want %q", got[2].FilePath, existing)
	}
	// 虚拟相对路径（TUI 剪贴板粘贴的 paste_N.png）必须落盘，且 FilePath 变为真实绝对路径
	if got[3].FilePath == "paste_1.png" {
		t.Fatalf("virtual path paste_1.png not persisted to disk")
	}
	if !strings.HasPrefix(got[3].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("virtual attachment saved path %q not under %q", got[3].FilePath, wantDir)
	}
	// 2) 文件内容正确
	b, err := os.ReadFile(got[0].FilePath)
	if err != nil || string(b) != "PNGDATA" {
		t.Fatalf("saved content mismatch: %q err=%v", b, err)
	}
	b2, err := os.ReadFile(got[3].FilePath)
	if err != nil || string(b2) != "PNGDATA2" {
		t.Fatalf("virtual attachment content mismatch: %q err=%v", b2, err)
	}
	// 3) 纯文本模型：hint 含 view 引导 + 服务端图片描述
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

// 回归：TUI 剪贴板粘贴图片（FilePath 为虚拟名 paste_N.png、非绝对路径）必须落盘，
// 这是修复前 "图片文件 paste_1.png 在磁盘上不存在" 的根因场景。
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

// 回归：绝对路径但磁盘上不存在（引用了已删除的临时文件）且带 Content 时，也必须落盘，
// 而不是继续指向失效路径导致识别/读取失败。
func TestIngestAttachments_NonexistentAbsolutePathPersisted(t *testing.T) {
	dataDir := t.TempDir()
	deadPath := filepath.Join(t.TempDir(), "gone.png") // 绝对路径，但从未创建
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

// 纯文本主模型（supportsImages=false）：图片清空 Content + 服务端直调识别、
// 描述注入 <system_info> + 落盘缓存。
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
	// hint 来源 = 当轮 prompt
	calls := stub.calls()
	if len(calls) != 1 {
		t.Fatalf("describe should be called once, got %d", len(calls))
	}
	if !strings.HasSuffix(calls[0], "\x00看看这张图") {
		t.Errorf("describe hint should be the user prompt, got %q", calls[0])
	}
}

// 多模态主模型（supportsImages=true）：base64 当轮内联（inlineFiles，wire-only
// 不落库）、不调用识别、不注入引导、仍落盘缓存（供后续轮次二次识别）。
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

// 下轮重放：同一附件（FilePath 已存在、Content 空）→ 不重放 base64（无新
// inlineFiles），服务端直调识别、描述注入 <system_info>（即"再次识别"入口）。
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
	// 模拟下轮：客户端只传 file_path（Content 空）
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

// 混合附件：多模态模型下图片进 inlineFiles、文本走 view 引导，均落盘。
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

// 粘贴场景：FilePath 真实存在 + base64 → 不重复写盘（保留原路径）、仍内联。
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

// 极端：supportsImages=true 但 Content 为空（纯路径兼容场景）→ 服务端直调识别。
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

// 极端：图片既无 Content 也无 FilePath → 注入错误矩阵 #2 提示（附件保存失败），
// 不产生无效引导。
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

// 描述注入格式：必须含正斜杠路径（Windows 下反斜杠路径会被 bash/工具误读，
// 虽然不再注入命令，路径展示仍统一 ToSlash），且不携带任何可执行命令。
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

// hint 来源：当轮 prompt；空 prompt 用默认值；超长 prompt 截断到 maxDescribeHintRunes。
func TestIngestAttachments_DescribeHintFromPrompt(t *testing.T) {
	dataDir := t.TempDir()
	imgPath := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(imgPath, []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	attachments := []message.Attachment{
		{FileName: "a.png", MimeType: "image/png", FilePath: imgPath},
	}

	// 1) prompt 非空 → 原样作为 hint
	stub := &stubDescriber{desc: "d"}
	ingestForTest(t, dataDir, attachments, false, "提取报错信息", stub.describe)
	if !strings.HasSuffix(stub.calls()[0], "\x00提取报错信息") {
		t.Errorf("hint should be the user prompt, got %q", stub.calls()[0])
	}

	// 2) prompt 为空（纯空白）→ 默认 hint
	stub2 := &stubDescriber{desc: "d"}
	ingestForTest(t, dataDir, attachments, false, "   ", stub2.describe)
	if !strings.HasSuffix(stub2.calls()[0], "\x00"+defaultDescribeHint) {
		t.Errorf("empty prompt should use default hint, got %q", stub2.calls()[0])
	}

	// 3) 超长 prompt → 截断到 maxDescribeHintRunes
	long := strings.Repeat("长", maxDescribeHintRunes+100)
	stub3 := &stubDescriber{desc: "d"}
	ingestForTest(t, dataDir, attachments, false, long, stub3.describe)
	parts := strings.SplitN(stub3.calls()[0], "\x00", 2)
	if got := []rune(parts[1]); len(got) != maxDescribeHintRunes {
		t.Errorf("hint should be truncated to %d runes, got %d", maxDescribeHintRunes, len(got))
	}
}

// 识别失败降级：describe 报错 / 返回空内容 → 注入失败提示，不 panic、不注入描述。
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

// 多图：按附件顺序识别并注入；超过单轮上限的图片注入"未识别"提示。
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
	// 被识别的是前 5 张（集合断言；并发下完成顺序不确定，不能按调用顺序断言）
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
	// 注入提示按附件顺序排列（img0..img4 依次出现）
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
	// 超限的 2 张注入"未识别"提示
	if got := strings.Count(hint, "未识别（单轮图片上限"); got != 2 {
		t.Errorf("want 2 over-limit notices, got %d: %s", got, hint)
	}
}

// 并发生效：峰值并发 > 1（不是串行），且不超过 maxImageDescribeConcurrency。
// 用并发峰值计数断言，避免依赖绝对耗时的时序脆弱断言。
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
	// 文件名被安全化（路径分隔符替换为 _），文件落在 session 目录内，无法逃逸
	dir := filepath.Dir(got[0].FilePath)
	if filepath.Clean(dir) != filepath.Clean(filepath.Join(dataDir, "attachments", "sess-1")) {
		t.Fatalf("path traversal escaped session dir: %q", got[0].FilePath)
	}
	// 文件名不含路径分隔符（/ 或 \），即使含 ".." 也只是同一目录内的普通字符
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
	// 写入 maxSessionAttachments+5 个文件，最旧的先写
	for i := 0; i < maxSessionAttachments+5; i++ {
		// 用 sleep 保证 mtime 单调递增（文件系统时间精度）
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
	// 最旧的（f0..f4）应被清理，最新的保留
	if _, err := os.Stat(filepath.Join(dir, "f0")); !os.IsNotExist(err) {
		t.Errorf("oldest file f0 should be removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "f"+strconv.Itoa(maxSessionAttachments+4))); err != nil {
		t.Errorf("newest file should survive: %v", err)
	}
}

func TestSafeAttachmentName(t *testing.T) {
	// 允许字符：字母数字 + . _ - 空格；其余替换为 _；首尾点/空格剔除；空名回退 attachment。
	cases := map[string]string{
		"a.png":      "a.png",
		"../../evil": "_.._evil", // 路径分隔符被替换为 _，无法逃出目录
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
