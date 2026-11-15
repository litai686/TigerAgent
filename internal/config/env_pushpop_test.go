package config

import (
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPushPopTigerAgentEnvNested documents the shared-window contract: inner
// callers extend the window, and the original environment only comes back once
// the outermost caller returns.
func TestPushPopTigerAgentEnvNested(t *testing.T) {
	t.Setenv("TIGERAGENT_PUSHPOP_TEST", "override")
	t.Setenv("PUSHPOP_TEST", "original")

	restoreOuter := PushPopTigerAgentEnv()
	require.Equal(t, "override", os.Getenv("PUSHPOP_TEST"))

	restoreInner := PushPopTigerAgentEnv()
	require.Equal(t, "override", os.Getenv("PUSHPOP_TEST"))

	restoreInner()
	restoreInner() // idempotent: a double restore must not end the window early
	require.Equal(t, "override", os.Getenv("PUSHPOP_TEST"), "inner restore must not end the shared window")

	restoreOuter()
	require.Equal(t, "original", os.Getenv("PUSHPOP_TEST"))
}

// TestPushPopTigerAgentEnvConcurrent guards the cross-store reload case: two
// ConfigStores reloading at once must not record each other's temporary values
// as "original" and leave the override behind.
func TestPushPopTigerAgentEnvConcurrent(t *testing.T) {
	t.Setenv("TIGERAGENT_PUSHPOP_CONC", "override")
	t.Setenv("PUSHPOP_CONC", "original")

	var wg sync.WaitGroup
	failures := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			restore := PushPopTigerAgentEnv()
			if got := os.Getenv("PUSHPOP_CONC"); got != "override" {
				failures <- got
			}
			restore()
		}()
	}
	wg.Wait()
	close(failures)
	for got := range failures {
		t.Fatalf("env inside an active window = %q, want override", got)
	}
	require.Equal(t, "original", os.Getenv("PUSHPOP_CONC"), "overlapping windows must not leak the override")
}
