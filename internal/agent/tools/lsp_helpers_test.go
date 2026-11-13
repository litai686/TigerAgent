package tools

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveLSPPath(t *testing.T) {
	root := t.TempDir()

	got, err := resolveLSPPath(root, ".")
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(root), got)

	got, err = resolveLSPPath(root, filepath.Join("internal", "agent.go"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "internal", "agent.go"), got)

	_, err = resolveLSPPath(root, filepath.Join("..", "outside.go"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "outside the working directory")
}
