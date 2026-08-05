package agent

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/admAgent/admAgent/internal/message"
)

// 附件统一处理（Vision Bridge）：
//   - TUI 等客户端传来的 base64 附件（Content 非空且无 FilePath）统一落盘到
//     <data_dir>/attachments/<sessionID>/，路径随 user 消息持久化（历史轮次仍可见）；
//   - 图片附件统一走 admAgent vision <path>（vision bridge）识别，不再区分主模型
//     是否支持图片：无论 supportsImages 取值，图片一律不内联为 image_url，改为注入
//     完整识别命令引导，由模型执行 vision 子命令拿到文字描述后继续处理；
//   - 收集全部附件路径 + 按类型分类的读取引导，注入 <system_info> 到 prompt。
//
// 附件文件保留至 session 生命周期（不能 run 结束时删除，否则历史轮次路径失效）；
// session 删除时由 workspace.DeleteSession 清理；每 session 有数量/大小上限，超限清理最旧。

// 每 session 附件上限
const (
	maxSessionAttachments = 50
	maxSessionAttachBytes = 200 * 1024 * 1024 // 200MB
	attachmentSubdir      = "attachments"
)

// safeSessionComponent 把 sessionID 转成安全的目录名（防路径穿越）。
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

// safeAttachmentName 把附件文件名转成安全的文件名（防路径穿越），空名回退 "attachment"。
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

// needsPersist 判断附件是否需要由服务端落盘：FilePath 为空（纯 base64 附件）、
// 非绝对路径（TUI 剪贴板粘贴的虚拟名如 paste_N.png、相对路径），或路径在磁盘上
// 不存在（引用了已被删除的临时文件）时，只要带 Content 就统一落盘到 session 附件
// 目录，保证后续 view/vision 能读到真实文件。filepath.IsAbs 按运行平台规则判断，
// Windows 下 C:\x、C:/x、\\server\share 为绝对路径，C:x 驱动相对路径为相对路径。
func needsPersist(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return true
	}
	_, err := os.Stat(path)
	return err != nil
}

// isUsablePath 判断 FilePath 是否为可用的真实文件：绝对路径且磁盘上存在（非目录）。
func isUsablePath(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// sessionAttachmentDir 返回某 session 的附件目录（<data_dir>/attachments/<sessionID>）。
func sessionAttachmentDir(dataDir, sessionID string) string {
	return filepath.Join(dataDir, attachmentSubdir, safeSessionComponent(sessionID))
}

// ingestAttachments 统一处理本轮附件的落盘与提示注入：
//   - Content 非空的附件落盘到 session 附件目录并设置 FilePath（落盘失败按错误矩阵 #2 注入提示）；
//   - 返回 (处理后的 attachments, 注入 prompt 的 system_info 文本)；
//   - 图片附件统一注入 admAgent vision 完整命令引导（不再区分主模型是否多模态）。
func ingestAttachments(dataDir, sessionID string, attachments []message.Attachment) ([]message.Attachment, string) {
	if len(attachments) == 0 {
		return attachments, ""
	}
	sessionDir := sessionAttachmentDir(dataDir, sessionID)
	visionCmd := "admAgent vision"
	if exe, err := os.Executable(); err == nil && exe != "" {
		// server 模式下 sidecar 不在 PATH，模型直接执行 admAgent 会 command not found，
		// 必须用 os.Executable() 的完整路径拼命令；Windows 反斜杠会被 bash 当转义符吞掉
		// （表现为 not found / exit 127），统一转正斜杠并加引号，模型原样复制即可执行
		visionCmd = fmt.Sprintf("%q vision", filepath.ToSlash(exe))
	}

	var hints []string
	for i := range attachments {
		att := &attachments[i]
		name := att.FileName
		if name == "" {
			name = att.FilePath
		}
		if name == "" {
			name = "attachment"
		}

		// 1) 落盘：Content 非空且没有可用的真实文件路径时，统一落盘到 session 附件目录。
		//    触发条件（needsPersist）：FilePath 为空（纯 base64 附件）、非绝对路径
		//    （TUI 剪贴板粘贴的虚拟名如 paste_N.png、相对路径）、或磁盘上不存在
		//    （引用了已被删除的临时文件）。filepath.IsAbs 按运行平台规则判断：
		//    Windows 下 C:\x、C:/x、\\server\share 视为绝对路径，C:x 等驱动相对
		//    路径视为非绝对 → 同样落盘；ADM 桌面端先经 save_attachment_file 落盘
		//    再传绝对路径，Content 为空，不受影响。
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
			// 统一视觉链路：图片一律不内联（content 清空，只留路径），
			// 由模型按下方 vision 引导执行 admAgent vision <path> 识别。
			att.Content = nil
			if !isUsablePath(att.FilePath) {
				// 错误矩阵 #2：落盘失败/路径不可用，模型可见提示
				hints = append(hints, fmt.Sprintf(
					"⚠ 附件 '%s' 保存失败，无法分析。请告知用户重试，不要尝试用工具读取。", name))
				continue
			}
		}

		// 2) 分类引导（错误矩阵 #1 / #1b / 文本 / 图片）
		switch {
		case message.IsTextMime(att.MimeType):
			hints = append(hints, fmt.Sprintf(
				"- 附件 '%s'（%s，路径: %s）: 用 view 工具分段读取（可用 offset/limit 控制行范围），不要一次读完整个文件。",
				name, mimeOrUnknown(att.MimeType), filepath.ToSlash(att.FilePath)))
		case strings.HasPrefix(att.MimeType, "image/"):
			// 统一视觉链路：图片一律走 admAgent vision <path>（vision bridge）识别，
			// 不再区分主模型是否多模态。模型拿到完整命令后执行，用返回的文字描述继续处理。
			hints = append(hints, fmt.Sprintf(
				"- 附件 '%s'（%s，路径: %s）: 请直接原样执行本条给出的完整命令（%s %q），不要自行拼接或猜测 admAgent 路径/图片路径，识别图片后基于描述内容继续处理。",
				name, att.MimeType, filepath.ToSlash(att.FilePath), visionCmd, filepath.ToSlash(att.FilePath)))
		case att.MimeType == "":
			// 错误矩阵 #1b：MIME 未知
			hints = append(hints, fmt.Sprintf(
				"⚠ 附件 '%s' 的 MIME 类型未知，无法确定文件类型。若确认为文本或图片请用户手动指定；否则告知用户暂不支持。",
				name))
		default:
			// 错误矩阵 #1：非文本非图片
			hints = append(hints, fmt.Sprintf(
				"⚠ 附件 '%s'（%s）暂不支持：view 仅支持文本、vision 仅支持图片。请直接告知用户此附件无法分析，不要尝试用工具读取。",
				name, att.MimeType))
		}
	}

	enforceSessionAttachmentCap(sessionDir)

	block := strings.Join(hints, "\n")
	if block == "" {
		return attachments, ""
	}
	systemInfo := "<system_info>\n" + block + "\n</system_info>"
	return attachments, systemInfo
}

// mimeOrUnknown 显示 MIME，空值回退 "unknown"。
func mimeOrUnknown(mime string) string {
	if mime == "" {
		return "unknown"
	}
	return mime
}

// enforceSessionAttachmentCap 限制单 session 附件数量/总大小，超限按修改时间清理最旧文件。
// 顺序：先按数量清理，再按大小清理。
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
	// 最旧的优先删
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

// CleanupSessionAttachments 删除某 session 的附件目录（session 删除时调用，best-effort）。
// 导出供 workspace.DeleteSession 在会话删除时清理，避免附件目录随会话消亡而泄漏。
func CleanupSessionAttachments(dataDir, sessionID string) {
	dir := sessionAttachmentDir(dataDir, sessionID)
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("failed to cleanup session attachments", "dir", dir, "error", err)
	}
}
