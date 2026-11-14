package lsp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFixTargetsCoverEveryFixableServer(t *testing.T) {
	t.Parallel()

	targets := FixTargets()
	require.NotEmpty(t, targets)

	byName := make(map[string]FixTarget, len(targets))
	for i, target := range targets {
		require.NotEmpty(t, target.Name)
		if i > 0 {
			require.Less(t, targets[i-1].Name, target.Name, "targets must be sorted by name")
		}
		_, dup := byName[target.Name]
		require.False(t, dup, "duplicate target %q", target.Name)
		byName[target.Name] = target
	}

	for name := range fixTable {
		target, ok := byName[name]
		require.True(t, ok, "installable server %q missing from FixTargets", name)
		require.NotEmpty(t, target.Command, "installable server %q must carry a command", name)
		require.NotEmpty(t, target.Requires, "installable server %q must list its requirement", name)
		require.NotEmpty(t, fixBins[name], "installable server %q needs a post-install binary check", name)
	}

	for _, guide := range fixGuides {
		target := byName[guide.Name]
		require.Empty(t, target.Command, "manual-install server %q must not advertise a command", guide.Name)
		require.NotEmpty(t, target.Hint, "manual-install server %q needs a hint", guide.Name)
	}
}

func TestFixRejectsUnknownServer(t *testing.T) {
	t.Parallel()

	_, err := Fix(context.Background(), "definitely_not_an_lsp", "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "不支持自动安装")
}

func TestIsFixable(t *testing.T) {
	t.Parallel()

	require.True(t, IsFixable("gopls"))
	require.False(t, IsFixable("clangd"), "clangd has no automatic install path")
	require.False(t, IsFixable("nope"))
}

func TestTruncateTailKeepsRuneBoundary(t *testing.T) {
	t.Parallel()

	require.Equal(t, "abc", truncateTail("  abc  ", 10))
	require.Equal(t, "重试", truncateTail("安装失败请重试", 6))
	require.Equal(t, "abc", truncateTail("xxxabc", 3))
}
