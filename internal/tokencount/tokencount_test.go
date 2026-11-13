package tokencount

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestCountMatchesPreviousEstimatorForASCII(t *testing.T) {
	// The old estimator was (len+3)/4; ASCII text must not change behaviour.
	require.Equal(t, int64(0), Count(""))
	require.Equal(t, int64(1), Count("a"))
	require.Equal(t, int64(3), Count("abcdefghij"))
}

func TestCountCJKWideRuneIsOneToken(t *testing.T) {
	require.Equal(t, int64(2), Count("压缩"))
	require.Equal(t, int64(7), Count("压缩上下文机制"))
	// Mixed: "ab" is one token (2 ASCII bytes), the CJK rune is one token.
	require.Equal(t, int64(2), Count("ab中"))
}

func TestTruncateKeepsRunesIntact(t *testing.T) {
	s := strings.Repeat("中", 10)
	got := Truncate(s, 4)
	require.True(t, utf8.ValidString(got))
	require.Equal(t, 4, utf8.RuneCountInString(got))
	require.LessOrEqual(t, Count(got), int64(4))
}

func TestTruncateNoLimit(t *testing.T) {
	require.Equal(t, "压缩上下文", Truncate("压缩上下文", 0))
	require.Equal(t, "压缩上下文", Truncate("压缩上下文", -1))
}

func TestTruncateKeepTail(t *testing.T) {
	s := "abcdefghij"
	got := TruncateKeepTail(s, 2) // 2 tokens = 8 ASCII bytes
	require.Equal(t, "cdefghij", got)

	cjk := "早期内容后期内容"
	gotCJK := TruncateKeepTail(cjk, 2)
	require.True(t, utf8.ValidString(gotCJK))
	require.Equal(t, 2, utf8.RuneCountInString(gotCJK))
	require.True(t, strings.HasSuffix(cjk, gotCJK))
}

func TestTruncateASCIISemanticsUnchanged(t *testing.T) {
	s := strings.Repeat("a", 100)
	require.Len(t, Truncate(s, 5), 20)
}
