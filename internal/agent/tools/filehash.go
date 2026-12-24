package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
)

func contentHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func contentHashString(s string) string {
	return contentHash([]byte(s))
}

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
