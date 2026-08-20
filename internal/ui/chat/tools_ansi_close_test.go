package chat

import "testing"

func TestAnsiCloseSGR(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "plain text untouched",
			in:   "npm run build",
			want: "npm run build",
		},
		{
			name: "truncated highlighted text gets closing reset",
			in:   "npm \x1b[38;2;1;2;3mrun\x1b[0m ...",
			want: "npm \x1b[38;2;1;2;3mrun\x1b[0m ...\x1b[0m",
		},
		{
			name: "already reset not duplicated",
			in:   "cmd\x1b[38;2;1;2;3m--flag\x1b[0m",
			want: "cmd\x1b[38;2;1;2;3m--flag\x1b[0m",
		},
		{
			name: "bare escape gains reset",
			in:   "\x1b[1mstart",
			want: "\x1b[1mstart\x1b[0m",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ansiCloseSGR(tt.in); got != tt.want {
				t.Errorf("ansiCloseSGR(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
