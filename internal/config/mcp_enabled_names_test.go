package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnabledMCPNamesSkipsDisabledAndSorts(t *testing.T) {
	t.Parallel()

	cfg := &Config{MCP: MCPs{
		"rea":     {},
		"blender": {Disabled: true},
		"alpha":   {},
	}}

	require.Equal(t, []string{"alpha", "rea"}, cfg.EnabledMCPNames())
}

func TestEnabledMCPNamesEmptyWhenNothingUsable(t *testing.T) {
	t.Parallel()

	allDisabled := &Config{MCP: MCPs{
		"blender": {Disabled: true},
		"rea":     {Disabled: true},
	}}
	require.Empty(t, allDisabled.EnabledMCPNames(), "a config of only disabled servers must not advertise MCP tools")

	require.Empty(t, (&Config{}).EnabledMCPNames())
}
