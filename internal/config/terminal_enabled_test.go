package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTerminalEnabledDefault(t *testing.T) {
	t.Parallel()

	var nilCfg *Config
	require.True(t, nilCfg.TerminalEnabled(), "nil config keeps the default")
	require.True(t, (&Config{}).TerminalEnabled(), "missing options keeps the default")
	require.True(t, (&Config{Options: &Options{}}).TerminalEnabled(), "missing field keeps the default")

	disabled := false
	require.False(t, (&Config{Options: &Options{TerminalEnabled: &disabled}}).TerminalEnabled())

	enabled := true
	require.True(t, (&Config{Options: &Options{TerminalEnabled: &enabled}}).TerminalEnabled())
}
