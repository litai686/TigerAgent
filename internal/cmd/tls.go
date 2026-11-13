package cmd

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/server"
)

const (
	tlsModeAuto = "auto"
	tlsModeOn   = "on"
	tlsModeOff  = "off"

	clientAuthMTLS = "mtls"
	clientAuthNone = "none"
)

// tlsSettings is the resolved transport-security configuration for server
// mode. Command-line flags win over options.server in the config file.
type tlsSettings struct {
	mode              string
	certFile          string
	keyFile           string
	clientAuth        string
	certValidityDays  int
	allowPlaintextTCP bool
	pinnedClients     []string
	pairWindow        string
	pairAutoApprove   bool
	regenerate        bool
	regenerateCert    bool
	printFingerprint  bool
}

// tlsDir returns the directory holding server TLS material (key, certificate,
// whitelist, pending list, pairing window).
func tlsDir() string {
	return filepath.Join(config.GlobalWorkspaceDir(), server.DefaultTLSDirName)
}

func loadTLSSettings(cmd *cobra.Command) (tlsSettings, error) {
	var s tlsSettings
	var err error
	flags := cmd.Flags()

	if s.mode, err = flags.GetString("tls"); err != nil {
		return s, err
	}
	if s.certFile, err = flags.GetString("tls-cert"); err != nil {
		return s, err
	}
	if s.keyFile, err = flags.GetString("tls-key"); err != nil {
		return s, err
	}
	if s.clientAuth, err = flags.GetString("tls-client-auth"); err != nil {
		return s, err
	}
	if s.certValidityDays, err = flags.GetInt("tls-cert-days"); err != nil {
		return s, err
	}
	if s.allowPlaintextTCP, err = flags.GetBool("allow-plaintext-tcp"); err != nil {
		return s, err
	}
	if s.pinnedClients, err = flags.GetStringSlice("pinned-clients"); err != nil {
		return s, err
	}
	if s.pairWindow, err = flags.GetString("pair-window"); err != nil {
		return s, err
	}
	if s.pairAutoApprove, err = flags.GetBool("pair-auto-approve"); err != nil {
		return s, err
	}
	if s.regenerate, err = flags.GetBool("tls-regenerate"); err != nil {
		return s, err
	}
	if s.regenerateCert, err = flags.GetBool("tls-regenerate-cert"); err != nil {
		return s, err
	}
	if s.printFingerprint, err = flags.GetBool("print-fingerprint"); err != nil {
		return s, err
	}

	s.mode = strings.ToLower(strings.TrimSpace(s.mode))
	switch s.mode {
	case "":
		s.mode = tlsModeAuto
	case tlsModeAuto, tlsModeOn, tlsModeOff:
	default:
		return s, fmt.Errorf("invalid --tls value %q: expected auto, on, or off", s.mode)
	}
	s.clientAuth = strings.ToLower(strings.TrimSpace(s.clientAuth))
	switch s.clientAuth {
	case "", clientAuthMTLS, clientAuthNone:
	default:
		return s, fmt.Errorf("invalid --tls-client-auth value %q: expected mtls or none", s.clientAuth)
	}
	if (s.certFile == "") != (s.keyFile == "") {
		return s, fmt.Errorf("--tls-cert and --tls-key must be provided together")
	}
	if s.pairWindow != "" {
		if _, err := time.ParseDuration(s.pairWindow); err != nil {
			return s, fmt.Errorf("invalid --pair-window %q: %w", s.pairWindow, err)
		}
	}
	return s, nil
}

// applyServerOptions fills unset fields from options.server in the config
// file. Flags always win.
func applyServerOptions(s *tlsSettings, opts *config.ServerOptions) {
	if opts == nil {
		return
	}
	if s.mode == tlsModeAuto && opts.TLS != "" {
		s.mode = strings.ToLower(strings.TrimSpace(opts.TLS))
	}
	if s.certFile == "" && s.keyFile == "" {
		s.certFile = opts.CertFile
		s.keyFile = opts.KeyFile
	}
	if s.clientAuth == "" && opts.ClientAuth != "" {
		s.clientAuth = strings.ToLower(strings.TrimSpace(opts.ClientAuth))
	}
	if s.certValidityDays == 0 {
		s.certValidityDays = opts.CertValidityDays
	}
	if !s.allowPlaintextTCP {
		s.allowPlaintextTCP = opts.AllowPlaintextTCP
	}
	if len(s.pinnedClients) == 0 {
		s.pinnedClients = opts.PinnedClients
	}
	if s.pairWindow == "" {
		s.pairWindow = opts.PairWindow
	}
	if !s.pairAutoApprove {
		s.pairAutoApprove = opts.PairAutoApprove
	}
}

// hostIsLoopback reports whether a listen address only accepts loopback
// connections. Binding all interfaces (empty host, 0.0.0.0, ::) is NOT
// loopback: that is exactly the case TLS exists for.
func hostIsLoopback(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.Trim(host, "[]")
	switch host {
	case "":
		return false
	case "localhost":
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback()
}

// buildTLSSetup resolves the transport-security configuration for the given
// listen host. It returns nil when the listener stays plaintext.
func buildTLSSetup(cmd *cobra.Command, hostURL *url.URL, store *config.ConfigStore) (*server.TLSSetup, error) {
	settings, err := loadTLSSettings(cmd)
	if err != nil {
		return nil, err
	}
	if store != nil && store.Config() != nil {
		applyServerOptions(&settings, store.Config().Options.Server)
	}

	isTCP := hostURL.Scheme == "tcp"
	enabled := settings.mode == tlsModeOn || (settings.mode == tlsModeAuto && isTCP)
	if settings.mode == tlsModeOn && !isTCP {
		return nil, fmt.Errorf("--tls=on is only supported for tcp:// hosts (unix sockets and named pipes rely on OS permissions)")
	}
	if !enabled {
		if isTCP && !settings.allowPlaintextTCP && !hostIsLoopback(hostURL.Host) {
			return nil, fmt.Errorf(
				"refusing plaintext tcp on %s: use --tls=on (default for tcp) or --tls=off --allow-plaintext-tcp to accept the risk",
				hostURL.Host)
		}
		return nil, nil
	}

	certStore, err := server.NewCertStore(tlsDir(), settings.certValidityDays)
	if err != nil {
		return nil, err
	}
	switch {
	case settings.regenerate:
		if err := certStore.RegenerateKeys(); err != nil {
			return nil, err
		}
	case settings.regenerateCert:
		if err := certStore.RegenerateCert(); err != nil {
			return nil, err
		}
	}

	clients, err := server.NewClientStore(tlsDir())
	if err != nil {
		return nil, err
	}
	for _, fp := range settings.pinnedClients {
		if strings.TrimSpace(fp) == "" {
			continue
		}
		if err := clients.Pair(fp, "pinned"); err != nil {
			return nil, fmt.Errorf("invalid pinned client %q: %w", fp, err)
		}
	}
	if settings.pairWindow != "" {
		d, err := time.ParseDuration(settings.pairWindow)
		if err != nil {
			return nil, err
		}
		clients.OpenWindow(d, settings.pairAutoApprove, true)
	}

	clientAuth := settings.clientAuth
	if clientAuth == "" {
		clientAuth = clientAuthMTLS
	}
	cfg, err := server.ServerTLSConfig(server.TLSOptions{
		CertStore:  certStore,
		CertFile:   settings.certFile,
		KeyFile:    settings.keyFile,
		ClientAuth: clientAuth,
		Clients:    clients,
	})
	if err != nil {
		return nil, err
	}

	pin := certStore.Fingerprint()
	if settings.certFile != "" && len(cfg.Certificates) > 0 && cfg.Certificates[0].Leaf != nil {
		pin = server.SPKIFingerprint(cfg.Certificates[0].Leaf)
	}
	return &server.TLSSetup{
		Config:      cfg,
		Fingerprint: pin,
		ClientAuth:  clientAuth,
		Clients:     clients,
	}, nil
}

// printFingerprint writes the server pin and pairing hints to stdout. It
// creates the identity when missing, so it is safe to run before first start.
func printFingerprint(cmd *cobra.Command) error {
	settings, err := loadTLSSettings(cmd)
	if err != nil {
		return err
	}
	certStore, err := server.NewCertStore(tlsDir(), settings.certValidityDays)
	if err != nil {
		return err
	}
	if settings.regenerate {
		if err := certStore.RegenerateKeys(); err != nil {
			return err
		}
	} else if settings.regenerateCert {
		if err := certStore.RegenerateCert(); err != nil {
			return err
		}
	}
	if settings.certFile != "" && settings.keyFile != "" {
		pin, err := server.FingerprintFromFile(settings.certFile)
		if err != nil {
			return err
		}
		fmt.Println(pin)
		return nil
	}
	fmt.Println(certStore.Fingerprint())
	fmt.Fprintf(cmd.ErrOrStderr(), "certificate valid until %s\n", certStore.ExpiresAt().Format(time.RFC3339))
	return nil
}

// pairingURI builds tigerAgent://pair?addr=…&fp=… (no secrets inside).
func pairingURI(addr, fp string) string {
	v := url.Values{}
	v.Set("addr", addr)
	v.Set("fp", fp)
	return "tigerAgent://pair?" + v.Encode()
}
