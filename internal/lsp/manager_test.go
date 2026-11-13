package lsp

import (
	"errors"
	"testing"
	"time"

	powernapconfig "github.com/charmbracelet/x/powernap/pkg/config"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/csync"
)

func TestUnavailableBackoff(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 3, 26, 0, 0, 0, 0, time.UTC)
	now := base

	manager := &Manager{
		unavailable: csync.NewMap[string, unavailableState](),
		now:         func() time.Time { return now },
	}

	require.False(t, manager.recentlyUnavailable("gopls"))

	manager.markUnavailable("gopls", ErrorTypeNotInstalled)
	require.True(t, manager.recentlyUnavailable("gopls"))
	require.Equal(t, ErrorTypeNotInstalled, manager.UnavailableReason("gopls"))

	now = now.Add(unavailableRetryDelay + time.Second)
	require.False(t, manager.recentlyUnavailable("gopls"))
	_, exists := manager.unavailable.Get("gopls")
	require.False(t, exists)

	manager.markUnavailable("gopls", ErrorTypeStartupFailed)
	manager.clearUnavailable("gopls")
	require.False(t, manager.recentlyUnavailable("gopls"))
	require.Empty(t, manager.UnavailableReason("gopls"))
}

func TestCanAutoStartFiltersBeforeLookingUpCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		lspName string
		server  *powernapconfig.ServerConfig
		want    bool
		lookups int
	}{
		{
			name:    "unhandled file type",
			lspName: "vtsls",
			server: &powernapconfig.ServerConfig{
				Command:   "typescript-language-server",
				FileTypes: []string{"typescript"},
			},
		},
		{
			name:    "generic command",
			lspName: "bashls",
			server: &powernapconfig.ServerConfig{
				Command:   "node",
				FileTypes: []string{"go"},
			},
		},
		{
			name:    "not in allowlist",
			lspName: "ctags_lsp",
			server: &powernapconfig.ServerConfig{
				Command:   "ctags-lsp",
				FileTypes: []string{"go"},
			},
		},
		{
			name:    "handled file type",
			lspName: "gopls",
			server: &powernapconfig.ServerConfig{
				Command:   "gopls",
				FileTypes: []string{"go"},
			},
			want:    true,
			lookups: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			lookups := 0
			manager := &Manager{
				unavailable: csync.NewMap[string, unavailableState](),
				now:         time.Now,
				lookPath: func(string) (string, error) {
					lookups++
					return "/usr/local/bin/gopls", nil
				},
			}

			got := manager.canAutoStart(tt.lspName, "main.go", t.TempDir(), tt.server)

			require.Equal(t, tt.want, got)
			require.Equal(t, tt.lookups, lookups)
		})
	}
}

func TestAutoStartAllowlistCoversCommonServers(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"gopls", "rust_analyzer", "vtsls", "pyright", "pylsp", "bashls", "taplo"} {
		require.True(t, autoStartAllowlist[name], "common server should auto-start: "+name)
	}
	for _, name := range []string{"ctags_lsp", "codebook", "efm"} {
		require.False(t, autoStartAllowlist[name], "niche server should require an explicit config entry: "+name)
	}
}

func TestCanAutoStartCachesMissingCommand(t *testing.T) {
	t.Parallel()

	lookups := 0
	manager := &Manager{
		unavailable: csync.NewMap[string, unavailableState](),
		now:         time.Now,
		lookPath: func(string) (string, error) {
			lookups++
			return "", errors.New("not found")
		},
	}
	server := &powernapconfig.ServerConfig{
		Command:   "gopls",
		FileTypes: []string{"go"},
	}

	require.False(t, manager.canAutoStart("gopls", "main.go", t.TempDir(), server))
	require.False(t, manager.canAutoStart("gopls", "main.go", t.TempDir(), server))
	require.Equal(t, 1, lookups)
	require.Equal(t, ErrorTypeNotInstalled, manager.UnavailableReason("gopls"))
}

func TestNewManagerDropsBlacklistedDefaults(t *testing.T) {
	t.Parallel()

	manager := NewManager(config.NewTestStore(&config.Config{}))

	_, ok := manager.manager.GetServer("gopls")
	require.True(t, ok, "non-blacklisted bundled server should remain")

	for _, name := range defaultLSPBlacklist {
		_, ok := manager.manager.GetServer(name)
		require.False(t, ok, "blacklisted bundled server should be dropped: "+name)
	}
}

func TestStartupFailureType(t *testing.T) {
	t.Parallel()

	missing := func(string) (string, error) { return "", errors.New("not found") }
	present := func(string) (string, error) { return "/usr/local/bin/gopls", nil }

	require.Equal(t, ErrorTypeNotInstalled, startupFailureType(missing, "gopls"))
	require.Equal(t, ErrorTypeStartupFailed, startupFailureType(present, "gopls"))
}
