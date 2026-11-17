package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMatchOldStringExact(t *testing.T) {
	t.Parallel()

	content := "package main\n\nfunc main() {\n\tx := 1\n}\n"
	matched, _, tolerant, status := matchOldString(content, "func main() {\n\tx := 1\n}", "func main() {\n\tx := 2\n}", false)
	require.Equal(t, matchOK, status)
	require.False(t, tolerant, "exact matches are not tolerant")
	require.Equal(t, "func main() {\n\tx := 1\n}", matched)
}

func TestMatchOldStringExactNotFound(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\n"
	_, _, _, status := matchOldString(content, "zzz", "yyy", false)
	require.Equal(t, matchNotFound, status)
}

func TestMatchOldStringExactAmbiguous(t *testing.T) {
	t.Parallel()

	content := "x = 1\ny = 2\nx = 1\ny = 2\n"
	_, _, _, status := matchOldString(content, "x = 1\ny = 2\n", "x = 1\ny = 9\n", false)
	require.Equal(t, matchAmbiguous, status)
}

func TestMatchOldStringWhitespaceTolerant(t *testing.T) {
	t.Parallel()

	content := "package main\n\nfunc main() {\n\tx := 1\n}\n"
	// Model used 4-space indent instead of the file's tab.
	oldString := "func main() {\n    x := 1\n}"
	matched, _, tolerant, status := matchOldString(content, oldString, "func main() {\n    x := 2\n}", false)
	require.Equal(t, matchOK, status)
	require.True(t, tolerant, "whitespace drift must be reported as tolerant")
	// Returns the verbatim file block (with the original tab), not the model's drifted string.
	require.Equal(t, "func main() {\n\tx := 1\n}", matched)
}

func TestMatchOldStringWhitespaceTolerantAmbiguous(t *testing.T) {
	t.Parallel()

	content := "  a\n  b\n  a\n  b"
	// No indent in old_string; whitespace-normalized block appears twice.
	_, _, _, status := matchOldString(content, "a\nb\n", "a\nB\n", false)
	require.Equal(t, matchAmbiguous, status)
}

func TestMatchOldStringFuzzy(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\ndelta\n"
	// Single character typo: "betta" instead of "beta".
	oldString := "alpha\nbetta\ngamma\ndelta\n"
	matched, _, tolerant, status := matchOldString(content, oldString, "ALPHA\nbeta\ngamma\ndelta\n", false)
	require.Equal(t, matchOK, status)
	require.True(t, tolerant, "fuzzy matches must be reported as tolerant")
	require.Equal(t, "alpha\nbeta\ngamma\ndelta\n", matched)
}

func TestMatchOldStringFuzzyTooDifferent(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\ndelta\n"
	// Half the block is wrong; should not fuzzy-match.
	_, _, _, status := matchOldString(content, "alpha\nXXXX\nYYYY\ndelta\n", "nope", false)
	require.Equal(t, matchNotFound, status)
}

func TestApplyEditToContentWhitespaceTolerant(t *testing.T) {
	t.Parallel()

	content := "func main() {\n\tx := 1\n}\n"
	newContent, tolerant, err := applyEditToContent(content, MultiEditOperation{
		OldString: "func main() {\n    x := 1\n}",
		NewString: "func main() {\n    x := 2\n}",
	})
	require.NoError(t, err)
	require.True(t, tolerant, "whitespace drift must be reported as tolerant")
	require.Equal(t, "func main() {\n    x := 2\n}\n", newContent)
}

func TestApplyEditToContentFuzzy(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\ndelta\n"
	newContent, tolerant, err := applyEditToContent(content, MultiEditOperation{
		OldString: "alpha\nbetta\ngamma\ndelta\n",
		NewString: "ALPHA\nbeta\ngamma\ndelta\n",
	})
	require.NoError(t, err)
	require.True(t, tolerant, "fuzzy matches must be reported as tolerant")
	require.Equal(t, "ALPHA\nbeta\ngamma\ndelta\n", newContent)
}

func TestLevenshteinBasic(t *testing.T) {
	t.Parallel()

	require.Equal(t, 0, levenshtein("abc", "abc"))
	require.Equal(t, 1, levenshtein("abc", "abd"))
	require.Equal(t, 1, levenshtein("abc", "ab"))
	require.Equal(t, 3, levenshtein("", "abc"))
	require.Equal(t, 1, levenshtein("beta", "betta"))
}

func TestBuildOldStringAmbiguousErrorReportsLines(t *testing.T) {
	t.Parallel()

	// "  return null" appears on lines 2 and 6.
	content := "func a() {\n  return null\n}\n\nfunc b() {\n  return null\n}\n"
	resp := buildOldStringAmbiguousError(content, "  return null")
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "lines 2, 6")
	require.Contains(t, resp.Content, "replace_all")
}

func TestBuildOldStringAmbiguousErrorFallsBackWhenNoLines(t *testing.T) {
	t.Parallel()

	// old_string that never matches exactly and has no anchor line falls
	// back to the static guidance message.
	content := "alpha\nbeta\n"
	resp := buildOldStringAmbiguousError(content, "zzz-not-present")
	require.True(t, resp.IsError)
	require.Equal(t, oldStringMultipleMatchesErr.Content, resp.Content)
}

func TestWithTolerantNote(t *testing.T) {
	t.Parallel()

	require.Equal(t, "Content replaced in file: x", withTolerantNote("Content replaced in file: x", false))

	got := withTolerantNote("Content replaced in file: x", true)
	require.Contains(t, got, "Content replaced in file: x")
	require.Contains(t, got, tolerantMatchNote)
}

func TestMatchLineNumbers(t *testing.T) {
	t.Parallel()

	content := "a\nx\nb\nx\nc\n"
	require.Equal(t, []int{2, 4}, matchLineNumbers(content, "x"))
	require.Nil(t, matchLineNumbers(content, ""))
	require.Equal(t, []int{1}, matchLineNumbers(content, "a"))
}

func TestFormatLineListCaps(t *testing.T) {
	t.Parallel()

	require.Equal(t, "1, 2, 3", formatLineList([]int{1, 2, 3}))
	many := make([]int, 0, 15)
	for i := 1; i <= 15; i++ {
		many = append(many, i)
	}
	got := formatLineList(many)
	require.Contains(t, got, "…")
	require.Contains(t, got, "10")
	require.NotContains(t, got, "11")
}

func TestSanitizeEditStrings(t *testing.T) {
	t.Parallel()

	oldS, newS := sanitizeEditStrings("block\n\n", "replacement\n\n")
	require.Equal(t, "block\n\n", oldS, "trailing newlines are kept for the matcher")
	require.Equal(t, "replacement\n\n", newS)

	oldS, newS = sanitizeEditStrings("a\r\nb\r\n", "x\r\n")
	require.Equal(t, "a\nb\n", oldS, "CRLF is normalized")
	require.Equal(t, "x\n", newS)

	oldS, _ = sanitizeEditStrings("", "")
	require.Equal(t, "", oldS, "empty old_string stays empty (file creation path)")
}

func TestOldStringVariantsOrderAndDedup(t *testing.T) {
	t.Parallel()

	variants := oldStringVariants("block\n\n")
	require.Equal(t, "block\n\n", variants[0].text, "verbatim form is tried first")
	require.False(t, variants[0].strippedView)
	require.Equal(t, "block", variants[1].text, "trailing-newline-free form comes next")
	require.Len(t, variants, 2)

	// A plain old_string (no trailing newline, no view artifacts) has one form.
	require.Len(t, oldStringVariants("plain"), 1)
}

func TestExtendTrailingNewlines(t *testing.T) {
	t.Parallel()

	content := "tasks done\n25. next\n"
	require.Equal(t, "tasks done\n", extendTrailingNewlines(content, "tasks done", 2),
		"extends by the newlines the file actually has")
	require.Equal(t, "tasks done", extendTrailingNewlines(content, "tasks done", 0))

	noNewline := "tasks done25. next\n"
	require.Equal(t, "tasks done", extendTrailingNewlines(noNewline, "tasks done", 1))
}

// Regression for a real failure: old_string was a fragment in the middle of a
// 482-character line and ended with a blank line ("…tasks\n\n"). Every match
// strategy failed and the tool reported "old_string not found".
func TestMatchOldStringMidLineFragmentWithTrailingNewline(t *testing.T) {
	t.Parallel()

	longLine := "24. **glibc constraint** keep `ALLOW_NEWER_GLIBC=1` allowed）。" +
		"config files (`crawler/config/*.json5`) are **not packed**, the deploy host " +
		"must sync config, otherwise only the old tasks are scheduled"
	content := "## header\n\n" + longLine + "\n25. **all `*.sh` must be LF**\n"

	oldS, newS := sanitizeEditStrings(
		"`ALLOW_NEWER_GLIBC=1` allowed）。config files (`crawler/config/*.json5`) are **not packed**, "+
			"the deploy host must sync config, otherwise only the old tasks are scheduled\n\n",
		"`ALLOW_NEWER_GLIBC=1` allowed）。config files (`crawler/config/*.json5`) are **not packed**, "+
			"the deploy host must sync config, otherwise only the old tasks are scheduled\n\n25. **all `*.sh` must be LF**\n",
	)

	matched, matchNew, _, status := matchOldString(content, oldS, newS, false)
	require.Equal(t, matchOK, status)
	require.Contains(t, matched, "otherwise only the old tasks are scheduled")
	require.NotContains(t, matched, "24. **glibc", "a mid-line fragment must not swallow the line prefix")

	applied := content[:strings.Index(content, matched)] + matchNew +
		content[strings.Index(content, matched)+len(matched):]
	require.Contains(t, applied, "24. **glibc constraint**")
	require.Contains(t, applied, "25. **all `*.sh` must be LF**")
}

func TestMatchOldStringNormalizedSubstringInternalWhitespace(t *testing.T) {
	t.Parallel()

	content := "deploy host must sync  config, otherwise only old tasks run\n"
	// Model collapsed the double space and added a trailing newline.
	oldS, _ := sanitizeEditStrings("must sync config, otherwise only old tasks run\n", "")
	matched, _, tolerant, status := matchOldString(content, oldS, "MUST SYNC CONFIG", false)
	require.Equal(t, matchOK, status)
	require.True(t, tolerant, "whitespace drift must be reported as tolerant")
	require.Equal(t, "must sync  config, otherwise only old tasks run\n", matched,
		"matched span keeps the file's own double space and its trailing newline")
}

func TestLocateNormalizedSubstringAmbiguous(t *testing.T) {
	t.Parallel()

	content := "call  foo(1)\ncall foo(1)\n"
	_, ambiguous, ok := locateNormalizedSubstring(content, "call foo(1)")
	require.True(t, ok)
	require.True(t, ambiguous, "two whitespace-equivalent occurrences must be ambiguous")
}

func TestLocateNgramFallbackUnique(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\nomega\n"
	matched, ambiguous, ok := locateNgramFallback(content, "alpha\nbeta\ngamma")
	require.True(t, ok)
	require.False(t, ambiguous)
	require.Equal(t, "alpha\nbeta\ngamma", matched)
}

// A near-tie between windows is ambiguity, not absence: when old_string is a
// fragment of one very long line, every window containing that line scores the
// same. Reporting "not found" made the model retry the same old_string.
func TestLocateNgramFallbackReportsAmbiguous(t *testing.T) {
	t.Parallel()

	longLine := "prefix keep `ALLOW_NEWER_GLIBC=1` allowed）。config not packed, sync config otherwise old tasks"
	content := "head\n" + longLine + "\ntail\nmore\n"

	matched, ambiguous, ok := locateNgramFallback(content, "keep `ALLOW_NEWER_GLIBC=1` allowed）。config not packed, sync config otherwise old tasks\n\n")
	require.True(t, ok)
	require.True(t, ambiguous)
	require.Empty(t, matched)
}

func TestBuildOldStringNotFoundErrorShowsNearestWindow(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&b, "line %d filler text\n", i)
	}
	b.WriteString("target line: keep `ALLOW_NEWER_GLIBC=1` allowed, sync config otherwise old tasks\n")
	content := b.String()

	resp := buildOldStringNotFoundError(content, "keep `ALLOW_NEWER_GLIBC=1` allowed, sync config otherwise old tasks\n\n")
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "<actual_file_content>")
	require.Contains(t, resp.Content, "closest match appears near line 301")
	require.Contains(t, resp.Content, "keep `ALLOW_NEWER_GLIBC=1` allowed")
	require.NotContains(t, resp.Content, "line 1 filler text", "must not dump the head of the file")
}

func TestCandidateLines(t *testing.T) {
	t.Parallel()

	content := "aaa\nunique token here\nbbb\nunique token here\n"
	require.Equal(t, []int{2, 4}, candidateLines(content, "unique token here", 5))
	require.Equal(t, []int{2}, candidateLines(content, "unique token here", 1))
	require.Nil(t, candidateLines(content, "zz", 5))
}

func TestContentWindowAround(t *testing.T) {
	t.Parallel()

	content := "one\ntwo\nthree\nfour\nfive"
	window, ok := contentWindowAround(content, 3, 1)
	require.True(t, ok)
	require.Equal(t, "     2|two\n     3|three\n     4|four", window)

	_, ok = contentWindowAround(content, 99, 1)
	require.False(t, ok)
}

