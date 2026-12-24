package backend

import (
	"context"
	"log/slog"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/browser"
)

const (
	DefaultLeaseTTL             = 45 * time.Second
	MaxLeaseTTL                 = 120 * time.Second
	DefaultLeaseCleanupInterval = time.Second
)

func (b *Backend) AcquireLease(clientID string, ttl time.Duration) (time.Time, error) {
	if _, err := validateClientID(clientID); err != nil {
		return time.Time{}, err
	}
	if ttl <= 0 {
		ttl = DefaultLeaseTTL
	}
	if ttl > MaxLeaseTTL {
		ttl = MaxLeaseTTL
	}
	expiresAt := time.Now().Add(ttl)
	b.mu.Lock()
	if b.closing {
		b.mu.Unlock()
		return time.Time{}, ErrServerShuttingDown
	}
	if b.leases == nil {
		b.leases = make(map[string]time.Time)
	}
	b.leases[clientID] = expiresAt
	b.mu.Unlock()
	b.startLeaseCleanup()
	return expiresAt, nil
}

func (b *Backend) startLeaseCleanup() {
	if b.shutdownFn == nil {
		return
	}
	b.leaseCleanupOnce.Do(func() {
		go b.leaseCleanupLoop(b.ctx)
	})
}

func (b *Backend) ReleaseLease(clientID string) error {
	if _, err := validateClientID(clientID); err != nil {
		return err
	}
	b.mu.Lock()
	delete(b.leases, clientID)
	b.mu.Unlock()
	b.maybeShutdownIfNoWorkspacesAndNoLeases()
	return nil
}

func (b *Backend) LeaseCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneExpiredLeasesLocked(time.Now())
	return len(b.leases)
}

func (b *Backend) pruneExpiredLeasesLocked(now time.Time) bool {
	changed := false
	for id, expiresAt := range b.leases {
		if !expiresAt.After(now) {
			delete(b.leases, id)
			changed = true
		}
	}
	return changed
}

// maybeShutdownIfNoWorkspacesAndNoLeases shuts the server down when it has no
// live workspaces, no pending creates and no active client leases. It is a
// no-op when no shutdownFn is installed (unit tests without a server) or when
// the shutdown decision was already latched.
func (b *Backend) maybeShutdownIfNoWorkspacesAndNoLeases() {
	b.mu.Lock()
	if b.shutdownFn == nil || b.closing || !b.autoExitOnIdle {
		b.mu.Unlock()
		return
	}
	b.pruneExpiredLeasesLocked(time.Now())
	if b.workspaces.Len() != 0 || b.pending != 0 || len(b.leases) != 0 {
		b.mu.Unlock()
		return
	}
	b.closing = true
	fn := b.shutdownFn
	b.mu.Unlock()

	slog.Info("No workspaces or client leases remain, shutting down server...")
	browser.Default().CloseAll()
	fn()
}

func (b *Backend) leaseCleanupLoop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	ticker := time.NewTicker(DefaultLeaseCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.mu.Lock()
			changed := b.pruneExpiredLeasesLocked(time.Now())
			b.mu.Unlock()
			if changed {
				b.maybeShutdownIfNoWorkspacesAndNoLeases()
			}
		}
	}
}
