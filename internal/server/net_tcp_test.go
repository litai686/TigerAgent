package server

import (
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestListenTCPWildcardBindsBothFamilies checks the wildcard port is bound
// once per address family on the same port and that each wildcard socket
// accepts its loopback address. Hosts without IPv6 (or without IPv4) get a
// warning instead of an error and are expected to yield a single listener.
func TestListenTCPWildcardBindsBothFamilies(t *testing.T) {
	lns, warnings, err := listenTCPWildcard("0")
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, ln := range lns {
			_ = ln.Close()
		}
	})
	require.NotEmpty(t, lns)
	for _, w := range warnings {
		t.Log(w)
	}
	require.Equal(t, 2-len(warnings), len(lns), "one listener per bound family")

	var port string
	for _, ln := range lns {
		host, gotPort, splitErr := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, splitErr)
		if port == "" {
			port = gotPort
		}
		require.Equal(t, port, gotPort, "both families must share the port")

		switch host {
		case "0.0.0.0":
			conn, dialErr := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", port), time.Second)
			require.NoError(t, dialErr, "IPv4 wildcard listener must accept 127.0.0.1")
			_ = conn.Close()
		case "::":
			conn, dialErr := net.DialTimeout("tcp6", net.JoinHostPort("::1", port), time.Second)
			require.NoError(t, dialErr, "IPv6 wildcard listener must accept ::1")
			_ = conn.Close()
		default:
			t.Fatalf("unexpected wildcard bind host %q", host)
		}
	}
}

// TestBindListenerOnlySplitsWildcard ensures the dual bind is limited to the
// wildcard form: an explicit host keeps a single listener.
func TestBindListenerOnlySplitsWildcard(t *testing.T) {
	wildcard := &Server{network: "tcp", Addr: ":0"}
	lns, removedStale, warnings, err := wildcard.bindListener()
	require.NoError(t, err)
	require.False(t, removedStale)
	require.Len(t, lns, 2-len(warnings))
	for _, ln := range lns {
		_ = ln.Close()
	}

	explicit := &Server{network: "tcp", Addr: "127.0.0.1:0"}
	lns, removedStale, warnings, err = explicit.bindListener()
	require.NoError(t, err)
	require.False(t, removedStale)
	require.Empty(t, warnings)
	require.Len(t, lns, 1)
	host, _, splitErr := net.SplitHostPort(lns[0].Addr().String())
	require.NoError(t, splitErr)
	require.Equal(t, "127.0.0.1", host)
	_ = lns[0].Close()
}

// TestListenAndServeWildcardServesBothFamilies checks the multi-listener
// serve loop end to end: a wildcard TCP server answers /v1/health on the
// IPv4 and IPv6 loopbacks it actually bound.
func TestListenAndServeWildcardServesBothFamilies(t *testing.T) {
	srv := &Server{Addr: ":0", network: "tcp"}
	srv.installHandler()
	srv.SetLogger(nil)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	t.Cleanup(func() {
		_ = srv.Close()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Error("ListenAndServe did not return after Close")
		}
	})

	require.Eventually(t, func() bool {
		srv.lnMu.Lock()
		defer srv.lnMu.Unlock()
		return len(srv.lns) > 0
	}, 5*time.Second, 10*time.Millisecond)

	srv.lnMu.Lock()
	lns := append([]net.Listener(nil), srv.lns...)
	srv.lnMu.Unlock()

	client := &http.Client{Timeout: 2 * time.Second}
	for _, ln := range lns {
		host, port, splitErr := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, splitErr)
		var url string
		switch host {
		case "0.0.0.0":
			url = "http://" + net.JoinHostPort("127.0.0.1", port) + "/v1/health"
		case "::":
			url = "http://" + net.JoinHostPort("::1", port) + "/v1/health"
		default:
			t.Fatalf("unexpected wildcard bind host %q", host)
		}
		resp, err := client.Get(url)
		require.NoError(t, err, "GET %s", url)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, "GET %s", url)
	}
}
