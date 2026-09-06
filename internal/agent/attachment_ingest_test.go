package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/admAgent/admAgent/internal/message"
)

// 构造一个 base64 附件（TUI 粘贴图片场景：Content 非空、无 FilePath）。
func tuiImageAttachment(name string, content []byte) message.Attachment {
	return message.Attachment{
		FileName: name,
		MimeType: "image/png",
		Content:  content,
	}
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

	got, hint, _ := ingestAttachments(dataDir, "sess-1", attachments, false)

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
	// 3) 纯文本模型：hint 含 view 引导 + vision 引导
	if !strings.Contains(hint, "view 工具分段读取") {
		t.Errorf("hint missing text guidance: %s", hint)
	}
	if !strings.Contains(hint, "admAgent vision") && !strings.Contains(hint, " vision") {
		t.Errorf("hint missing vision guidance: %s", hint)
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

	got, hint, _ := ingestAttachments(dataDir, "sess-1", attachments, false)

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
	if !strings.Contains(hint, "vision") {
		t.Errorf("hint missing vision guidance: %s", hint)
	}
	if !strings.Contains(hint, filepath.ToSlash(got[0].FilePath)) {
		t.Errorf("hint should reference persisted real path %q: %s", got[0].FilePath, hint)
	}
}

// 回归：绝对路径但磁盘上不存在（引用了已删除的临时文件）且带 Content 时，也必须落盘，
// 而不是继续指向失效路径导致 vision/view 读不到。
func TestIngestAttachments_NonexistentAbsolutePathPersisted(t *testing.T) {
	dataDir := t.TempDir()
	deadPath := filepath.Join(t.TempDir(), "gone.png") // 绝对路径，但从未创建
	attachments := []message.Attachment{
		{FileName: "gone.png", MimeType: "image/png", FilePath: deadPath, Content: []byte("PNGDATA")},
	}

	got, _, _ := ingestAttachments(dataDir, "sess-1", attachments, false)

	wantDir := filepath.Join(dataDir, "attachments", "sess-1")
	if !strings.HasPrefix(got[0].FilePath, wantDir+string(os.PathSeparator)) {
		t.Fatalf("dead absolute path not persisted, FilePath=%q", got[0].FilePath)
	}
	if b, err := os.ReadFile(got[0].FilePath); err != nil || string(b) != "PNGDATA" {
		t.Fatalf("persisted content mismatch: %q err=%v", b, err)
	}
}

// 纯文本主模型（supportsImages=false）：图片清空 Content + 注入 vision 引导
// + 落盘缓存（vision bridge，现状）。
func TestIngestAttachments_TextModelForcesVisionBridge(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
	}
	got, hint, inlineFiles := ingestAttachments(dataDir, "sess-1", attachments, false)
	if hint == "" {
		t.Errorf("hint should contain vision guidance, got empty")
	}
	if !strings.Contains(hint, "vision") || !strings.Contains(hint, "shot.png") {
		t.Errorf("hint missing vision guidance: %s", hint)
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
}

// 多模态主模型（supportsImages=true）：base64 当轮内联（inlineFiles，wire-only
// 不落库）、不注入 vision 引导、仍落盘缓存（供后续轮次二次识别）。
func TestIngestAttachments_VisionModelInlinesContent(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
	}
	got, hint, inlineFiles := ingestAttachments(dataDir, "sess-1", attachments, true)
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
		t.Errorf("vision model should not get vision hint, got: %s", hint)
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
// inlineFiles），识别回退 vision 引导（模型需要时对本地缓存执行 vision 命令
// 二次识别，即"再次识别"入口）。
func TestIngestAttachments_VisionModelInlinesContent_OnlyThisTurn(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
	}
	got, _, inlineFiles := ingestAttachments(dataDir, "sess-1", attachments, true)
	if len(inlineFiles) != 1 {
		t.Fatalf("first ingest should inline, got %d", len(inlineFiles))
	}
	// 模拟下轮：客户端只传 file_path（Content 空）
	next := []message.Attachment{
		{FileName: "shot.png", MimeType: "image/png", FilePath: got[0].FilePath},
	}
	_, hint2, inline2 := ingestAttachments(dataDir, "sess-1", next, true)
	if len(inline2) != 0 {
		t.Errorf("second ingest should not inline (no base64), got %d", len(inline2))
	}
	if !strings.Contains(hint2, "vision") {
		t.Errorf("second ingest should fall back to vision guidance for re-recognition, got: %s", hint2)
	}
}

// 混合附件：多模态模型下图片进 inlineFiles、文本走 view 引导，均落盘。
func TestIngestAttachments_MixedAttachmentsVisionModel(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("shot.png", []byte("PNGDATA")),
		{FileName: "notes.txt", MimeType: "text/plain", Content: []byte("hello")},
	}
	got, hint, inlineFiles := ingestAttachments(dataDir, "sess-1", attachments, true)
	if len(inlineFiles) != 1 {
		t.Fatalf("want 1 inline file, got %d", len(inlineFiles))
	}
	if !strings.Contains(hint, "view 工具分段读取") || !strings.Contains(hint, "notes.txt") {
		t.Errorf("text guidance missing: %s", hint)
	}
	if strings.Contains(hint, "vision") {
		t.Errorf("vision model should not get vision guidance, got: %s", hint)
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
	got, _, inlineFiles := ingestAttachments(dataDir, "sess-1", attachments, true)
	if got[0].FilePath != existing {
		t.Errorf("existing path should be kept, got %q want %q", got[0].FilePath, existing)
	}
	if len(inlineFiles) != 1 || string(inlineFiles[0].Data) != "COMPRESSED" {
		t.Errorf("should inline the base64 content, got %+v", inlineFiles)
	}
}

// 极端：supportsImages=true 但 Content 为空（纯路径兼容场景）→ 回退 vision 引导。
func TestIngestAttachments_VisionModelEmptyContentFallsBack(t *testing.T) {
	dataDir := t.TempDir()
	existing := filepath.Join(t.TempDir(), "x.png")
	if err := os.WriteFile(existing, []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	attachments := []message.Attachment{
		{FileName: "x.png", MimeType: "image/png", FilePath: existing},
	}
	_, hint, inlineFiles := ingestAttachments(dataDir, "sess-1", attachments, true)
	if len(inlineFiles) != 0 {
		t.Errorf("no base64 → no inline, got %d", len(inlineFiles))
	}
	if !strings.Contains(hint, "vision") {
		t.Errorf("should fall back to vision guidance, got: %s", hint)
	}
}

// 极端：图片既无 Content 也无 FilePath → 不生成无效 vision 命令，
// 注入错误矩阵 #2 提示（附件保存失败）。
func TestIngestAttachments_ImageWithNoContentNoPath(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		{FileName: "ghost.png", MimeType: "image/png"},
	}
	got, hint, inlineFiles := ingestAttachments(dataDir, "sess-1", attachments, true)
	if len(inlineFiles) != 0 {
		t.Errorf("no content → no inline, got %d", len(inlineFiles))
	}
	if !strings.Contains(hint, "保存失败") {
		t.Errorf("should report save failure instead of an invalid vision command, got: %s", hint)
	}
	if strings.Contains(hint, "vision") {
		t.Errorf("must not emit a vision command with an empty path, got: %s", hint)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 attachment, got %d", len(got))
	}
}

// 回归：注入的 vision 命令必须能在 bash 类 shell 中原样执行。
// Windows 下 os.Executable() 返回反斜杠路径，若直接注入，bash 会把反斜杠
// 当转义符吞掉 → "not found" / exit 127。命令必须为正斜杠 + 引号形式。
// 注意 filepath.ToSlash 只转换本平台分隔符（Unix 上是 no-op），
// 断言按平台计算期望值，保证 Windows/macOS/Linux 都通过。
func TestIngestAttachments_VisionCommandCopyPasteSafe(t *testing.T) {
	dataDir := t.TempDir()
	rawPath := `C:\Users\admin\Pictures\测试图片.png`
	attachments := []message.Attachment{
		{FileName: "shot.png", MimeType: "image/png", FilePath: rawPath},
	}
	_, hint, _ := ingestAttachments(dataDir, "sess-1", attachments, false)

	// Windows：反斜杠必须被转成正斜杠，否则 bash 吞掉 → exit 127
	if runtime.GOOS == "windows" && strings.Contains(hint, `\`) {
		t.Errorf("hint contains backslash path (bash would eat it): %s", hint)
	}
	// 图片路径必须带引号且经 %q 转义（Unix 上 %q 会保留反斜杠并转义）
	wantQuoted := strconv.Quote(filepath.ToSlash(rawPath))
	if !strings.Contains(hint, wantQuoted) {
		t.Errorf("hint should quote the image path (%s): %s", wantQuoted, hint)
	}
	// 命令形式必须是 <引号exe> vision <引号路径>
	if !strings.Contains(hint, ` vision "`) {
		t.Errorf("hint command should be <quoted-exe> vision <quoted-path>: %s", hint)
	}
}

func TestIngestAttachments_UnsupportedAndUnknownMime(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		{FileName: "archive.zip", MimeType: "application/zip", FilePath: "C:/a.zip"},
		{FileName: "mystery.bin", MimeType: "", FilePath: "C:/m.bin"},
	}
	_, hint, _ := ingestAttachments(dataDir, "sess-1", attachments, false)
	if !strings.Contains(hint, "暂不支持") || !strings.Contains(hint, "archive.zip") {
		t.Errorf("unsupported mime hint missing: %s", hint)
	}
	if !strings.Contains(hint, "MIME 类型未知") || !strings.Contains(hint, "mystery.bin") {
		t.Errorf("unknown mime hint missing: %s", hint)
	}
}

func TestIngestAttachments_PathTraversalName(t *testing.T) {
	dataDir := t.TempDir()
	attachments := []message.Attachment{
		tuiImageAttachment("../../evil.png", []byte("X")),
	}
	got, _, _ := ingestAttachments(dataDir, "sess-1", attachments, false)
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
