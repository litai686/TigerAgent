package message

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsTextMime(t *testing.T) {
	tests := []struct {
		mime string
		want bool
	}{
		{"text/plain", true},
		{"text/csv", true},
		{"text/markdown", true},
		{"application/json", true},
		{"application/jsonl", true},
		{"application/x-ndjson", true},
		{"application/ndjson", true},
		{"application/xml", true},
		{"application/yaml", true},
		{"application/x-yaml", true},
		{"application/javascript", true},
		{"application/octet-stream", false},
		{"application/pdf", false},
		{"image/png", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.mime, func(t *testing.T) {
			require.Equal(t, tt.want, IsTextMime(tt.mime))
		})
	}
}

func TestIsJSONLinesMime(t *testing.T) {
	for _, mime := range []string{"application/jsonl", "application/x-ndjson", "application/ndjson"} {
		require.True(t, IsJSONLinesMime(mime), mime)
	}
	for _, mime := range []string{"application/json", "text/plain", ""} {
		require.False(t, IsJSONLinesMime(mime), mime)
	}
}

func TestContainsTextAttachmentJSONL(t *testing.T) {
	require.True(t, ContainsTextAttachment([]Attachment{{MimeType: "application/jsonl"}}))
	require.False(t, ContainsTextAttachment([]Attachment{{MimeType: "application/octet-stream"}}))
}
