package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/home"
	tigerlog "github.com/tigerAgent/tigerAgent/internal/log"
	"github.com/tigerAgent/tigerAgent/internal/server"
)

var serverHost string

// runServer starts the tigerAgent API server and blocks until it is asked to
// shut down.
func runServer(cmd *cobra.Command) error {
	dataDir, err := cmd.Flags().GetString("data-dir")
	if err != nil {
		return fmt.Errorf("failed to get data directory: %v", err)
	}
	debug, err := cmd.Flags().GetBool("debug")
	if err != nil {
		return fmt.Errorf("failed to get debug flag: %v", err)
	}

	cfg, err := config.Load(config.GlobalWorkspaceDir(), dataDir, debug)
	if err != nil {
		return fmt.Errorf("failed to load configuration: %v", err)
	}

	host := serverHost
	if host == "" {
		host = server.DefaultHost()
	}

	hostURL, err := server.ParseHostURL(host)
	if err != nil {
		return fmt.Errorf("invalid server host: %v", err)
	}

	// --print-fingerprint / --print-connection / --rotate-token only need the
	// certificate and token files, not the backend, so handle them before
	// touching the database.
	if rotate, flagErr := cmd.Flags().GetBool("rotate-token"); flagErr == nil && rotate {
		store, err := server.NewAuthStore(tlsDir())
		if err != nil {
			return err
		}
		if _, err := store.Rotate(); err != nil {
			return err
		}
		if hostURL.Scheme == "tcp" {
			// A running server reloads tokens.json within a second, so the
			// rotation takes effect without a restart.
			return printConnection(cmd, hostURL)
		}
		fmt.Fprintln(cmd.OutOrStdout(), "token rotated")
		return nil
	}
	if printFP, flagErr := cmd.Flags().GetBool("print-fingerprint"); flagErr == nil && printFP {
		return printFingerprint(cmd)
	}
	if printConn, flagErr := cmd.Flags().GetBool("print-connection"); flagErr == nil && printConn {
		return printConnection(cmd, hostURL)
	}

	logFile := config.GlobalLogPath()

	if term.IsTerminal(os.Stderr.Fd()) {
		tigerlog.Setup(logFile, debug, os.Stderr)
	} else {
		tigerlog.Setup(logFile, debug)
	}

	// First start: give the server a usable default work directory
	// (~/tiger) so the desktop can create a workspace there instead of
	// falling back to the process cwd. Existing work_directories are
	// never touched.
	if dir, err := config.EnsureDefaultWorkDir(cfg, home.Dir()); err != nil {
		slog.Warn("Failed to prepare default work directory", "error", err)
	} else if dir != "" {
		slog.Info("Created default work directory", "path", dir)
	}

	srv := server.NewServer(cfg, hostURL.Scheme, hostURL.Host)
	srv.SetLogger(slog.Default())
	// tigerAgent's server is a long-lived process the user starts (nohup /
	// systemd) and the desktop only connects to, so an empty workspace list
	// must not stop it. --auto-exit restores the embedded-server behavior
	// for setups that want an idle server to exit on its own.
	if autoExit, flagErr := cmd.Flags().GetBool("auto-exit"); flagErr == nil && autoExit {
		srv.SetAutoExitOnIdle(true)
	}

	setup, err := buildTLSSetup(cmd, hostURL, cfg)
	if err != nil {
		return err
	}
	if setup != nil {
		srv.EnableTLS(*setup)
		slog.Info("TLS enabled",
			"fingerprint", setup.Fingerprint,
			"dir", tlsDir(),
		)
	} else if hostURL.Scheme == "tcp" {
		slog.Warn("Serving plaintext on TCP: traffic and the bearer token are not encrypted", "addr", host)
	}
	// Every tcp:// listener requires a bearer token; unix sockets and named
	// pipes rely on OS permissions. The connection string bundles address,
	// fingerprint and token so a client only has to paste one line.
	if hostURL.Scheme == "tcp" {
		authStore, err := server.NewAuthStore(tlsDir())
		if err != nil {
			return err
		}
		srv.EnableAuth(authStore)
		token := authStore.FirstToken()
		if setup != nil {
			addr := advertiseAddr(hostURL)
			fmt.Fprintf(os.Stderr, "Client connection string (paste into the app):\n%s\n",
				server.ConnectionString(addr, setup.Fingerprint, token.Token))
			fmt.Fprintf(os.Stderr, "\nAdmin UI:   https://%s/admin/\n", addr)
			fmt.Fprintf(os.Stderr, "Admin login fingerprint: %s\n", setup.Fingerprint)
			fmt.Fprintf(os.Stderr, "Admin login token:       %s\n", token.Token)
		} else {
			fmt.Fprintf(os.Stderr, "Bearer token (plaintext TCP, client connection strings need TLS): %s\n", token.Token)
		}
	}
	slog.Info("Starting tigerAgent server...", "addr", host)

	errch := make(chan error, 1)
	sigch := make(chan os.Signal, 1)
	sigs := []os.Signal{os.Interrupt}
	sigs = append(sigs, addSignals(sigs)...)
	signal.Notify(sigch, sigs...)

	go func() {
		errch <- srv.ListenAndServe()
	}()

	select {
	case <-sigch:
		slog.Info("Received interrupt signal...")
	case err = <-errch:
		if err != nil && !errors.Is(err, server.ErrServerClosed) {
			_ = srv.Close()
			slog.Error("Server error", "error", err)
			return fmt.Errorf("server error: %v", err)
		}
	}

	if errors.Is(err, server.ErrServerClosed) {
		return nil
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
	defer cancel()

	slog.Info("Shutting down...")

	if err := srv.Shutdown(ctx); err != nil {
		slog.Error("Failed to shutdown server", "error", err)
		return fmt.Errorf("failed to shutdown server: %v", err)
	}

	return nil
}
