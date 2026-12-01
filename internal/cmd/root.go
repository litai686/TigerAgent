package cmd

import (
	"bytes"
	"context"
	"log/slog"
	"os"

	fang "charm.land/fang/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/exp/charmtone"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/tigerAgent/tigerAgent/internal/server"
	"github.com/tigerAgent/tigerAgent/internal/version"
)

func init() {
	rootCmd.PersistentFlags().StringP("cwd", "c", "", "Current working directory")
	rootCmd.PersistentFlags().StringP("data-dir", "D", "", "Custom tigerAgent data directory")
	rootCmd.PersistentFlags().BoolP("debug", "d", false, "Debug")
	rootCmd.PersistentFlags().StringVarP(&serverHost, "host", "H", server.DefaultHost(), "Server host to listen on (host:port or tcp://host:port)")
	rootCmd.Flags().BoolP("help", "h", false, "Help")

	rootCmd.Flags().Bool("rotate-token", false, "Rotate the web login token and print the new token")
	rootCmd.Flags().Bool("auto-exit", false, "Shut the server down when the last workspace is removed (default: keep running)")
}

var rootCmd = &cobra.Command{
	Use:   "tigerAgent",
	Short: "Embedded web server for tigerAgent",
	Long:  "Start the tigerAgent web server. It serves the embedded browser UI at /app/ and the web-only backend on the same HTTP listener.",
	Example: `
# Start the web server on the default host
tigerAgent

# Start the server on an explicit TCP host
tigerAgent --host 127.0.0.1:18471

# Rotate the web login token
tigerAgent --rotate-token

# Run with a custom data directory
tigerAgent --data-dir /path/to/custom/.tigerAgent
  `,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runServer(cmd)
	},
}

var heartbit = lipgloss.NewStyle().Foreground(charmtone.Dolly).SetString(`
    ▄▄▄▄▄▄▄▄    ▄▄▄▄▄▄▄▄
  ███████████  ███████████
████████████████████████████
████████████████████████████
██████████▀██████▀██████████
██████████ ██████ ██████████
▀▀██████▄████▄▄████▄██████▀▀
  ████████████████████████
    ████████████████████
       ▀▀██████████▀▀
           ▀▀▀▀▀▀
`)

const defaultVersionTemplate = `{{with .DisplayName}}{{printf "%s " .}}{{end}}{{printf "version %s" .Version}}
`

func Execute() {
	slog.SetDefault(slog.New(slog.DiscardHandler))

	if term.IsTerminal(os.Stdout.Fd()) {
		var b bytes.Buffer
		w := colorprofile.NewWriter(os.Stdout, os.Environ())
		w.Forward = &b
		_, _ = w.WriteString(heartbit.String())
		rootCmd.SetVersionTemplate(b.String() + "\n" + defaultVersionTemplate)
	}
	if err := fang.Execute(
		context.Background(),
		rootCmd,
		fang.WithVersion(version.Version),
		fang.WithNotifySignal(os.Interrupt),
	); err != nil {
		os.Exit(1)
	}
}
