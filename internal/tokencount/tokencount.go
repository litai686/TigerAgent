package tokencount

import "unicode/utf8"

const asciiBytesPerToken = 4

const unitsPerToken = asciiBytesPerToken

func Count(s string) int64 {
	if s == "" {
		return 0
	}
	if isASCII(s) {
		return int64((len(s) + asciiBytesPerToken - 1) / asciiBytesPerToken)
	}
	var ascii, wide int64
	for _, r := range s {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			wide++
		}
	}
	return (ascii+asciiBytesPerToken-1)/asciiBytesPerToken + wide
}

type Counter struct {
	asciiBytes int64
	wideRunes  int64
}

func (c *Counter) AddRune(r rune) {
	if r < utf8.RuneSelf {
		c.asciiBytes++
	} else {
		c.wideRunes++
	}
}

func (c *Counter) Reset() {
	c.asciiBytes, c.wideRunes = 0, 0
}

func (c *Counter) Tokens() int64 {
	return (c.asciiBytes+asciiBytesPerToken-1)/asciiBytesPerToken + c.wideRunes
}

func Truncate(s string, maxTokens int64) string {
	if maxTokens <= 0 {
		return s
	}
	budget := maxTokens * unitsPerToken
	var used int64
	for i, r := range s {
		u := int64(1)
		if r >= utf8.RuneSelf {
			u = unitsPerToken
		}
		if used+u > budget {
			return s[:i]
		}
		used += u
	}
	return s
}

func TruncateKeepTail(s string, maxTokens int64) string {
	if maxTokens <= 0 {
		return s
	}
	budget := maxTokens * unitsPerToken
	var used int64
	for i := len(s); i > 0; {
		r, size := utf8.DecodeLastRuneInString(s[:i])
		u := int64(1)
		if r >= utf8.RuneSelf {
			u = unitsPerToken
		}
		if used+u > budget {
			return s[i:]
		}
		used += u
		i -= size
	}
	return s
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
