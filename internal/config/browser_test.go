package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBrowserToolsDisabledByDefault(t *testing.T) {
	cfg := &Config{Options: &Options{DisabledTools: []string{}}}
	cfg.SetupAgents()
	require.NotContains(t, cfg.Agents[AgentCoder].AllowedTools, BrowserToolName)
}

func TestBrowserToolsEnabledAddsTool(t *testing.T) {
	cfg := &Config{
		Options: &Options{DisabledTools: []string{}},
		Browser: &BrowserConfig{Enabled: true},
	}
	cfg.SetupAgents()
	require.Contains(t, cfg.Agents[AgentCoder].AllowedTools, BrowserToolName)
	require.NotContains(t, cfg.Agents[AgentTask].AllowedTools, BrowserToolName)
}

func TestBrowserToolsDisabledToolsWins(t *testing.T) {
	cfg := &Config{
		Options: &Options{DisabledTools: []string{BrowserToolName}},
		Browser: &BrowserConfig{Enabled: true},
	}
	cfg.SetupAgents()
	require.NotContains(t, cfg.Agents[AgentCoder].AllowedTools, BrowserToolName)
}

func TestBrowserApplyDefaults(t *testing.T) {
	cfg := &BrowserConfig{}
	cfg.applyDefaults()

	require.Equal(t, 300, cfg.IdleTimeoutSec)
	require.Equal(t, 3, cfg.MaxSessions)
	require.Equal(t, 200, cfg.MaxConsoleEntries)
	require.Equal(t, 200, cfg.MaxNetworkEntries)
	require.Equal(t, "ask", cfg.ManagedDownload)
	require.Equal(t, "ask", cfg.ManagedDeps)
	require.Equal(t, []string{"localhost", "127.0.0.1", "::1"}, cfg.AllowedHosts)

	cfg.MaxSessions = 99
	cfg.applyDefaults()
	require.Equal(t, 10, cfg.MaxSessions)
}
