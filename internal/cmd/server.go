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

	// --print-fingerprint only needs the certificate identity, not the
	// backend, so handle it before touching the database.
	if printFP, flagErr := cmd.Flags().GetBool("print-fingerprint"); flagErr == nil && printFP {
		return printFingerprint(cmd)
	}

	logFile := config.GlobalLogPath()

	if term.IsTerminal(os.Stderr.Fd()) {
		tigerlog.Setup(logFile, debug, os.Stderr)
	} else {
		tigerlog.Setup(logFile, debug)
	}

	srv := server.NewServer(cfg, hostURL.Scheme, hostURL.Host)
	srv.SetLogger(slog.Default())

	setup, err := buildTLSSetup(cmd, hostURL, cfg)
	if err != nil {
		return err
	}
	if setup != nil {
		srv.EnableTLS(*setup)
		slog.Info("TLS enabled",
			"fingerprint", setup.Fingerprint,
			"client_auth", setup.ClientAuth,
			"dir", tlsDir(),
		)
		fmt.Fprintf(os.Stderr, "Server fingerprint: %s\n", setup.Fingerprint)
		fmt.Fprintf(os.Stderr, "Pair a device: tigerAgent pair --approve %s --name <device>\n", setup.Fingerprint)
	} else if hostURL.Scheme == "tcp" {
		slog.Warn("Serving plaintext on TCP: no encryption and no client authentication", "addr", host)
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
