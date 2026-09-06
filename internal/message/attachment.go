package message

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// VisionCommand 返回可直接执行的图片识别命令："admAgent vision <path>" 或
// "<exe>" vision "<path>"。server 模式下 sidecar 不在 PATH，必须用
// os.Executable() 的完整路径拼命令；Windows 反斜杠会被 bash 当转义符吞掉
// （表现为 not found / exit 127），统一转正斜杠并加引号，模型原样复制即可执行。
// 供附件引导（agent 包 ingestAttachments）与历史图片回放提示共用。
func VisionCommand(path string) string {
	exe := "admAgent"
	if e, err := os.Executable(); err == nil && e != "" {
		exe = filepath.ToSlash(e)
	}
	return fmt.Sprintf("%q vision %q", exe, filepath.ToSlash(path))
}

type Attachment struct {
	FilePath string
	FileName string
	MimeType string
	Content  []byte
}

func (a Attachment) IsText() bool     { return IsTextMime(a.MimeType) }
func (a Attachment) IsImage() bool    { return strings.HasPrefix(a.MimeType, "image/") }
func (a Attachment) IsMarkdown() bool { return a.MimeType == "text/markdown" }

// IsTextMime reports whether a MIME type should be treated as inline text
// (content is embedded into the prompt). Besides text/* it covers common
// text-based application types such as JSON and XML.
func IsTextMime(mime string) bool {
	if strings.HasPrefix(mime, "text/") {
		return true
	}
	switch mime {
	case "application/json",
		"application/xml",
		"application/yaml",
		"application/x-yaml",
		"application/javascript":
		return true
	}
	return false
}

// ContainsTextAttachment returns true if any of the attachments is a text attachment.
func ContainsTextAttachment(attachments []Attachment) bool {
	return slices.ContainsFunc(attachments, func(a Attachment) bool {
		return a.IsText()
	})
}
