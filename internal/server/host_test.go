package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultHostIsTCP(t *testing.T) {
	require.Equal(t, "tcp://127.0.0.1:6464", DefaultHost())
}

func TestParseHostURLOnlyTCP(t *testing.T) {
	u, err := ParseHostURL("tcp://:18471")
	require.NoError(t, err)
	require.Equal(t, "tcp", u.Scheme)
	require.Equal(t, ":18471", u.Host)

	for _, host := range []string{"unix:///tmp/tigerAgent.sock", "npipe:////./pipe/tigerAgent.sock"} {
		_, err := ParseHostURL(host)
		require.Error(t, err, host)
		require.Contains(t, err.Error(), "only tcp:// is supported")
	}
}
