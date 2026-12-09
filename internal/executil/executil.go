// Package executil starts helper processes with console windows hidden on
// Windows. The agent server runs as a GUI-owned sidecar; without this flag
// every child process (git, rg, bash, LSP/MCP servers) would briefly open a
// console window while the user is chatting.
package executil

import (
	"context"
	"os/exec"
)

// Command is exec.Command with a hidden console window on Windows.
func Command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	HideWindow(cmd)
	return cmd
}

// CommandContext is exec.CommandContext with a hidden console window on Windows.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	HideWindow(cmd)
	return cmd
}
