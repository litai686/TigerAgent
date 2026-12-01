package cmd

import (
	"net"
	"net/url"
	"path/filepath"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

// authDir is where the web login token file lives.
func authDir() string {
	return filepath.Join(config.GlobalWorkspaceDir(), "web")
}

// advertiseAddr turns the listen address into one a browser can use: when the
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
