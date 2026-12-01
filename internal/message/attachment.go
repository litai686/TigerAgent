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

// IsTextMime reports whether a MIME type should be treated as inline text
// (content is embedded into the prompt). Besides text/* it covers common
// text-based application types such as JSON, JSON Lines and XML.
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

// IsJSONLinesMime reports whether the MIME type denotes JSON Lines / NDJSON,
// i.e. one JSON value per line. Callers use it to prefer jq over view, whose
// per-line 2000-byte cap would truncate long records.
func IsJSONLinesMime(mime string) bool {
	switch mime {
	case "application/jsonl", "application/x-ndjson", "application/ndjson":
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
