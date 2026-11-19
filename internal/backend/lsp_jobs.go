package backend

import (
	"sync"

	"github.com/tigerAgent/tigerAgent/internal/lsp/managed"
)

var lspJobForwarders sync.Map

// startLSPJobForwarding subscribes once per Backend and fans managed install
// jobs out to every live workspace. Workspaces without an App are skipped.
func (b *Backend) startLSPJobForwarding() {
	if _, loaded := lspJobForwarders.LoadOrStore(b, struct{}{}); loaded {
		return
	}
	go func() {
		ch, cancel := managed.Subscribe()
		defer cancel()
		for {
			select {
			case <-b.ctx.Done():
				return
			case info, ok := <-ch:
				if !ok {
					return
				}
				for _, ws := range b.workspaces.Seq2() {
					if ws.App != nil {
						ws.App.PublishLSPJobEvent(info)
					}
				}
			}
		}
	}()
}
