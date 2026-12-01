package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultHostIsTCP(t *testing.T) {
	require.Equal(t, "tcp://127.0.0.1:6464", DefaultHost())
}

func TestParseHostURL(t *testing.T) {
	for _, tc := range []struct {
		in   string
		host string
	}{
		{"tcp://127.0.0.1:6464", "127.0.0.1:6464"},
		{"tcp://:18471", ":18471"},
		{"127.0.0.1:6464", "127.0.0.1:6464"},
		{":18471", ":18471"},
	} {
		u, err := ParseHostURL(tc.in)
		require.NoError(t, err, tc.in)
		require.Equal(t, "tcp", u.Scheme)
		require.Equal(t, tc.host, u.Host)
	}
}

func TestParseHostURLRejectsNonTCP(t *testing.T) {
	for _, host := range []string{"unix:///tmp/tigerAgent.sock", "npipe:////./pipe/tigerAgent.sock"} {
		_, err := ParseHostURL(host)
		require.Error(t, err, host)
		require.Contains(t, err.Error(), "only host:port or tcp://host:port is supported")
	}
}

func TestParseHostURLRequiresPort(t *testing.T) {
	for _, host := range []string{"tcp://127.0.0.1", "127.0.0.1"} {
		_, err := ParseHostURL(host)
		require.Error(t, err, host)
		require.Contains(t, err.Error(), "missing port")
	}
}
