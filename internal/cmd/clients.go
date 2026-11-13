package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/tigerAgent/tigerAgent/internal/server"
)

// clientsCmd lists paired and pending devices.
var clientsCmd = &cobra.Command{
	Use:   "clients",
	Short: "List paired devices and pending pairing requests",
	Long: `List paired devices and pending pairing requests.

Pairing is a purely local operation: it reads and writes the whitelist in the
server's TLS directory, so it never opens a network port and the permission to
approve a device is the permission to use the server's account.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		store, err := server.NewClientStore(tlsDir())
		if err != nil {
			return err
		}
		paired := store.List()
		pending := store.Pending()

		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "TLS directory: %s\n", tlsDir())
		fmt.Fprintf(out, "\nPaired devices (%d):\n", len(paired))
		fmt.Fprint(out, server.FormatClients(paired))

		fmt.Fprintf(out, "\nPending devices (%d, TTL 24h):\n", len(pending))
		if len(pending) == 0 {
			fmt.Fprintln(out, "none")
		}
		for _, p := range pending {
			fmt.Fprintf(out, "%s\tattempts=%d\tfirst_seen=%s\tlast_seen=%s\taddr=%s\n",
				p.Fingerprint, p.Attempts,
				p.FirstSeen.Format(time.RFC3339), p.LastSeen.Format(time.RFC3339), p.LastAddr)
		}
		if len(pending) > 0 {
			fmt.Fprintf(out, "\nApprove one with:\n  tigerAgent pair --approve <fingerprint> --name <device-name>\n")
		}
		return nil
	},
}

// pairCmd approves, revokes, imports, and pre-authorises devices.
var pairCmd = &cobra.Command{
	Use:   "pair",
	Short: "Approve, revoke, or pre-authorise client devices",
	Example: `
# Approve the device whose fingerprint is shown in the desktop client
tigerAgent pair --approve sha256:3q2-7wq0... --name "MacBook-Pro"

# Replace a lost device identity atomically
tigerAgent pair --approve sha256:new --replace sha256:old --name "MacBook-Pro"

# Revoke a stolen device (live connections are dropped within ~2s)
tigerAgent pair --revoke sha256:old --drop-connections

# Open a 5 minute pairing window for first-time setup
tigerAgent pair --window 5m --auto-approve

# Import a client certificate for unattended deployments
tigerAgent pair --import ./client.crt --name "build-agent-01"

# Show the pairing URI (address + server fingerprint, no secrets)
tigerAgent pair --qr --addr tcp://192.168.1.20:18471`,
	Args: cobra.NoArgs,
	RunE: runPair,
}

func runPair(cmd *cobra.Command, _ []string) error {
	flags := cmd.Flags()
	approve, _ := flags.GetString("approve")
	revoke, _ := flags.GetString("revoke")
	replace, _ := flags.GetString("replace")
	name, _ := flags.GetString("name")
	importPath, _ := flags.GetString("import")
	window, _ := flags.GetString("window")
	autoApprove, _ := flags.GetBool("auto-approve")
	dropConnections, _ := flags.GetBool("drop-connections")
	addr, _ := flags.GetString("addr")
	qr, _ := flags.GetBool("qr")
	closeWindow, _ := flags.GetBool("close-window")

	actions := 0
	for _, set := range []bool{approve != "", revoke != "", importPath != "", window != "", qr, closeWindow} {
		if set {
			actions++
		}
	}
	if actions == 0 {
		return fmt.Errorf("nothing to do: pass one of --approve, --revoke, --import, --window, --qr, --close-window")
	}
	if actions > 1 {
		return fmt.Errorf("pass exactly one of --approve, --revoke, --import, --window, --qr, --close-window")
	}
	if replace != "" && approve == "" {
		return fmt.Errorf("--replace requires --approve")
	}
	if dropConnections && revoke == "" {
		return fmt.Errorf("--drop-connections requires --revoke")
	}

	out := cmd.OutOrStdout()

	if closeWindow || window != "" || revoke != "" || approve != "" || importPath != "" {
		store, err := server.NewClientStore(tlsDir())
		if err != nil {
			return err
		}

		switch {
		case qr:
			// handled below
		case closeWindow:
			if err := store.CloseWindow(); err != nil {
				return err
			}
			fmt.Fprintln(out, "pairing window closed")
			return nil

		case window != "":
			d, err := time.ParseDuration(window)
			if err != nil {
				return fmt.Errorf("invalid --window %q: %w", window, err)
			}
			if d <= 0 {
				return fmt.Errorf("--window must be positive")
			}
			store.OpenWindow(d, autoApprove, true)
			fmt.Fprintf(out, "pairing window open for %s (auto_approve=%t, private networks only)\n", d, autoApprove)
			if !autoApprove {
				fmt.Fprintln(out, "devices still need `tigerAgent pair --approve <fingerprint>`")
			}
			return nil

		case importPath != "":
			fp, err := server.FingerprintFromFile(importPath)
			if err != nil {
				return err
			}
			if err := store.Pair(fp, name); err != nil {
				return err
			}
			fmt.Fprintf(out, "imported %s\n", fp)
			return nil

		case approve != "":
			if replace != "" {
				if err := store.PairReplace(approve, name, replace); err != nil {
					return err
				}
				fmt.Fprintf(out, "paired %s (replaced %s)\n", normalizeFP(approve), normalizeFP(replace))
				return nil
			}
			if err := store.Pair(approve, name); err != nil {
				return err
			}
			fmt.Fprintf(out, "paired %s\n", normalizeFP(approve))
			return nil

		case revoke != "":
			removed, err := store.Revoke(revoke)
			if err != nil {
				return err
			}
			if !removed {
				fmt.Fprintf(out, "%s was not paired\n", normalizeFP(revoke))
				return nil
			}
			fmt.Fprintf(out, "revoked %s\n", normalizeFP(revoke))
			if dropConnections {
				fmt.Fprintln(out, "a running server drops matching live connections within ~2s")
			}
			return nil
		}
	}

	if qr {
		if addr == "" {
			return fmt.Errorf("--qr requires --addr, e.g. --addr tcp://192.168.1.20:18471")
		}
		store, err := server.NewCertStore(tlsDir(), 0)
		if err != nil {
			return err
		}
		uri := pairingURI(addr, store.Fingerprint())
		fmt.Fprintln(out, uri)
		fmt.Fprintf(out, "\naddr:        %s\nfingerprint: %s\n", addr, store.Fingerprint())
		fmt.Fprintln(out, "This URI contains no secrets: approval still requires `tigerAgent pair --approve`.")
		return nil
	}

	return nil
}

func normalizeFP(fp string) string {
	norm, err := server.ParseFingerprint(fp)
	if err != nil {
		return strings.TrimSpace(fp)
	}
	return norm
}

func init() {
	pairCmd.Flags().String("approve", "", "Approve a client fingerprint")
	pairCmd.Flags().String("revoke", "", "Revoke a client fingerprint")
	pairCmd.Flags().String("replace", "", "With --approve: remove this fingerprint atomically (lost device)")
	pairCmd.Flags().String("name", "", "Display name for the device")
	pairCmd.Flags().String("import", "", "Import a client certificate (PEM or DER) and approve its fingerprint")
	pairCmd.Flags().String("window", "", "Open a pairing window, e.g. 5m")
	pairCmd.Flags().Bool("auto-approve", false, "With --window: auto-approve devices during the window")
	pairCmd.Flags().Bool("drop-connections", false, "With --revoke: also drop live connections (running server)")
	pairCmd.Flags().Bool("close-window", false, "Close an open pairing window")
	pairCmd.Flags().Bool("qr", false, "Print the pairing URI (address + server fingerprint)")
	pairCmd.Flags().String("addr", "", "With --qr: the address clients should use")
}
