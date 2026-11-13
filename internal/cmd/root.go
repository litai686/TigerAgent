package cmd

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	fang "charm.land/fang/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/exp/charmtone"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/tigerAgent/tigerAgent/internal/app"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/db"
	"github.com/tigerAgent/tigerAgent/internal/event"
	tigerlog "github.com/tigerAgent/tigerAgent/internal/log"
	"github.com/tigerAgent/tigerAgent/internal/projects"
	"github.com/tigerAgent/tigerAgent/internal/server"
	"github.com/tigerAgent/tigerAgent/internal/skills"
	"github.com/tigerAgent/tigerAgent/internal/version"
	"github.com/tigerAgent/tigerAgent/internal/workspace"
)

func init() {
	rootCmd.PersistentFlags().StringP("cwd", "c", "", "Current working directory")
	rootCmd.PersistentFlags().StringP("data-dir", "D", "", "Custom tigerAgent data directory")
	rootCmd.PersistentFlags().BoolP("debug", "d", false, "Debug")
	rootCmd.PersistentFlags().StringVarP(&serverHost, "host", "H", server.DefaultHost(), "Server host to listen on (TCP, Unix socket, or named pipe)")
	rootCmd.Flags().BoolP("help", "h", false, "Help")

	// Transport security for tcp:// listeners. unix/npipe stay plaintext and
	// rely on OS permissions.
	rootCmd.Flags().String("tls", "", "TLS mode for the listener: auto|on|off (auto = on for tcp, off for unix/npipe)")
	rootCmd.Flags().String("tls-cert", "", "Server certificate file (PEM or DER); requires --tls-key")
	rootCmd.Flags().String("tls-key", "", "Server private key file (PKCS#8 PEM or DER); requires --tls-cert")
	rootCmd.Flags().String("tls-client-auth", "", "Client authentication: mtls|none (default mtls for tcp)")
	rootCmd.Flags().Int("tls-cert-days", 0, "Self-signed certificate lifetime in days (default 3650)")
	rootCmd.Flags().Bool("allow-plaintext-tcp", false, "Allow a plaintext tcp listener without TLS (dangerous)")
	rootCmd.Flags().Bool("tls-regenerate", false, "Regenerate the server key pair (changes the fingerprint)")
	rootCmd.Flags().Bool("tls-regenerate-cert", false, "Re-sign the server certificate with the same key (fingerprint unchanged)")
	rootCmd.Flags().Bool("print-fingerprint", false, "Print the server fingerprint and exit")
	rootCmd.Flags().StringSlice("pinned-clients", nil, "Pre-approve client fingerprints (comma separated)")
	rootCmd.Flags().String("pair-window", "", "Open a pairing window at startup, e.g. 5m")
	rootCmd.Flags().Bool("pair-auto-approve", false, "Auto-approve devices during the startup pairing window")

	rootCmd.AddCommand(
		dirsCmd,
		projectsCmd,
		logsCmd,
		schemaCmd,
		statsCmd,
		sessionCmd,
		evalCmd,
		clientsCmd,
		pairCmd,
		deviceCmd,
	)
}

var rootCmd = &cobra.Command{
	Use:   "tigerAgent",
	Short: "API server for tigerAgent",
	Long:  "Start the tigerAgent API server. It exposes workspaces, sessions, agents, LSP, MCP, skills, and more over a Unix socket (or Windows named pipe), so any client can drive tigerAgent through the HTTP API.",
	Example: `
# Start the API server on the default host
tigerAgent

# Start the server with debug logging in a specific directory
tigerAgent --debug --cwd /path/to/project

# Start the server on an explicit host
tigerAgent --host unix:///tmp/tigerAgent.sock

# Run with custom data directory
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

// copied from cobra:
const defaultVersionTemplate = `{{with .DisplayName}}{{printf "%s " .}}{{end}}{{printf "version %s" .Version}}
`

func Execute() {
	// FIXME: config.Load uses slog internally during provider resolution,
	// but the file-based logger isn't set up until after config is loaded
	// (because the log path depends on the data directory from config).
	// This creates a window where slog calls in config.Load leak to
	// stderr. We discard early logs here as a workaround. The proper
	// fix is to remove slog calls from config.Load and have it return
	// warnings/diagnostics instead of logging them as a side effect.
	slog.SetDefault(slog.New(slog.DiscardHandler))

	// NOTE: very hacky: we create a colorprofile writer with STDOUT, then make
	// it forward to a bytes.Buffer, write the colored heartbit to it, and then
	// finally prepend it in the version template.
	// Unfortunately cobra doesn't give us a way to set a function to handle
	// printing the version, and PreRunE runs after the version is already
	// handled, so that doesn't work either.
	// This is the only way I could find that works relatively well.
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

// newLocalWorkspace builds the in-process app for an already-loaded config
// store. Commands that must tweak the store before the agent is assembled —
// `tigerAgent eval` forces a model and auto-approval — call this directly instead
// of setupLocalWorkspace, so both paths still share one assembly.
func newLocalWorkspace(ctx context.Context, store *config.ConfigStore, debug bool) (workspace.Workspace, func(), error) {
	cfg := store.Config()
	cwd := store.WorkingDir()

	if err := os.MkdirAll(cfg.Options.DataDirectory, 0o700); err != nil {
		return nil, nil, fmt.Errorf("failed to create data directory: %q %w", cfg.Options.DataDirectory, err)
	}

	gitIgnorePath := filepath.Join(cfg.Options.DataDirectory, ".gitignore")
	if _, err := os.Stat(gitIgnorePath); os.IsNotExist(err) {
		if err := os.WriteFile(gitIgnorePath, []byte("*\n"), 0o644); err != nil {
			return nil, nil, fmt.Errorf("failed to create .gitignore file: %q %w", gitIgnorePath, err)
		}
	}

	if err := projects.Register(cwd, cfg.Options.DataDirectory); err != nil {
		slog.Warn("Failed to register project", "error", err)
	}

	conn, err := db.Connect(ctx, cfg.Options.DataDirectory)
	if err != nil {
		return nil, nil, err
	}

	tigerlog.Setup(config.GlobalLogPath(), debug)

	// Discover skills once before app.New. Local mode hosts a single
	// workspace per process, so WithGlobalMirror keeps the package
	// globals (which the TUI reads via skills.GetLatestStates) in sync
	// with the manager.
	discoveryCfg := localSkillsDiscoveryConfig(store)
	allSkills, activeSkills, skillStates := skills.DiscoverFromConfig(discoveryCfg)
	skillsMgr := skills.NewManager(
		allSkills, activeSkills, skillStates,
		skills.WithGlobalMirror(),
		skills.WithResolvedPaths(discoveryCfg.ResolvePaths()),
		skills.WithWorkingDir(discoveryCfg.WorkingDir),
	)

	appInstance, err := app.New(ctx, conn, store, skillsMgr)
	if err != nil {
		_ = conn.Close()
		slog.Error("Failed to create app instance", "error", err)
		return nil, nil, err
	}

	if shouldEnableMetrics(cfg) {
		event.Init()
	}

	ws := workspace.NewAppWorkspace(appInstance, store)
	cleanup := func() { appInstance.Shutdown() }
	return ws, cleanup, nil
}

// localSkillsDiscoveryConfig adapts a *config.ConfigStore to the inputs
// skills.DiscoverFromConfig expects.
func localSkillsDiscoveryConfig(store *config.ConfigStore) skills.DiscoveryConfig {
	opts := store.Config().Options
	var paths, disabled []string
	if opts != nil {
		paths = opts.SkillsPaths
		disabled = opts.DisabledSkills
	}
	var resolver func(string) (string, error)
	if r := store.Resolver(); r != nil {
		resolver = r.ResolveValue
	}
	return skills.DiscoveryConfig{
		SkillsPaths:    paths,
		DisabledSkills: disabled,
		WorkingDir:     store.WorkingDir(),
		Resolver:       resolver,
	}
}

func shouldEnableMetrics(cfg *config.Config) bool {
	if v, _ := strconv.ParseBool(os.Getenv("TIGERAGENT_DISABLE_METRICS")); v {
		return false
	}
	if v, _ := strconv.ParseBool(os.Getenv("DO_NOT_TRACK")); v {
		return false
	}
	if cfg.Options.DisableMetrics {
		return false
	}
	return true
}

func ResolveCwd(cmd *cobra.Command) (string, error) {
	cwd, _ := cmd.Flags().GetString("cwd")
	if cwd != "" {
		err := os.Chdir(cwd)
		if err != nil {
			return "", fmt.Errorf("failed to change directory: %v", err)
		}
		return cwd, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current working directory: %v", err)
	}
	return cwd, nil
}
