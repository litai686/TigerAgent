package fsext

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDirTrimUnicode(t *testing.T) {
	sep := string(filepath.Separator)

	require.Equal(t,
		filepath.Join("~", "...", "p", "file"),
		DirTrim(sep+"home"+sep+"user"+sep+"project"+sep+"file", 2),
	)

	require.Equal(t,
		filepath.Join("~", "...", "项", "file"),
		DirTrim(sep+"home"+sep+"项目"+sep+"file", 2),
	)

	require.Equal(t,
		filepath.Join("~", "...", "e\u0301", "file"),
		DirTrim(sep+"home"+sep+"e\u0301cole"+sep+"file", 2),
	)
}
