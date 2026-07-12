package agent

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSanitizeToolInput(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		want     string
		wantFlag bool
	}{
		{
			name:     "valid object passes through unchanged",
			input:    `{"file_path":"/foo/bar.go","content":"hello"}`,
			want:     `{"file_path":"/foo/bar.go","content":"hello"}`,
			wantFlag: false,
		},
		{
			name:     "truncated string is repaired and not flagged",
			input:    `{"file_path":"/foo/bar.go","content":"hello world`,
			want:     `{"file_path":"/foo/bar.go","content":"hello world"}`,
			wantFlag: false,
		},
		{
			name:     "missing closing brace is repaired",
			input:    `{"a":1`,
			want:     `{"a":1}`,
			wantFlag: false,
		},
		{
			name:     "trailing comma is tolerated",
			input:    `{"a":1,}`,
			want:     `{"a":1}`,
			wantFlag: false,
		},
		{
			name:     "unterminated string plus missing brace",
			input:    `{"content":"abc`,
			want:     `{"content":"abc"}`,
			wantFlag: false,
		},
		{
			name:     "escaped quote inside dangling string is handled",
			input:    `{"content":"abc\`,
			want:     `{"content":"abc"}`,
			wantFlag: false,
		},
		{
			name:     "mid-key truncation cannot be salvaged",
			input:    `{"file_path`,
			want:     `{}`,
			wantFlag: true,
		},
		{
			name:     "non-object garbage falls back to empty object",
			input:    `not json at all`,
			want:     `{}`,
			wantFlag: true,
		},
		{
			name:     "array input is not an object",
			input:    `[1,2,3`,
			want:     `{}`,
			wantFlag: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, flagged := sanitizeToolInput("write", "call-1", tc.input)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantFlag, flagged)
			// Whatever we return must be valid JSON so the tool never chokes.
			require.True(t, json.Valid([]byte(got)), "returned value %q must be valid JSON", got)
		})
	}
}

func TestCapToolCallOrder(t *testing.T) {
	order := func(n int) []string {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = string(rune('A' + i))
		}
		return ids
	}

	t.Run("no cap when under limit", func(t *testing.T) {
		o := order(5)
		kept, dropped := capToolCallOrder(o, 8)
		require.Equal(t, o, kept)
		require.Nil(t, dropped)
	})
	t.Run("cap keeps prefix drops overflow", func(t *testing.T) {
		o := order(17)
		kept, dropped := capToolCallOrder(o, 8)
		require.Len(t, kept, 8)
		require.Len(t, dropped, 9)
		require.Equal(t, order(8), kept)
		require.Equal(t, order(17)[8:], dropped)
	})
	t.Run("non-positive max means no cap", func(t *testing.T) {
		o := order(17)
		kept, dropped := capToolCallOrder(o, 0)
		require.Equal(t, o, kept)
		require.Nil(t, dropped)
		kept, dropped = capToolCallOrder(o, -3)
		require.Equal(t, o, kept)
		require.Nil(t, dropped)
	})
}
