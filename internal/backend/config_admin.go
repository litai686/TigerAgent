package backend

import (
	"context"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

func (b *Backend) ReloadAllWorkspaces(ctx context.Context) []string {
	var failed []string
	for _, ws := range b.workspaces.Seq2() {
		if ws == nil || ws.Cfg == nil {
			continue
		}
		if err := ws.Cfg.ReloadFromDisk(ctx); err != nil {
			failed = append(failed, ws.ID)
			continue
		}
		publishConfigChanged(ws)
	}
	return failed
}

func configAdminError(message string) error {
	return &config.AdminError{Status: 500, Code: "config:write_failed", Message: message}
}
