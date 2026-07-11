// Package main is the entry point for the admAgent CLI.
//
//	@title			admAgent API
//	@version		1.0
//	@description	admAgent is a terminal-based AI coding assistant. This API is served over a Unix socket (or Windows named pipe) and provides programmatic access to workspaces, sessions, agents, LSP, MCP, and more.
//	@contact.name	Charm
//	@contact.url	https://charm.sh
//	@license.name	MIT
//	@license.url	https://admAgent/blob/main/LICENSE
//	@BasePath		/v1
package main

import (
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"

	"github.com/admAgent/admAgent/internal/cmd"
	"github.com/admAgent/admAgent/internal/config"
	_ "github.com/admAgent/admAgent/internal/dns"
	_ "github.com/joho/godotenv/autoload"
)

func main() {
	if os.Getenv("ADMAGENT_PROFILE") != "" {
		go func() {
			slog.Info("Serving pprof at localhost:6060")
			if httpErr := http.ListenAndServe("localhost:6060", nil); httpErr != nil {
				slog.Error("Failed to pprof listen", "error", httpErr)
			}
		}()
	}

	// On first launch, seed a local OpenAI-compatible provider so admAgent
	// works out of the box. No-op if a config already exists.
	if err := config.EnsureDefaultConfig(); err != nil {
		slog.Warn("Failed to create default config", "error", err)
	}

	cmd.Execute()
}
