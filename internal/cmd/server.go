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

const statsPrewarmDelay = 2 * time.Second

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

	if rotate, flagErr := cmd.Flags().GetBool("rotate-token"); flagErr == nil && rotate {
		store, err := server.NewAuthStore(authDir())
		if err != nil {
			return err
		}
		rec, err := store.Rotate()
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Web token: %s\n", rec.Token)
		return nil
	}

	logFile := config.GlobalLogPath()

	if term.IsTerminal(os.Stderr.Fd()) {
		tigerlog.SetupWithRole(logFile, "admAgent-server", debug, os.Stderr)
	} else {
		tigerlog.SetupWithRole(logFile, "admAgent-server", debug)
	}

	// First start: give the server a usable default work directory
	// (~/home) so the desktop can create a workspace there instead of
	// falling back to the process cwd. Existing work_directories are
	// never touched.
	if dir, err := config.EnsureDefaultWorkDir(cfg, home.Dir()); err != nil {
		slog.Warn("Failed to prepare default work directory", "error", err)
	} else if dir != "" {
		slog.Info("Created default work directory", "path", dir)
	}

	srv := server.NewServer(cfg, hostURL.Scheme, hostURL.Host)
	srv.SetLogger(slog.Default())
	if err := srv.EnableWebUI(); err != nil {
		return fmt.Errorf("failed to load web UI: %v", err)
	}
	// tigerAgent's server is a long-lived process the user starts (nohup /
	// systemd), so an empty workspace list must not stop it. --auto-exit
	// restores the embedded-server behavior for setups that want an idle
	// server to exit on its own.
	if autoExit, flagErr := cmd.Flags().GetBool("auto-exit"); flagErr == nil && autoExit {
		srv.SetAutoExitOnIdle(true)
	}

	authStore, err := server.NewAuthStore(authDir())
	if err != nil {
		return err
	}
	srv.EnableAuth(authStore)
	token := authStore.FirstToken()

	addr := advertiseAddr(hostURL)
	fmt.Fprintf(os.Stderr, "Web UI: http://%s/app/\n", addr)
	if token.Token != "" {
		fmt.Fprintf(os.Stderr, "Web token: %s\n", token.Token)
	}
	fmt.Fprintln(os.Stderr, "WARNING: HTTP is unencrypted; bind loopback or use an external TLS tunnel.")
	prewarmCtx, stopPrewarm := context.WithCancel(cmd.Context())
	defer stopPrewarm()
	go func() {
		timer := time.NewTimer(statsPrewarmDelay)
		defer timer.Stop()
		select {
		case <-prewarmCtx.Done():
			return
		case <-timer.C:
		}
		srv.PrewarmStats(prewarmCtx)
	}()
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
