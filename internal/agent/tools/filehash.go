package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
)

// contentHash returns the hex SHA-256 of b.
//
// The read guard records one of these with every read that covered a whole
// file and compares it with the file on disk before a whole-file overwrite.
// Content equality is the real evidence: bytes that are still identical to
// what the model saw cannot be destroyed by replacing them, no matter what
// the modification time says.
func contentHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// contentHashString is contentHash for content held as a string.
func contentHashString(s string) string {
	return contentHash([]byte(s))
}

// hasOverlongLine reports whether any line in b exceeds MaxLineLength, the
// per-line cap view applies. Such a file cannot be shown in full: the rendered
// line is clipped, so a read can never honestly claim full coverage, and the
// guard must offer the explicit overwrite path instead of waiting for one.
func hasOverlongLine(b []byte) bool {
	for len(b) > 0 {
		line := b
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) > MaxLineLength {
			return true
		}
	}
	return false
}
