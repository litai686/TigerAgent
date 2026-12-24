package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"golang.org/x/sync/errgroup"
)

// 附件统一处理（落盘缓存 + 按主模型能力的双路径图片识别）：
//   - 图片附件统一以 base64 传输（content 必带、file_path 可选）：本函数先
//     补齐落盘：路径不可用 → 写入 <data_dir>/attachments/<sessionID>/，回填
//     FilePath；路径可用 → 直接复用，不重复写盘。路径随 user 消息持久化
//     （历史轮次仍可见）。文本附件同样带 base64：远程服务端读不到客户端的本地路径，由本函数落盘到 session 附件目录后按路径注入引导。
//   - 主模型 supports_images=true：当轮图片 base64 内联给模型（wire-only，
//     不落库），后续轮次上下文不含 base64；
//   - 主模型 supports_images=false：服务端进程内直接调用多模态模型识别图片
//     （describe 注入点，生产为 vision.Describe），把文字描述注入
//     <system_info>，模型无需执行任何命令。hint 取当轮用户 prompt（截断
//     maxDescribeHintRunes 字，空则默认 defaultDescribeHint）；识别失败按
//     错误矩阵降级为提示，不让单图失败拖垮整轮；
//   - 收集全部附件路径 + 按类型分类的读取引导，注入 <system_info>。
//
// 附件文件保留至 session 生命周期（不能 run 结束时删除，否则历史轮次路径失效）；
// session 删除时由 workspace.DeleteSession 清理；每 session 有数量/大小上限，超限清理最旧。

// 每 session 附件上限 / 图片服务端直调识别参数
const (
	maxSessionAttachments = 50
	maxSessionAttachBytes = 200 * 1024 * 1024 // 200MB
	attachmentSubdir      = "attachments"

	// 图片直调识别：单轮数量上限 / 并发上限 / hint 截断长度 / 整体超时
	// 与桌面端 agent_http_request 的 HTTP 超时（180s）保持一致，
	// 确保识别在 HTTP 断开前返回或降级，不出现“前端报错、后台继续跑”的错位。
	maxImagesPerTurn            = 5
	maxImageDescribeConcurrency = 3
	maxDescribeHintRunes        = 200
	describeOverallTimeout      = 180 * time.Second
	defaultDescribeHint         = "描述图片内容"
)

type imageDescriber func(ctx context.Context, path, hint string) (string, error)

func safeSessionComponent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

func safeAttachmentName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == ' ':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), " .")
	if out == "" {
		return "attachment"
	}
	return out
}

func needsPersist(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return true
	}
	_, err := os.Stat(path)
	return err != nil
}

func isUsablePath(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func sessionAttachmentDir(dataDir, sessionID string) string {
	return filepath.Join(dataDir, attachmentSubdir, safeSessionComponent(sessionID))
}

func hasImageAttachments(attachments []message.Attachment) bool {
	for i := range attachments {
		if strings.HasPrefix(attachments[i].MimeType, "image/") {
			return true
		}
	}
	return false
}

type describeJob struct {
	name string
	path string
	mime string
}

func ingestAttachments(
	ctx context.Context,
	dataDir, sessionID string,
	attachments []message.Attachment,
	supportsImages bool,
	prompt string,
	describe imageDescriber,
) ([]message.Attachment, string, []fantasy.FilePart) {
	if len(attachments) == 0 {
		return attachments, "", nil
	}
	sessionDir := sessionAttachmentDir(dataDir, sessionID)

	var hints []string
	var inlineFiles []fantasy.FilePart
	var jobs []describeJob
	for i := range attachments {
		att := &attachments[i]
		name := att.FileName
		if name == "" {
			name = att.FilePath
		}
		if name == "" {
			name = "attachment"
		}

		if len(att.Content) > 0 {
			if needsPersist(att.FilePath) {
				if err := os.MkdirAll(sessionDir, 0o755); err != nil {
					slog.Warn("failed to create session attachment dir", "dir", sessionDir, "error", err)
				} else {
					p := filepath.Join(sessionDir, safeAttachmentName(att.FileName))
					if werr := os.WriteFile(p, att.Content, 0o644); werr == nil {
						att.FilePath = p
					} else {
						slog.Warn("failed to save attachment", "path", p, "error", werr)
					}
				}
			}
			if supportsImages && strings.HasPrefix(att.MimeType, "image/") && isUsablePath(att.FilePath) {
				inlineFiles = append(inlineFiles, fantasy.FilePart{
					Filename:  name,
					Data:      att.Content,
					MediaType: att.MimeType,
				})
				att.Content = nil
				continue
			}
			att.Content = nil
			if !isUsablePath(att.FilePath) {
				hints = append(hints, fmt.Sprintf(
					"⚠ 附件 '%s' 保存失败，无法分析。请告知用户重试，不要尝试用工具读取。", name))
				continue
			}
		}

		switch {
		case message.IsTextMime(att.MimeType):
			if message.IsJSONLinesMime(att.MimeType) {
				hints = append(hints, fmt.Sprintf(
					"- 附件 '%s'（%s，路径: %s）: JSON Lines（每行一个 JSON）。单行可能超过 view 的 2000 字节/行上限，按字段过滤/统计请用 bash 内置 jq（如 jq -c 'select(.level==\"ERROR\")' 文件），不要用 view 全量读。",
					name, mimeOrUnknown(att.MimeType), filepath.ToSlash(att.FilePath)))
			} else {
				hints = append(hints, fmt.Sprintf(
					"- 附件 '%s'（%s，路径: %s）: 用 view 工具分段读取（可用 offset/limit 控制行范围），不要一次读完整个文件。",
					name, mimeOrUnknown(att.MimeType), filepath.ToSlash(att.FilePath)))
			}
		case strings.HasPrefix(att.MimeType, "image/"):
			if !isUsablePath(att.FilePath) {
				hints = append(hints, fmt.Sprintf(
					"⚠ 附件 '%s' 保存失败，无法分析。请告知用户重试，不要尝试用工具读取。", name))
				continue
			}
			jobs = append(jobs, describeJob{name: name, path: att.FilePath, mime: att.MimeType})
		case att.MimeType == "":
			hints = append(hints, fmt.Sprintf(
				"⚠ 附件 '%s' 的 MIME 类型未知，无法确定文件类型。若确认为文本或图片请用户手动指定；否则告知用户暂不支持。",
				name))
		default:
			hints = append(hints, fmt.Sprintf(
				"⚠ 附件 '%s'（%s）暂不支持：view 只能读文本与图片（PNG/JPEG/GIF/WebP/BMP），该格式无法读取。请直接告知用户此附件无法分析，不要尝试用工具读取。",
				name, att.MimeType))
		}
	}

	hints = append(hints, describeImages(ctx, describe, prompt, jobs)...)

	enforceSessionAttachmentCap(sessionDir)

	block := strings.Join(hints, "\n")
	if block == "" {
		return attachments, "", inlineFiles
	}
	systemInfo := "<system_info>\n" + block + "\n</system_info>"
	return attachments, systemInfo, inlineFiles
}

func describeImages(ctx context.Context, describe imageDescriber, prompt string, jobs []describeJob) []string {
	if len(jobs) == 0 {
		return nil
	}
	out := make([]string, len(jobs))
	if describe == nil {
		for i, job := range jobs {
			out[i] = fmt.Sprintf(
				"⚠ 附件 '%s' 图片识别失败（识别服务未配置）。请直接告知用户图片识别服务暂不可用，建议重新截图上传后重试，不要尝试用工具读取该图片。",
				job.name)
		}
		return out
	}

	hint := truncateRunes(strings.TrimSpace(prompt), maxDescribeHintRunes)
	if hint == "" {
		hint = defaultDescribeHint
	}

	jobsToRun := jobs
	var overLimit []describeJob
	if len(jobs) > maxImagesPerTurn {
		jobsToRun = jobs[:maxImagesPerTurn]
		overLimit = jobs[maxImagesPerTurn:]
	}

	dctx, cancel := context.WithTimeout(ctx, describeOverallTimeout)
	defer cancel()

	g, gctx := errgroup.WithContext(dctx)
	g.SetLimit(maxImageDescribeConcurrency)
	for i, job := range jobsToRun {
		g.Go(func() error {
			desc, err := describe(gctx, job.path, hint)
			switch {
			case err != nil:
				out[i] = fmt.Sprintf(
					"⚠ 附件 '%s' 图片识别失败（%s）。请直接告知用户图片识别服务暂不可用，建议重新截图上传后重试，不要尝试用工具读取该图片。",
					job.name, err)
			case strings.TrimSpace(desc) == "":
				out[i] = fmt.Sprintf(
					"⚠ 附件 '%s' 图片识别失败（识别模型未返回内容）。请直接告知用户重新截图上传后重试，不要尝试用工具读取该图片。",
					job.name)
			default:
				out[i] = fmt.Sprintf("- 附件 '%s'（%s，路径: %s）: 图片内容描述: %s",
					job.name, job.mime, filepath.ToSlash(job.path), desc)
			}
			return nil
		})
	}
	_ = g.Wait()
	for _, job := range overLimit {
		out = append(out, fmt.Sprintf(
			"⚠ 附件 '%s' 未识别（单轮图片上限 %d 张）。请告知用户分批发送图片。",
			job.name, maxImagesPerTurn))
	}
	return out
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func mimeOrUnknown(mime string) string {
	if mime == "" {
		return "unknown"
	}
	return mime
}

func enforceSessionAttachmentCap(sessionDir string) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return
	}
	type entry struct {
		path string
		size int64
		mod  int64
	}
	var files []entry
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		files = append(files, entry{
			path: filepath.Join(sessionDir, e.Name()),
			size: info.Size(),
			mod:  info.ModTime().UnixNano(),
		})
		total += info.Size()
	}
	if len(files) <= maxSessionAttachments && total <= maxSessionAttachBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod < files[j].mod })
	remove := func() {
		if len(files) == 0 {
			return
		}
		oldest := files[0]
		files = files[1:]
		total -= oldest.size
		if err := os.Remove(oldest.path); err != nil {
			slog.Warn("failed to remove old session attachment", "path", oldest.path, "error", err)
		}
	}
	for len(files) > maxSessionAttachments {
		remove()
	}
	for total > maxSessionAttachBytes && len(files) > 0 {
		remove()
	}
}

func CleanupSessionAttachments(dataDir, sessionID string) {
	dir := sessionAttachmentDir(dataDir, sessionID)
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("failed to cleanup session attachments", "dir", dir, "error", err)
	}
}
