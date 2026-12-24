package backend

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

// SettingsApplyResult is the outcome of applying a PATCH /v1/settings patch.
type SettingsApplyResult struct {
	Revision     uint64
	Changed      bool
	ReloadErrors []string
}

// ApplyDesktopConfigPatch applies a partial desktop config update and
// reloads every live workspace. Shared by PATCH /v1/config/desktop and the
// /v1/settings facade.
func (b *Backend) ApplyDesktopConfigPatch(ctx context.Context, patch config.DesktopPatch) (bool, []string, error) {
	if b.cfg == nil {
		return false, nil, configAdminError("config store is not initialized")
	}
	changed, err := b.cfg.ApplyDesktopPatch(patch)
	if err != nil {
		return false, nil, err
	}
	if !changed {
		return false, nil, nil
	}
	return true, b.ReloadAllWorkspaces(ctx), nil
}

// ApplyBrowserConfigPatch applies a partial browser config update, reloads
// every live workspace and rebuilds agents when browser.enabled flips.
func (b *Backend) ApplyBrowserConfigPatch(ctx context.Context, patch config.BrowserPatch) (bool, []string, error) {
	if b.cfg == nil {
		return false, nil, configAdminError("config store is not initialized")
	}
	wasEnabled := b.cfg.ReadBrowserConfig().Browser.Enabled
	changed, err := b.cfg.ApplyBrowserPatch(patch)
	if err != nil {
		return false, nil, err
	}
	if !changed {
		return false, nil, nil
	}
	reloadErrors := b.ReloadAllWorkspaces(ctx)
	if patch.Enabled != nil && *patch.Enabled != wasEnabled {
		reloadErrors = append(reloadErrors, b.rebuildAgents(ctx)...)
	}
	return true, reloadErrors, nil
}

func (b *Backend) ApplyLocalProviderPatch(ctx context.Context, patch config.LocalProviderPatch) (bool, []string, error) {
	if b.cfg == nil {
		return false, nil, configAdminError("config store is not initialized")
	}
	changed, err := b.cfg.ApplyDesktopPatch(config.DesktopPatch{LocalProvider: &patch})
	if err != nil {
		return false, nil, err
	}
	if !changed {
		return false, nil, nil
	}
	return true, b.ReloadAllWorkspaces(ctx), nil
}

func (b *Backend) ApplyPreferredModel(ctx context.Context, model config.SelectedModel) (bool, []string, error) {
	if b.cfg == nil {
		return false, nil, configAdminError("config store is not initialized")
	}
	if strings.TrimSpace(model.Provider) == "" || strings.TrimSpace(model.Model) == "" {
		return false, nil, &config.AdminError{Status: http.StatusBadRequest, Code: "config:invalid_model", Message: "provider/model 不能为空"}
	}
	var current config.SelectedModel
	if cfg := b.cfg.Config(); cfg != nil {
		current = cfg.ActiveModel
	}
	changed := !reflect.DeepEqual(current, model)
	if changed {
		if err := b.cfg.UpdatePreferredModel(config.ScopeGlobal, model); err != nil {
			return false, nil, err
		}
	}
	reloadErrors := b.ReloadAllWorkspaces(ctx)
	if changed {
		reloadErrors = append(reloadErrors, b.updateAgentModels(ctx)...)
	}
	return changed, reloadErrors, nil
}

func (b *Backend) updateAgentModels(ctx context.Context) []string {
	var errs []string
	for _, ws := range b.workspaces.Seq2() {
		if ws == nil || ws.App == nil || ws.AgentCoordinator == nil {
			continue
		}
		if err := b.UpdateAgent(ctx, ws.ID); err != nil {
			errs = append(errs, ws.ID+": "+err.Error())
			slog.Warn("config: failed to refresh agent model", "workspace", ws.ID, "error", err)
		}
	}
	return errs
}

func (b *Backend) UpdateGlobalPreferredModel(ctx context.Context, model config.SelectedModel) (bool, uint64, error) {
	changed, failed, err := b.ApplyPreferredModel(ctx, model)
	if err != nil {
		rev := uint64(0)
		if b.cfg != nil {
			rev = b.cfg.Revision()
		}
		return false, rev, err
	}
	if len(failed) > 0 {
		return changed, b.cfg.Revision(), &config.AdminError{
			Status:  http.StatusInternalServerError,
			Code:    "config:reload_failed",
			Message: fmt.Sprintf("配置已写入，但以下工作区重载失败: %s", strings.Join(failed, ", ")),
		}
	}
	return changed, b.cfg.Revision(), nil
}

func (b *Backend) ApplySettingsPatch(ctx context.Context, patch config.SettingsPatch) (SettingsApplyResult, error) {
	if b.cfg == nil {
		return SettingsApplyResult{}, configAdminError("config store is not initialized")
	}
	modelUpdate, err := b.cfg.ValidateSettingsPatch(patch)
	if err != nil {
		return SettingsApplyResult{Revision: b.cfg.Revision()}, err
	}

	wasBrowserEnabled := false
	if view, viewErr := b.cfg.ReadDesktopSettingsView(); viewErr == nil {
		wasBrowserEnabled = view.Agent.BrowserEnabled
	}

	var changed bool
	reloadErrors := []string{}
	if modelUpdate != nil {
		var modelChanged bool
		var modelErr error
		if modelUpdate.Reset {
			modelChanged, modelErr = b.cfg.ResetGlobalModel()
			if modelErr == nil && modelChanged {
				reloadErrors = append(reloadErrors, b.ReloadAllWorkspaces(ctx)...)
				reloadErrors = append(reloadErrors, b.updateAgentModels(ctx)...)
			}
		} else {
			modelChanged, reloadErrors, modelErr = b.ApplyPreferredModel(ctx, modelUpdate.Model)
		}
		if modelErr != nil {
			return SettingsApplyResult{Revision: b.cfg.Revision(), Changed: changed, ReloadErrors: reloadErrors}, modelErr
		}
		changed = changed || modelChanged
	}

	desktopChanged, err := b.cfg.ApplySettingsPatch(patch)
	if err != nil {
		return SettingsApplyResult{Revision: b.cfg.Revision(), Changed: changed, ReloadErrors: reloadErrors}, err
	}
	if desktopChanged {
		changed = true
		reloadErrors = append(reloadErrors, b.ReloadAllWorkspaces(ctx)...)
		if patch.Agent != nil {
			targetBrowser := wasBrowserEnabled
			browserChanged := false
			if patch.Agent.Reset {
				targetBrowser = false
				browserChanged = targetBrowser != wasBrowserEnabled
			} else if patch.Agent.BrowserEnabled.Present {
				if patch.Agent.BrowserEnabled.Null {
					targetBrowser = false
				} else {
					targetBrowser = patch.Agent.BrowserEnabled.Value
				}
				browserChanged = targetBrowser != wasBrowserEnabled
			}
			if browserChanged {
				reloadErrors = append(reloadErrors, b.rebuildAgents(ctx)...)
			}
		}
	}
	return SettingsApplyResult{Revision: b.cfg.Revision(), Changed: changed, ReloadErrors: reloadErrors}, nil
}

func (b *Backend) ImportLegacyDesktopSettings(ctx context.Context, source string, legacy map[string]any) (config.SettingsImportResult, error) {
	if b.cfg == nil {
		return config.SettingsImportResult{}, configAdminError("config store is not initialized")
	}
	result, err := b.cfg.ImportLegacyDesktopSettings(source, legacy)
	if err != nil {
		return result, err
	}
	if result.Changed {
		_ = b.ReloadAllWorkspaces(ctx)
		_ = b.rebuildAgents(ctx)
	}
	return result, nil
}

func (b *Backend) rebuildAgents(ctx context.Context) []string {
	var errs []string
	for _, ws := range b.ListWorkspaces() {
		if err := b.UpdateAgent(ctx, ws.ID); err != nil {
			errs = append(errs, ws.ID+": "+err.Error())
			slog.Warn("config: failed to rebuild agent tools", "workspace", ws.ID, "error", err)
		}
	}
	return errs
}
