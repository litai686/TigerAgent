package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// ClientsFile is the paired-device whitelist inside the TLS dir.
	ClientsFile = "clients.json"
	// PendingFile records unpaired fingerprints that tried to connect.
	PendingFile = "pending.json"
	// PairWindowFile carries a pairing window opened by another process
	// (`tigerAgent pair --window`), so the running server can honour it.
	PairWindowFile = "pair_window.json"

	// pendingTTL bounds how long an unapproved fingerprint is remembered.
	pendingTTL = 24 * time.Hour
	// pendingMax caps the pending list so a scanner cannot grow the file
	// without bound. Newest entries win.
	pendingMax = 100
	// lastSeenInterval throttles last_seen/last_addr writes to one per
	// device per interval.
	lastSeenInterval = time.Minute
	// pendingWriteInterval throttles pending.json writes to one per
	// fingerprint per interval. Handshake rejections arrive from
	// unauthenticated peers, so an unthrottled write per attempt would let
	// anyone turn connection attempts into fsync'd disk writes.
	pendingWriteInterval = time.Minute
)

// ClientRecord is one paired device. The fingerprint is the trust anchor:
// there are no shared secrets, and the certificate itself is never trusted
// for anything but proving possession of the key.
type ClientRecord struct {
	Fingerprint string    `json:"fingerprint"`
	Name        string    `json:"name,omitempty"`
	PairedAt    time.Time `json:"paired_at"`
	LastSeen    time.Time `json:"last_seen,omitempty"`
	LastAddr    string    `json:"last_addr,omitempty"`
}

// PendingRecord is an unpaired device that attempted a handshake.
type PendingRecord struct {
	Fingerprint string    `json:"fingerprint"`
	FirstSeen   time.Time `json:"first_seen"`
	LastSeen    time.Time `json:"last_seen"`
	LastAddr    string    `json:"last_addr,omitempty"`
	Attempts    int       `json:"attempts"`
}

type clientsFile struct {
	Version int            `json:"version"`
	Clients []ClientRecord `json:"clients"`
}

type pendingFile struct {
	Version int             `json:"version"`
	Pending []PendingRecord `json:"pending"`
}

// ClientStore is the paired-device whitelist plus the pending list. It is
// file-backed so `tigerAgent clients` / `tigerAgent pair` can be pure local
// commands operating on the same files as the running server.
type ClientStore struct {
	dir string
	now func() time.Time

	mu      sync.Mutex
	clients []ClientRecord
	pending []PendingRecord
	// lastSeenAt throttles disk writes per fingerprint.
	lastSeenAt map[string]time.Time
	// pendingAt throttles pending.json writes per fingerprint.
	pendingAt map[string]time.Time

	windowUntil     time.Time
	windowApprovals bool
	windowPrivate   bool
	windowMTime     time.Time

	// listFingerprints and file mtime let a running server notice that
	// another process revoked a device.
	clientsMTime time.Time
}

// NewClientStore loads (or initializes) the whitelist in dir.
func NewClientStore(dir string) (*ClientStore, error) {
	cs := &ClientStore{
		dir:        dir,
		now:        time.Now,
		lastSeenAt: map[string]time.Time{},
		pendingAt:  map[string]time.Time{},
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create tls dir: %w", err)
	}
	if err := cs.load(); err != nil {
		return nil, err
	}
	return cs, nil
}

func (cs *ClientStore) clientsPath() string { return filepath.Join(cs.dir, ClientsFile) }
func (cs *ClientStore) pendingPath() string { return filepath.Join(cs.dir, PendingFile) }
func (cs *ClientStore) windowPath() string  { return filepath.Join(cs.dir, PairWindowFile) }

type pairWindowFile struct {
	Until       time.Time `json:"until"`
	AutoApprove bool      `json:"auto_approve"`
	PrivateOnly bool      `json:"private_only"`
}

func (cs *ClientStore) load() error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if err := cs.loadClientsLocked(); err != nil {
		return err
	}
	return cs.loadPendingLocked()
}

func (cs *ClientStore) loadClientsLocked() error {
	raw, err := os.ReadFile(cs.clientsPath())
	if errors.Is(err, os.ErrNotExist) {
		cs.clients = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", ClientsFile, err)
	}
	var f clientsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("parse %s: %w", ClientsFile, err)
	}
	cs.clients = f.Clients
	if info, statErr := os.Stat(cs.clientsPath()); statErr == nil {
		cs.clientsMTime = info.ModTime()
	}
	return nil
}

func (cs *ClientStore) loadPendingLocked() error {
	raw, err := os.ReadFile(cs.pendingPath())
	if errors.Is(err, os.ErrNotExist) {
		cs.pending = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", PendingFile, err)
	}
	var f pendingFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("parse %s: %w", PendingFile, err)
	}
	cs.pending = f.Pending
	return nil
}

// IsPaired reports whether fp is in the whitelist.
func (cs *ClientStore) IsPaired(fp string) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for _, c := range cs.clients {
		if c.Fingerprint == fp {
			return true
		}
	}
	return false
}

// List returns a copy of the paired devices.
func (cs *ClientStore) List() []ClientRecord {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	out := make([]ClientRecord, len(cs.clients))
	copy(out, cs.clients)
	return out
}

// Pending returns a copy of the pending devices, newest first.
func (cs *ClientStore) Pending() []PendingRecord {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.prunePendingLocked()
	out := make([]PendingRecord, len(cs.pending))
	copy(out, cs.pending)
	return out
}

// Pair adds (or renames) a device. Adding an already-paired fingerprint is a
// no-op that refreshes the name.
func (cs *ClientStore) Pair(fp, name string) error {
	fp, err := ParseFingerprint(fp)
	if err != nil {
		return err
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if err := cs.reloadIfChangedLocked(); err != nil {
		return err
	}
	now := cs.now()
	for i := range cs.clients {
		if cs.clients[i].Fingerprint == fp {
			if name != "" {
				cs.clients[i].Name = name
			}
			cs.removePendingLocked(fp)
			return cs.saveClientsLocked()
		}
	}
	cs.clients = append(cs.clients, ClientRecord{
		Fingerprint: fp,
		Name:        name,
		PairedAt:    now,
	})
	cs.removePendingLocked(fp)
	return cs.saveClientsLocked()
}

// PairReplace atomically adds fp and removes old, inheriting the name and
// paired_at timestamp when the caller does not supply a name. There is no
// window where both fingerprints are valid.
func (cs *ClientStore) PairReplace(fp, name, old string) error {
	fp, err := ParseFingerprint(fp)
	if err != nil {
		return err
	}
	old, err = ParseFingerprint(old)
	if err != nil {
		return err
	}
	if fp == old {
		return cs.Pair(fp, name)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if err := cs.reloadIfChangedLocked(); err != nil {
		return err
	}
	var inherited ClientRecord
	found := false
	for _, c := range cs.clients {
		if c.Fingerprint == old {
			inherited = c
			found = true
			break
		}
	}
	kept := cs.clients[:0]
	for _, c := range cs.clients {
		if c.Fingerprint == old || c.Fingerprint == fp {
			continue
		}
		kept = append(kept, c)
	}
	cs.clients = kept
	if name == "" && found {
		name = inherited.Name
	}
	pairedAt := cs.now()
	if found && !inherited.PairedAt.IsZero() {
		pairedAt = inherited.PairedAt
	}
	cs.clients = append(cs.clients, ClientRecord{
		Fingerprint: fp,
		Name:        name,
		PairedAt:    pairedAt,
	})
	cs.removePendingLocked(fp)
	return cs.saveClientsLocked()
}

// Revoke removes fp from the whitelist. It reports whether anything changed.
func (cs *ClientStore) Revoke(fp string) (bool, error) {
	fp, err := ParseFingerprint(fp)
	if err != nil {
		return false, err
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if err := cs.reloadIfChangedLocked(); err != nil {
		return false, err
	}
	kept := cs.clients[:0]
	removed := false
	for _, c := range cs.clients {
		if c.Fingerprint == fp {
			removed = true
			continue
		}
		kept = append(kept, c)
	}
	cs.clients = kept
	if removed {
		if err := cs.saveClientsLocked(); err != nil {
			return false, err
		}
	}
	return removed, nil
}

// RecordPending remembers an unpaired fingerprint so an operator can see it
// with `tigerAgent clients` and approve it.
func (cs *ClientStore) RecordPending(fp, addr string) {
	fp, err := ParseFingerprint(fp)
	if err != nil {
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	now := cs.now()
	for i := range cs.pending {
		if cs.pending[i].Fingerprint == fp {
			cs.pending[i].LastSeen = now
			cs.pending[i].Attempts++
			if addr != "" {
				cs.pending[i].LastAddr = addr
			}
			cs.prunePendingLocked()
			// Attempts are counted in memory on every handshake; the file is
			// only rewritten once per interval so a scanner cannot force an
			// fsync per connection while holding the store lock.
			if last, ok := cs.pendingAt[fp]; !ok || now.Sub(last) >= pendingWriteInterval {
				cs.pendingAt[fp] = now
				_ = cs.savePendingLocked()
			}
			return
		}
	}
	cs.pending = append(cs.pending, PendingRecord{
		Fingerprint: fp,
		FirstSeen:   now,
		LastSeen:    now,
		LastAddr:    addr,
		Attempts:    1,
	})
	cs.pendingAt[fp] = now
	cs.prunePendingLocked()
	_ = cs.savePendingLocked()
}

// Touch refreshes last_seen/last_addr for a paired device, throttled to one
// write per device per minute.
func (cs *ClientStore) Touch(fp, addr string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	now := cs.now()
	if last, ok := cs.lastSeenAt[fp]; ok && now.Sub(last) < lastSeenInterval {
		return
	}
	for i := range cs.clients {
		if cs.clients[i].Fingerprint != fp {
			continue
		}
		cs.clients[i].LastSeen = now
		if addr != "" {
			cs.clients[i].LastAddr = addr
		}
		cs.lastSeenAt[fp] = now
		_ = cs.saveClientsLocked()
		return
	}
}

// OpenWindow enables a pairing window for d: unknown devices are accepted for
// its duration instead of being rejected. privateOnly restricts the window to
// loopback/private source addresses.
func (cs *ClientStore) OpenWindow(d time.Duration, autoApprove, privateOnly bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.windowUntil = cs.now().Add(d)
	cs.windowApprovals = autoApprove
	cs.windowPrivate = privateOnly
	_ = writeJSONAtomic(cs.windowPath(), pairWindowFile{
		Until:       cs.windowUntil,
		AutoApprove: autoApprove,
		PrivateOnly: privateOnly,
	})
	if info, err := os.Stat(cs.windowPath()); err == nil {
		cs.windowMTime = info.ModTime()
	}
}

// CloseWindow removes the persisted pairing window.
func (cs *ClientStore) CloseWindow() error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.windowUntil = time.Time{}
	cs.windowApprovals = false
	cs.windowPrivate = false
	if err := os.Remove(cs.windowPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cs.windowMTime = time.Time{}
	return nil
}

// loadWindowLocked picks up a window opened or closed by another process.
func (cs *ClientStore) loadWindowLocked() {
	info, err := os.Stat(cs.windowPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !cs.windowMTime.IsZero() {
			cs.windowUntil = time.Time{}
			cs.windowApprovals = false
			cs.windowPrivate = false
			cs.windowMTime = time.Time{}
		}
		return
	}
	if info.ModTime().Equal(cs.windowMTime) {
		return
	}
	raw, readErr := os.ReadFile(cs.windowPath())
	if readErr != nil {
		return
	}
	var wf pairWindowFile
	if jsonErr := json.Unmarshal(raw, &wf); jsonErr != nil {
		return
	}
	cs.windowUntil = wf.Until
	cs.windowApprovals = wf.AutoApprove
	cs.windowPrivate = wf.PrivateOnly
	cs.windowMTime = info.ModTime()
}

// WindowOpen reports whether a pairing window is currently active.
func (cs *ClientStore) WindowOpen() bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.windowActiveLocked()
}

func (cs *ClientStore) windowActiveLocked() bool {
	cs.loadWindowLocked()
	return !cs.windowUntil.IsZero() && cs.now().Before(cs.windowUntil)
}

// tryPairWindow auto-approves fp when a pairing window is open. remoteAddr is
// the peer address of the handshake being verified; a window opened with
// privateOnly only covers loopback/private sources. It is called from the TLS
// verification path, so it must be cheap and never panic.
func (cs *ClientStore) tryPairWindow(fp, remoteAddr string) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if !cs.windowActiveLocked() || !cs.windowApprovals {
		return false
	}
	if cs.windowPrivate && !isPrivateAddr(remoteAddr) {
		return false
	}
	for _, c := range cs.clients {
		if c.Fingerprint == fp {
			return true
		}
	}
	cs.clients = append(cs.clients, ClientRecord{
		Fingerprint: fp,
		Name:        "auto-approved",
		PairedAt:    cs.now(),
	})
	cs.removePendingLocked(fp)
	if err := cs.saveClientsLocked(); err != nil {
		// A write failure must not grant access we cannot persist.
		cs.clients = cs.clients[:len(cs.clients)-1]
		return false
	}
	return true
}

// isPrivateAddr reports whether the host part of a host:port peer address is a
// loopback, private, or link-local address. Anything unparseable (a named-pipe
// path, a custom net.Conn without RemoteAddr) counts as NOT private, so an
// unknown peer can never widen a pairing window.
func isPrivateAddr(remoteAddr string) bool {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

func (cs *ClientStore) prunePendingLocked() {
	if len(cs.pending) == 0 {
		return
	}
	cutoff := cs.now().Add(-pendingTTL)
	kept := cs.pending[:0]
	for _, p := range cs.pending {
		if p.LastSeen.Before(cutoff) {
			continue
		}
		kept = append(kept, p)
	}
	cs.pending = kept
	if len(cs.pending) > pendingMax {
		cs.pending = cs.pending[len(cs.pending)-pendingMax:]
	}
}

func (cs *ClientStore) removePendingLocked(fp string) {
	kept := cs.pending[:0]
	changed := false
	for _, p := range cs.pending {
		if p.Fingerprint == fp {
			changed = true
			continue
		}
		kept = append(kept, p)
	}
	cs.pending = kept
	if changed {
		_ = cs.savePendingLocked()
	}
}

func (cs *ClientStore) saveClientsLocked() error {
	out := clientsFile{Version: 1, Clients: cs.clients}
	if out.Clients == nil {
		out.Clients = []ClientRecord{}
	}
	if err := writeJSONAtomic(cs.clientsPath(), out); err != nil {
		return err
	}
	if info, err := os.Stat(cs.clientsPath()); err == nil {
		cs.clientsMTime = info.ModTime()
	}
	return nil
}

func (cs *ClientStore) savePendingLocked() error {
	out := pendingFile{Version: 1, Pending: cs.pending}
	if out.Pending == nil {
		out.Pending = []PendingRecord{}
	}
	return writeJSONAtomic(cs.pendingPath(), out)
}

// reloadIfChangedLocked picks up edits made by `tigerAgent pair` while the
// server is running (the CLI is a separate process operating on the same
// files).
func (cs *ClientStore) reloadIfChangedLocked() error {
	info, err := os.Stat(cs.clientsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.ModTime().Equal(cs.clientsMTime) {
		return nil
	}
	return cs.loadClientsLocked()
}

// Watch polls the whitelist and calls onRevoke for every fingerprint that
// disappeared. It lets `tigerAgent pair --revoke --drop-connections` in a
// separate process close connections owned by the running server.
func (cs *ClientStore) Watch(ctx context.Context, interval time.Duration, onRevoke func(fp string)) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	known := map[string]struct{}{}
	cs.mu.Lock()
	for _, c := range cs.clients {
		known[c.Fingerprint] = struct{}{}
	}
	cs.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cs.mu.Lock()
		err := cs.reloadIfChangedLocked()
		current := make(map[string]struct{}, len(cs.clients))
		for _, c := range cs.clients {
			current[c.Fingerprint] = struct{}{}
		}
		cs.mu.Unlock()
		if err != nil {
			continue
		}
		if len(current) == len(known) {
			same := true
			for fp := range known {
				if _, ok := current[fp]; !ok {
					same = false
					break
				}
			}
			if same {
				continue
			}
		}
		for fp := range known {
			if _, ok := current[fp]; !ok {
				onRevoke(fp)
			}
		}
		known = current
	}
}

// writeJSONAtomic writes v to path via a temp file + rename so concurrent
// readers never observe a partial file.
func writeJSONAtomic(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// FormatClients renders the paired list for CLI output.
func FormatClients(list []ClientRecord) string {
	if len(list) == 0 {
		return "no paired devices"
	}
	var b strings.Builder
	for _, c := range list {
		name := c.Name
		if name == "" {
			name = "-"
		}
		last := "-"
		if !c.LastSeen.IsZero() {
			last = c.LastSeen.Format(time.RFC3339)
		}
		fmt.Fprintf(&b, "%s\t%s\tpaired=%s\tlast_seen=%s\taddr=%s\n",
			c.Fingerprint, name, c.PairedAt.Format(time.RFC3339), last, c.LastAddr)
	}
	return b.String()
}
