package tools

import (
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

