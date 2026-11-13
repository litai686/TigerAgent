// Package main is the entry point for the tigerAgent CLI.
//
//	@title			tigerAgent API
//	@version		1.0
//	@description	tigerAgent is an AI coding assistant server. This API is served over a Unix socket (or Windows named pipe) and provides programmatic access to workspaces, sessions, agents, LSP, MCP, and more.
//	@contact.name	Charm
//	@contact.url	https://charm.sh
//	@license.name	MIT
//	@license.url	https://tigerAgent/blob/main/LICENSE
//	@BasePath		/v1
package main

import (
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"

	_ "github.com/joho/godotenv/autoload"
	"github.com/tigerAgent/tigerAgent/internal/cmd"
	"github.com/tigerAgent/tigerAgent/internal/config"
	_ "github.com/tigerAgent/tigerAgent/internal/dns"
)

func main() {
	if os.Getenv("TIGERAGENT_PROFILE") != "" {
		go func() {
			slog.Info("Serving pprof at localhost:6060")
			if httpErr := http.ListenAndServe("localhost:6060", nil); httpErr != nil {
				slog.Error("Failed to pprof listen", "error", httpErr)
			}
		}()
	}

	// On first launch, seed a local OpenAI-compatible provider so tigerAgent
	// works out of the box. No-op if a config already exists.
	if err := config.EnsureDefaultConfig(); err != nil {
		slog.Warn("Failed to create default config", "error", err)
	}

	cmd.Execute()
}
