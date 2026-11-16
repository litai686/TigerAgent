package terminal

import (
	"context"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLocalPTYSessionOutputAndExit(t *testing.T) {
	spec := localPTYSpec{Shell: "/bin/sh", Args: []string{"-c", "printf hello"}}
	if runtime.GOOS == "windows" {
		spec = localPTYSpec{Shell: "cmd.exe", Args: []string{"/c", "echo hello"}}
	}

	var mu sync.Mutex
	var out []byte
	exited := make(chan struct{})
	var exitCode *int
	s, err := newLocalPTYSession(context.Background(), spec, 80, 24,
		func(_ string, p []byte) {
			mu.Lock()
			out = append(out, p...)
			mu.Unlock()
		},
		func(_ string, code *int, _ string) {
			exitCode = code
			close(exited)
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close(context.Background()) })

	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("local pty did not exit")
	}

	mu.Lock()
	text := string(out)
	mu.Unlock()
	require.Contains(t, text, "hello")
	require.NotNil(t, exitCode)
	require.Equal(t, 0, *exitCode)
}

func TestLocalPTYSessionResizeAndClose(t *testing.T) {
	spec := defaultLocalPTYSpec("", os.Environ())

	s, err := newLocalPTYSession(context.Background(), spec, 80, 24, nil, nil)
	require.NoError(t, err)

	require.NoError(t, s.Resize(120, 40))
	require.NoError(t, s.Resize(100, 30))

	s.Close(context.Background())
}
