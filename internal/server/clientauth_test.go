package server

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	fpA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fpB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	fpC = "sha256:ccccccccccccccccccccccccccccccccccccccccccc"
)

func newTestClientStore(t *testing.T) *ClientStore {
	t.Helper()
	store, err := NewClientStore(t.TempDir())
	require.NoError(t, err)
	return store
}

func TestClientStorePairAndRevoke(t *testing.T) {
	dir := t.TempDir()
	store, err := NewClientStore(dir)
	require.NoError(t, err)

	require.False(t, store.IsPaired(fpA))
	require.NoError(t, store.Pair(fpA, "MacBook-Pro"))
	require.True(t, store.IsPaired(fpA))

	list := store.List()
	require.Len(t, list, 1)
	require.Equal(t, "MacBook-Pro", list[0].Name)
	require.False(t, list[0].PairedAt.IsZero())

	removed, err := store.Revoke(fpA)
	require.NoError(t, err)
	require.True(t, removed)
	require.False(t, store.IsPaired(fpA))

	removed, err = store.Revoke(fpA)
	require.NoError(t, err)
	require.False(t, removed)

	// Persisted: a new process sees the same (empty) whitelist.
	reloaded, err := NewClientStore(dir)
	require.NoError(t, err)
	require.False(t, reloaded.IsPaired(fpA))
}

func TestClientStorePairReplaceIsAtomic(t *testing.T) {
	store := newTestClientStore(t)
	require.NoError(t, store.Pair(fpA, "laptop"))
	pairedAt := store.List()[0].PairedAt

	require.NoError(t, store.PairReplace(fpB, "", fpA))

	list := store.List()
	require.Len(t, list, 1, "old fingerprint must be gone, no overlap window")
	require.Equal(t, fpB, list[0].Fingerprint)
	require.Equal(t, "laptop", list[0].Name, "name is inherited")
	require.WithinDuration(t, pairedAt, list[0].PairedAt, time.Second, "paired_at is inherited")
	require.False(t, store.IsPaired(fpA))
	require.True(t, store.IsPaired(fpB))
}

func TestClientStorePairReplaceUnknownOld(t *testing.T) {
	store := newTestClientStore(t)
	require.NoError(t, store.PairReplace(fpB, "new-name", fpA))
	require.True(t, store.IsPaired(fpB))
	list := store.List()
	require.Len(t, list, 1)
	require.Equal(t, "new-name", list[0].Name)
}

func TestClientStorePendingDedupAndCap(t *testing.T) {
	store := newTestClientStore(t)
	store.RecordPending(fpA, "192.168.1.30:51234")
	store.RecordPending(fpA, "192.168.1.30:51235")

	pending := store.Pending()
	require.Len(t, pending, 1, "same fingerprint must not add a second entry")
	require.Equal(t, 2, pending[0].Attempts)
	require.Equal(t, "192.168.1.30:51235", pending[0].LastAddr)

	for i := 0; i < pendingMax+20; i++ {
		fp := "sha256:" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + "0000000000000000000000000000000000000000"
		store.RecordPending(fp, "")
	}
	require.LessOrEqual(t, len(store.Pending()), pendingMax)
}

func TestClientStorePendingTTL(t *testing.T) {
	store := newTestClientStore(t)
	fakeNow := time.Now()
	store.now = func() time.Time { return fakeNow }
	store.RecordPending(fpA, "")
	require.Len(t, store.Pending(), 1)

	fakeNow = fakeNow.Add(pendingTTL + time.Minute)
	require.Empty(t, store.Pending(), "entries older than the TTL are pruned")
}

func TestClientStoreApprovalClearsPending(t *testing.T) {
	store := newTestClientStore(t)
	store.RecordPending(fpA, "")
	require.Len(t, store.Pending(), 1)

	require.NoError(t, store.Pair(fpA, "laptop"))
	require.Empty(t, store.Pending())
}

func TestClientStoreTouchThrottled(t *testing.T) {
	store := newTestClientStore(t)
	require.NoError(t, store.Pair(fpA, "laptop"))

	fakeNow := time.Now()
	store.now = func() time.Time { return fakeNow }
	store.Touch(fpA, "10.0.0.1:1")
	first := store.List()[0].LastSeen
	require.False(t, first.IsZero())

	fakeNow = fakeNow.Add(lastSeenInterval / 2)
	store.Touch(fpA, "10.0.0.2:2")
	require.Equal(t, first, store.List()[0].LastSeen, "second touch within the throttle window is a no-op")
	require.Equal(t, "10.0.0.1:1", store.List()[0].LastAddr)

	fakeNow = fakeNow.Add(lastSeenInterval)
	store.Touch(fpA, "10.0.0.2:2")
	require.Equal(t, "10.0.0.2:2", store.List()[0].LastAddr)
}

func TestClientStorePairWindowAutoApproves(t *testing.T) {
	store := newTestClientStore(t)
	store.OpenWindow(time.Minute, true, true)
	require.True(t, store.WindowOpen())

	require.False(t, store.IsPaired(fpA))
	require.True(t, store.tryPairWindow(fpA, "127.0.0.1:5000"))
	require.True(t, store.IsPaired(fpA), "auto-approved devices are written to the whitelist")
}

func TestClientStorePairWindowPrivateOnlyRejectsPublicPeer(t *testing.T) {
	store := newTestClientStore(t)
	store.OpenWindow(time.Minute, true, true)

	require.False(t, store.tryPairWindow(fpA, "203.0.113.7:5000"))
	require.False(t, store.tryPairWindow(fpA, ""), "an unknown peer address is not private")
	require.False(t, store.IsPaired(fpA))
}

func TestClientStorePairWindowWithoutAutoApproveRejects(t *testing.T) {
	store := newTestClientStore(t)
	store.OpenWindow(time.Minute, false, true)
	require.False(t, store.tryPairWindow(fpA, "127.0.0.1:5000"))
	require.False(t, store.IsPaired(fpA))
}

func TestClientStoreWindowPersistsAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	cli, err := NewClientStore(dir)
	require.NoError(t, err)
	cli.OpenWindow(time.Minute, true, true)

	// The running server loads the same directory and must see the window
	// opened by the CLI process.
	srv, err := NewClientStore(dir)
	require.NoError(t, err)
	require.True(t, srv.WindowOpen())

	require.NoError(t, cli.CloseWindow())
	require.False(t, srv.WindowOpen(), "closing the window in another process takes effect")
}

func TestClientStoreFilesArePrivate(t *testing.T) {
	dir := t.TempDir()
	store, err := NewClientStore(dir)
	require.NoError(t, err)
	require.NoError(t, store.Pair(fpA, "laptop"))

	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, ClientsFile))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestClientStoreConcurrentWrites(t *testing.T) {
	store := newTestClientStore(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = store.Pair("sha256:"+string(rune('a'+i%26))+"000000000000000000000000000000000000000000", "")
		}(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = store.List()
		}()
	}
	wg.Wait()
	// The file must still parse after concurrent writers.
	reloaded, err := NewClientStore(store.dir)
	require.NoError(t, err)
	require.NotNil(t, reloaded.List())
}

func TestClientStoreWatchReportsRevocations(t *testing.T) {
	dir := t.TempDir()
	serverStore, err := NewClientStore(dir)
	require.NoError(t, err)
	require.NoError(t, serverStore.Pair(fpA, "laptop"))
	require.NoError(t, serverStore.Pair(fpB, "desktop"))

	// A separate process (the CLI) revokes one device.
	cli, err := NewClientStore(dir)
	require.NoError(t, err)
	_, err = cli.Revoke(fpA)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	revoked := make(chan string, 4)
	go serverStore.Watch(ctx, 50*time.Millisecond, func(fp string) { revoked <- fp })

	select {
	case fp := <-revoked:
		require.Equal(t, fpA, fp)
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not report the revoked fingerprint")
	}
}

func TestFormatClients(t *testing.T) {
	require.Equal(t, "no paired devices", FormatClients(nil))
	out := FormatClients([]ClientRecord{{Fingerprint: fpA, Name: "laptop", PairedAt: time.Unix(0, 0)}})
	require.Contains(t, out, fpA)
	require.Contains(t, out, "laptop")
}
