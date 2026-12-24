package fsext

import (
	"os"
	"strings"
)

func ParsePastedFiles(s string) []string {
	s = strings.TrimSpace(s)

	s = strings.ReplaceAll(s, "\x00", "")

	switch {
	case attemptStat(s):
		return strings.Split(s, "\n")
	case os.Getenv("WT_SESSION") != "":
		return windowsTerminalParsePastedFiles(s)
	default:
		return unixParsePastedFiles(s)
	}
}

func attemptStat(s string) bool {
	for path := range strings.SplitSeq(s, "\n") {
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

func windowsTerminalParsePastedFiles(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}

	var (
		paths    []string
		current  strings.Builder
		inQuotes = false
	)
	for i := range len(s) {
		ch := s[i]

		switch {
		case ch == '"':
			if inQuotes {
				if current.Len() > 0 {
					paths = append(paths, current.String())
					current.Reset()
				}
				inQuotes = false
			} else {
				inQuotes = true
			}
		case inQuotes:
			current.WriteByte(ch)
		case ch != ' ':
			return nil
		}
	}

	if current.Len() > 0 && !inQuotes {
		paths = append(paths, current.String())
	}

	if inQuotes {
		return nil
	}

	return paths
}

func unixParsePastedFiles(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}

	var (
		paths   []string
		current strings.Builder
		escaped = false
	)
	for i := range len(s) {
		ch := s[i]

		switch {
		case escaped:
			current.WriteByte(ch)
			escaped = false
		case ch == '\\':
			if i == len(s)-1 {
				current.WriteByte(ch)
			} else {
				escaped = true
			}
		case ch == ' ':
			if current.Len() > 0 {
				paths = append(paths, current.String())
				current.Reset()
			}
		default:
			current.WriteByte(ch)
		}
	}

	if escaped {
		current.WriteByte('\\')
	}

	if current.Len() > 0 {
		paths = append(paths, current.String())
	}

	return paths
}
