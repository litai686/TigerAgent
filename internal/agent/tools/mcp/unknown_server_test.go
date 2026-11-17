package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

// TestUnknownServerErrNamesAvailableServers pins the message a model receives
// for a name that has no session: it has to say what does exist and how to get
// further, otherwise the model answers with the same guess again.
func TestUnknownServerErrNamesAvailableServers(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{
		"rea":     {},
		"blender": {Disabled: true},
	}})

	err := unknownServerErr(cfg, "none")
	require.ErrorContains(t, err, "mcp 'none' not found")
	require.ErrorContains(t, err, "rea")
	require.ErrorContains(t, err, "list_mcp_resources")
	require.NotContains(t, err.Error(), "blender", "disabled servers are not advertised as available")
}

func TestUnknownServerErrExplainsDisabledServer(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{
		"blender": {Disabled: true},
	}})

	err := unknownServerErr(cfg, "blender")
	require.ErrorContains(t, err, "mcp 'blender' is disabled")
	require.ErrorContains(t, err, "no MCP server is enabled")
}

func TestUnknownServerErrWhenNothingConfigured(t *testing.T) {
	t.Parallel()

	err := unknownServerErr(config.NewTestStore(&config.Config{}), "none")
	require.ErrorContains(t, err, "none (no MCP server is enabled)")
}
