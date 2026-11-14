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
)

// tlsSettings is the resolved transport-security configuration for server
// mode. Command-line flags win over options.server in the config file.
type tlsSettings struct {
	mode              string
	certFile          string
	keyFile           string
	certValidityDays  int
	allowPlaintextTCP bool
	regenerate        bool
	regenerateCert    bool
	printFingerprint  bool
	printConnection   bool
	rotateToken       bool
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
	if s.certValidityDays, err = flags.GetInt("tls-cert-days"); err != nil {
		return s, err
	}
	if s.allowPlaintextTCP, err = flags.GetBool("allow-plaintext-tcp"); err != nil {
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
	if s.printConnection, err = flags.GetBool("print-connection"); err != nil {
		return s, err
	}
	if s.rotateToken, err = flags.GetBool("rotate-token"); err != nil {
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
	if (s.certFile == "") != (s.keyFile == "") {
		return s, fmt.Errorf("--tls-cert and --tls-key must be provided together")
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
	if s.certValidityDays == 0 {
		s.certValidityDays = opts.CertValidityDays
	}
	if !s.allowPlaintextTCP {
		s.allowPlaintextTCP = opts.AllowPlaintextTCP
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
	if settings.certFile == "" {
		warnLegacyIdentity(cmd, certStore)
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

	cfg, err := server.ServerTLSConfig(server.TLSOptions{
		CertStore: certStore,
		CertFile:  settings.certFile,
		KeyFile:   settings.keyFile,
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
	if settings.certFile == "" {
		warnLegacyIdentity(cmd, certStore)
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

// printConnection writes the single line clients paste into their settings:
// address + SPKI pin + bearer token. It creates the identity and token when
// missing, so it is safe to run before the first start.
func printConnection(cmd *cobra.Command, hostURL *url.URL) error {
	settings, err := loadTLSSettings(cmd)
	if err != nil {
		return err
	}
	if hostURL.Scheme != "tcp" {
		return fmt.Errorf("--print-connection only applies to tcp:// listeners (got %s)", hostURL.Scheme)
	}
	if settings.mode == tlsModeOff {
		return fmt.Errorf("--print-connection requires TLS: clients always pin the server fingerprint and never fall back to plaintext")
	}
	certStore, err := server.NewCertStore(tlsDir(), settings.certValidityDays)
	if err != nil {
		return err
	}
	if settings.certFile == "" {
		warnLegacyIdentity(cmd, certStore)
	}
	pin := certStore.Fingerprint()
	if settings.certFile != "" && settings.keyFile != "" {
		pin, err = server.FingerprintFromFile(settings.certFile)
		if err != nil {
			return err
		}
	}
	authStore, err := server.NewAuthStore(tlsDir())
	if err != nil {
		return err
	}
	addr := advertiseAddr(hostURL)
	first := authStore.FirstToken()
	fmt.Println(server.ConnectionString(addr, pin, first.Token))
	fmt.Fprintf(cmd.ErrOrStderr(), "Admin UI:   https://%s/admin/\n", addr)
	fmt.Fprintf(cmd.ErrOrStderr(), "Admin login fingerprint: %s\n", pin)
	fmt.Fprintf(cmd.ErrOrStderr(), "Admin login token:       %s\n", first.Token)
	return nil
}

// warnLegacyIdentity reports that a pre-ECDSA identity was upgraded to ECDSA
// P-256 on load. The SPKI pin changes in that case, so every paired client and
// the admin login fingerprint must be updated to the new connection string.
// It writes to stderr because --print-* commands run before the logger is set
// up (Execute discards early slog output).
func warnLegacyIdentity(cmd *cobra.Command, cs *server.CertStore) {
	if cs.LegacyIdentityReplaced() {
		fmt.Fprintf(cmd.ErrOrStderr(),
			"WARN: replaced legacy Ed25519 TLS identity with ECDSA P-256; fingerprint changed, clients must re-pair (new fingerprint: %s)\n",
			cs.Fingerprint())
	}
}

// advertiseAddr turns the listen address into one a client can dial: when the
// server binds every interface, pick the first non-loopback IPv4 instead of
// advertising 0.0.0.0.
func advertiseAddr(hostURL *url.URL) string {
	host, port, err := net.SplitHostPort(hostURL.Host)
	if err != nil {
		return hostURL.Host
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		if local := firstNonLoopbackIPv4(); local != "" {
			host = local
		} else {
			host = "127.0.0.1"
		}
	}
	return net.JoinHostPort(host, port)
}

func firstNonLoopbackIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		if ip4 := ipnet.IP.To4(); ip4 != nil {
			return ip4.String()
		}
	}
	return ""
}
