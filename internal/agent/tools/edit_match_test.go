package tools

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMatchOldStringExact(t *testing.T) {
	t.Parallel()

	content := "package main\n\nfunc main() {\n\tx := 1\n}\n"
	matched, _, status := matchOldString(content, "func main() {\n\tx := 1\n}", "func main() {\n\tx := 2\n}", false)
	require.Equal(t, matchOK, status)
	require.Equal(t, "func main() {\n\tx := 1\n}", matched)
}

func TestMatchOldStringExactNotFound(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\n"
	_, _, status := matchOldString(content, "zzz", "yyy", false)
	require.Equal(t, matchNotFound, status)
}

func TestMatchOldStringExactAmbiguous(t *testing.T) {
	t.Parallel()

	content := "x = 1\ny = 2\nx = 1\ny = 2\n"
	_, _, status := matchOldString(content, "x = 1\ny = 2\n", "x = 1\ny = 9\n", false)
	require.Equal(t, matchAmbiguous, status)
}

func TestMatchOldStringWhitespaceTolerant(t *testing.T) {
	t.Parallel()

	content := "package main\n\nfunc main() {\n\tx := 1\n}\n"
	// Model used 4-space indent instead of the file's tab.
	oldString := "func main() {\n    x := 1\n}"
	matched, _, status := matchOldString(content, oldString, "func main() {\n    x := 2\n}", false)
	require.Equal(t, matchOK, status)
	// Returns the verbatim file block (with the original tab), not the model's drifted string.
	require.Equal(t, "func main() {\n\tx := 1\n}", matched)
}

func TestMatchOldStringWhitespaceTolerantAmbiguous(t *testing.T) {
	t.Parallel()

	content := "  a\n  b\n  a\n  b"
	// No indent in old_string; whitespace-normalized block appears twice.
	_, _, status := matchOldString(content, "a\nb\n", "a\nB\n", false)
	require.Equal(t, matchAmbiguous, status)
}

func TestMatchOldStringFuzzy(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\ndelta\n"
	// Single character typo: "betta" instead of "beta".
	oldString := "alpha\nbetta\ngamma\ndelta\n"
	matched, _, status := matchOldString(content, oldString, "ALPHA\nbeta\ngamma\ndelta\n", false)
	require.Equal(t, matchOK, status)
	require.Equal(t, "alpha\nbeta\ngamma\ndelta\n", matched)
}

func TestMatchOldStringFuzzyTooDifferent(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\ndelta\n"
	// Half the block is wrong; should not fuzzy-match.
	_, _, status := matchOldString(content, "alpha\nXXXX\nYYYY\ndelta\n", "nope", false)
	require.Equal(t, matchNotFound, status)
}

func TestApplyEditToContentWhitespaceTolerant(t *testing.T) {
	t.Parallel()

	content := "func main() {\n\tx := 1\n}\n"
	newContent, err := applyEditToContent(content, MultiEditOperation{
		OldString: "func main() {\n    x := 1\n}",
		NewString: "func main() {\n    x := 2\n}",
	})
	require.NoError(t, err)
	require.Equal(t, "func main() {\n    x := 2\n}\n", newContent)
}

func TestApplyEditToContentFuzzy(t *testing.T) {
	t.Parallel()

	content := "alpha\nbeta\ngamma\ndelta\n"
	newContent, err := applyEditToContent(content, MultiEditOperation{
		OldString: "alpha\nbetta\ngamma\ndelta\n",
		NewString: "ALPHA\nbeta\ngamma\ndelta\n",
	})
	require.NoError(t, err)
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
