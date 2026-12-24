package message

import (
	"slices"
	"strings"
)

type Attachment struct {
	FilePath string
	FileName string
	MimeType string
	Content  []byte
}

func (a Attachment) IsText() bool     { return IsTextMime(a.MimeType) }
func (a Attachment) IsImage() bool    { return strings.HasPrefix(a.MimeType, "image/") }
func (a Attachment) IsMarkdown() bool { return a.MimeType == "text/markdown" }

func IsTextMime(mime string) bool {
	if strings.HasPrefix(mime, "text/") {
		return true
	}
	switch mime {
	case "application/json",
		"application/jsonl",
		"application/x-ndjson",
		"application/ndjson",
		"application/xml",
		"application/yaml",
		"application/x-yaml",
		"application/javascript":
		return true
	}
	return false
}

func IsJSONLinesMime(mime string) bool {
	switch mime {
	case "application/jsonl", "application/x-ndjson", "application/ndjson":
		return true
	}
	return false
}

func ContainsTextAttachment(attachments []Attachment) bool {
	return slices.ContainsFunc(attachments, func(a Attachment) bool {
		return a.IsText()
	})
}
