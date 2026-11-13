// Package tokencount is the single token estimator shared by the agent loop and
// the context manager. Budgets (summary caps, tail budget, anchor budget,
// recall quotas) and the pre-send guard must all count the same way, otherwise
// a request is measured as fitting while the provider still rejects it.
//
// The estimate is deliberately cheap, never a real tokenizer:
//   - ASCII bytes cost 1/4 token each (the long-standing char/4 heuristic);
//   - every non-ASCII rune costs 1 token, because CJK characters are ~1 token
//     each while costing 3 bytes in UTF-8. Counting them as bytes/4 (0.75) or
//     runes/4 (0.25) underestimates Chinese/Japanese/Korean text by 1.3–4x,
//     which is what let oversized CJK contexts slip past the guard.
package tokencount

import "unicode/utf8"

// asciiBytesPerToken is how many ASCII bytes one token is estimated to cover.
const asciiBytesPerToken = 4

// unitsPerToken is the accounting unit of a truncated character: ASCII costs 1
// unit, a non-ASCII rune costs a whole token (4 units).
const unitsPerToken = asciiBytesPerToken

// Count estimates the token size of s. It matches the previous estimator
// exactly for ASCII text and is CJK-aware for everything else.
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

// Truncate returns a rune-safe prefix of s estimated to fit within maxTokens.
// A non-positive budget means "no limit". The text is never split mid-rune.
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

// TruncateKeepTail is Truncate's suffix-keeping counterpart, used where the
// newest content matters most (carried-forward summaries, the tail of a tool
// dump).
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
