package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToolGrepGetMaxResults(t *testing.T) {
	t.Parallel()

	require.Equal(t, defaultToolMaxResults, ToolGrep{}.GetMaxResults())

	custom := 50
	require.Equal(t, 50, ToolGrep{MaxResults: &custom}.GetMaxResults())

	zero := 0
	require.Equal(t, defaultToolMaxResults, ToolGrep{MaxResults: &zero}.GetMaxResults())

	negative := -1
	require.Equal(t, defaultToolMaxResults, ToolGrep{MaxResults: &negative}.GetMaxResults())
}

func TestToolGlobGetMaxResults(t *testing.T) {
	t.Parallel()

	require.Equal(t, defaultToolMaxResults, ToolGlob{}.GetMaxResults())

	custom := 200
	require.Equal(t, 200, ToolGlob{MaxResults: &custom}.GetMaxResults())

	zero := 0
	require.Equal(t, defaultToolMaxResults, ToolGlob{MaxResults: &zero}.GetMaxResults())
}
