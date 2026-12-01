package server

import (
	"fmt"
	"net"
)

// listenTCPWildcard binds a wildcard TCP port (the host part of the listen
// address is empty, e.g. ":18471") as two explicit sockets: 0.0.0.0 (IPv4)
// and [::] with IPV6_V6ONLY=1 (IPv6).
//
// Passing such an address to a single net.Listen("tcp", ...) yields one
// dual-stack socket instead. That works for both families but shows up
// only under tcp6 in netstat/ss, which is easy to mistake for an
// IPv6-only listener. Explicit sockets keep the two families independent
// and visible as tcp + tcp6, matching how sshd binds port 22.
//
// IPv4 is mandatory: its bind failure is returned as an error, so a busy
// port or a restricted host fails startup instead of silently serving one
// family. IPv6 is optional: hosts with IPv6 disabled keep serving IPv4 and
// get a warning describing the failed IPv6 bind.
func listenTCPWildcard(port string) (lns []net.Listener, warnings []string, err error) {
	addr4 := net.JoinHostPort("0.0.0.0", port)
	ln4, err := net.Listen("tcp4", addr4) //nolint:noctx
	if err != nil {
		return nil, nil, fmt.Errorf("IPv4 listen on %s: %w", addr4, err)
	}
	// With port "0" the kernel picks the port; bind IPv6 to the same one so
	// both sockets share it.
	if _, actual, splitErr := net.SplitHostPort(ln4.Addr().String()); splitErr == nil {
		port = actual
	}

	addr6 := net.JoinHostPort("::", port)
	ln6, err6 := net.Listen("tcp6", addr6) //nolint:noctx
	if err6 != nil {
		return []net.Listener{ln4}, []string{
			fmt.Sprintf("IPv6 listen on %s failed, serving IPv4 only: %v", addr6, err6),
		}, nil
	}
	return []net.Listener{ln4, ln6}, nil, nil
}

// bindListener creates the TCP listener(s) backing s.Addr.
//
// Wildcard TCP addresses (empty host, e.g. ":18471") are bound once per
// address family via [listenTCPWildcard]; every other address yields a single
// listener.
func (s *Server) bindListener() (lns []net.Listener, warnings []string, err error) {
	if s.network != "tcp" {
		return nil, nil, fmt.Errorf("unsupported network %q: only tcp is supported", s.network)
	}
	if host, port, splitErr := net.SplitHostPort(s.Addr); splitErr == nil && host == "" {
		return listenTCPWildcard(port)
	}
	ln, err := net.Listen("tcp", s.Addr) //nolint:noctx
	if err != nil {
		return nil, nil, err
	}
	return []net.Listener{ln}, nil, nil
}
