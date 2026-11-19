package backend

import (
	"context"
	"errors"

	"github.com/tigerAgent/tigerAgent/internal/lsp/managed"
)

// LSPManagedManager returns the process-wide managed LSP manager. When a
// workspace is supplied its configured install directory is used.
func (b *Backend) LSPManagedManager(workspaceID string) (*managed.Manager, error) {
	b.startLSPJobForwarding()
	if workspaceID != "" {
		ws, err := b.GetWorkspace(workspaceID)
		if err != nil {
			return nil, err
		}
		if ws.LSPManager != nil {
			if mgr := ws.LSPManager.ManagedManager(); mgr != nil {
				return mgr, nil
			}
		}
	}
	root := ""
	if b.cfg != nil && b.cfg.Config() != nil {
		root = b.cfg.Config().LSPInstallDir
	}
	return managed.Default(root), nil
}

// LSPManagedCatalog returns the curated catalog with local install state.
func (b *Backend) LSPManagedCatalog(workspaceID string) ([]managed.CatalogEntry, error) {
	mgr, err := b.LSPManagedManager(workspaceID)
	if err != nil {
		return nil, err
	}
	return mgr.CatalogEntries(), nil
}

// LSPManagedDoctor returns environment diagnostics for managed LSP installs.
func (b *Backend) LSPManagedDoctor(ctx context.Context, workspaceID string) (managed.DoctorReport, error) {
	mgr, err := b.LSPManagedManager(workspaceID)
	if err != nil {
		return managed.DoctorReport{}, err
	}
	return mgr.Doctor(ctx), nil
}

// LSPManagedInstall previews or starts a managed server install.
func (b *Backend) LSPManagedInstall(ctx context.Context, workspaceID string, req managed.InstallRequest) (*managed.Plan, *managed.JobInfo, error) {
	mgr, err := b.LSPManagedManager(workspaceID)
	if err != nil {
		return nil, nil, err
	}
	if b.LSPManagedPolicy(workspaceID) == "off" {
		return nil, nil, managed.ErrManagedRuntimeDisabled
	}
	if req.Name == "" {
		return nil, nil, errors.New("name is required")
	}
	return mgr.Install(ctx, req)
}

// LSPManagedFix previews or starts a managed repair action.
func (b *Backend) LSPManagedFix(ctx context.Context, workspaceID string, req managed.FixRequest) (*managed.Plan, *managed.JobInfo, error) {
	mgr, err := b.LSPManagedManager(workspaceID)
	if err != nil {
		return nil, nil, err
	}
	if b.LSPManagedPolicy(workspaceID) == "off" {
		return nil, nil, managed.ErrManagedRuntimeDisabled
	}
	return mgr.Fix(ctx, req)
}

// LSPManagedUninstall previews or starts removal of a managed server version.
func (b *Backend) LSPManagedUninstall(ctx context.Context, workspaceID string, req managed.UninstallRequest) (*managed.Plan, *managed.JobInfo, error) {
	mgr, err := b.LSPManagedManager(workspaceID)
	if err != nil {
		return nil, nil, err
	}
	return mgr.Uninstall(ctx, req)
}

// LSPManagedJobs lists managed install jobs.
func (b *Backend) LSPManagedJobs(workspaceID string) ([]managed.JobInfo, error) {
	mgr, err := b.LSPManagedManager(workspaceID)
	if err != nil {
		return nil, err
	}
	return mgr.Jobs(), nil
}

// LSPManagedJob returns one managed install job.
func (b *Backend) LSPManagedJob(workspaceID, id string) (managed.JobInfo, error) {
	mgr, err := b.LSPManagedManager(workspaceID)
	if err != nil {
		return managed.JobInfo{}, err
	}
	job, ok := mgr.Job(id)
	if !ok {
		return managed.JobInfo{}, ErrLSPClientNotFound
	}
	return job, nil
}

// LSPManagedCancelJob cancels a running managed install job.
func (b *Backend) LSPManagedCancelJob(workspaceID, id string) (bool, error) {
	mgr, err := b.LSPManagedManager(workspaceID)
	if err != nil {
		return false, err
	}
	return mgr.CancelJob(id), nil
}

// LSPStartByName starts one LSP server selected by name.
func (b *Backend) LSPStartByName(ctx context.Context, workspaceID, name string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}
	return ws.LSPManager.StartByName(ctx, name)
}

// LSPRestartByName restarts one LSP server selected by name.
func (b *Backend) LSPRestartByName(ctx context.Context, workspaceID, name string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}
	return ws.LSPManager.RestartByName(ctx, name)
}

// LSPManagedPolicy returns the configured managed-download policy.
func (b *Backend) LSPManagedPolicy(workspaceID string) string {
	if workspaceID != "" {
		if ws, err := b.GetWorkspace(workspaceID); err == nil && ws.Cfg != nil && ws.Cfg.Config().Options != nil {
			if policy := ws.Cfg.Config().Options.LSPManagedRuntime; policy != "" {
				return policy
			}
		}
	}
	if b.cfg != nil && b.cfg.Config() != nil && b.cfg.Config().Options != nil {
		if policy := b.cfg.Config().Options.LSPManagedRuntime; policy != "" {
			return policy
		}
	}
	return "ask"
}
