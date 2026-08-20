package common

import (
	"bytes"
	"image/color"

	"github.com/admAgent/admAgent/internal/ui/styles"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	chromastyles "github.com/alecthomas/chroma/v2/styles"
)

// SyntaxHighlight applies syntax highlighting to the given source code based
// on the file name and background color. It returns the highlighted code as a
// string.
func SyntaxHighlight(st *styles.Styles, source, fileName string, bg color.Color) (string, error) {
	// Determine the language lexer to use
	l := lexers.Match(fileName)
	if l == nil {
		l = lexers.Analyse(source)
	}
	if l == nil {
		l = lexers.Fallback
	}
	l = chroma.Coalesce(l)
	return syntaxHighlight(st, source, l, bg)
}

// SyntaxHighlightLexerName applies syntax highlighting using the lexer
// registered under the given language name. It falls back to the fallback
// lexer when the name is unknown, so callers can safely request languages
// like "bash" without checking for availability.
func SyntaxHighlightLexerName(st *styles.Styles, source, lexerName string, bg color.Color) (string, error) {
	l := lexers.Get(lexerName)
	if l == nil {
		l = lexers.Fallback
	}
	l = chroma.Coalesce(l)
	return syntaxHighlight(st, source, l, bg)
}

// syntaxHighlight formats the given source using the provided lexer and the
// Chroma style for the theme and background.
func syntaxHighlight(st *styles.Styles, source string, l chroma.Lexer, bg color.Color) (string, error) {
	// Get the formatter
	f := formatters.Get("terminal16m")
	if f == nil {
		f = formatters.Fallback
	}

	style := chroma.MustNewStyle("admAgent", st.ChromaTheme())

	// Modify the style to use the provided background
	if bg != nil {
		s, err := style.Builder().Transform(
			func(t chroma.StyleEntry) chroma.StyleEntry {
				r, g, b, _ := bg.RGBA()
				t.Background = chroma.NewColour(uint8(r>>8), uint8(g>>8), uint8(b>>8))
				return t
			},
		).Build()
		if err != nil {
			style = chromastyles.Fallback
		} else {
			style = s
		}
	}

	// Tokenize and format
	it, err := l.Tokenise(nil, source)
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	err = f.Format(&buf, style, it)
	return buf.String(), err
}
