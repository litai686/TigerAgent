package backend

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/skills"
)

// GlobalSkillRoots returns the server-side global skill directories, with the
// first entry being the install target (the rest are compatibility dirs the
// scan also reads, matching config.GlobalSkillsDirs).
func GlobalSkillRoots() ([]string, error) {
	dirs := config.GlobalSkillsDirs()
	if len(dirs) == 0 {
		return nil, fmt.Errorf("无法确定全局技能目录")
	}
	return dirs, nil
}

// skillRoots resolves the install target and the directories to scan for a
// scope. "project" requires a live workspace because the path belongs to the
// server host.
func (b *Backend) skillRoots(workspaceID, scope string) (string, []string, error) {
	switch scope {
	case "", "global":
		dirs, err := GlobalSkillRoots()
		if err != nil {
			return "", nil, err
		}
		return dirs[0], dirs, nil
	case "project":
		if workspaceID == "" {
			return "", nil, fmt.Errorf("安装到项目需要指定 workspace_id")
		}
		ws, err := b.GetWorkspace(workspaceID)
		if err != nil {
			return "", nil, err
		}
		root := filepath.Join(ws.Cfg.WorkingDir(), ".agents", "skills")
		return root, []string{root}, nil
	default:
		return "", nil, fmt.Errorf("%w: 无效的安装位置 %q（global / project）", ErrSettingsInvalid, scope)
	}
}

// InstallSkillFromURL downloads and installs a skill package on the server.
// expectedName is the store's skill name (empty for local uploads).
func (b *Backend) InstallSkillFromURL(ctx context.Context, workspaceID, scope, rawURL, expectedName string, overwrite bool) (string, string, error) {
	installRoot, _, err := b.skillRoots(workspaceID, scope)
	if err != nil {
		return "", "", err
	}
	dir, name, err := skills.InstallFromURL(ctx, rawURL, installRoot, expectedName, overwrite)
	if err != nil {
		return "", "", err
	}
	b.reloadSkillsQuietly(workspaceID)
	return dir, name, nil
}

// InstallSkillFromZipData installs a skill package uploaded by the desktop.
func (b *Backend) InstallSkillFromZipData(ctx context.Context, workspaceID, scope string, data []byte, overwrite bool) (string, string, error) {
	installRoot, _, err := b.skillRoots(workspaceID, scope)
	if err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp("", "tigeragent-skill-upload-*.zip")
	if err != nil {
		return "", "", fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", "", fmt.Errorf("写入临时文件失败: %w", err)
	}
	tmp.Close()

	dir, name, err := skills.InstallZip(tmpPath, installRoot, "", overwrite)
	if err != nil {
		return "", "", err
	}
	b.reloadSkillsQuietly(workspaceID)
	return dir, name, nil
}

// ValidateSkillZipData runs the skill package rules without installing, so the
// desktop can validate an upload before asking where to put it.
func (b *Backend) ValidateSkillZipData(data []byte) (string, error) {
	tmp, err := os.CreateTemp("", "tigeragent-skill-validate-*.zip")
	if err != nil {
		return "", fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", fmt.Errorf("写入临时文件失败: %w", err)
	}
	tmp.Close()
	pack, err := skills.ValidateZip(tmpPath)
	if err != nil {
		return "", err
	}
	return pack.Name, nil
}

// UninstallSkill removes a skill from the server-side roots.
func (b *Backend) UninstallSkill(workspaceID, scope, name string) error {
	_, roots, err := b.skillRoots(workspaceID, scope)
	if err != nil {
		return err
	}
	removed, err := skills.Uninstall(roots, name)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("未找到技能「%s」", name)
	}
	b.reloadSkillsQuietly(workspaceID)
	return nil
}

// ListInstalledSkills scans the server-side skill directories. scope may be
// "global", "project" or empty (both).
func (b *Backend) ListInstalledSkills(workspaceID, scope string) ([]skills.InstalledSkill, error) {
	out := []skills.InstalledSkill{}
	switch scope {
	case "global":
		_, roots, err := b.skillRoots(workspaceID, "global")
		if err != nil {
			return nil, err
		}
		out = append(out, skills.ScanRoots(roots, "user")...)
	case "project":
		_, roots, err := b.skillRoots(workspaceID, "project")
		if err != nil {
			return nil, err
		}
		out = append(out, skills.ScanRoots(roots, "project")...)
	case "":
		_, roots, err := b.skillRoots(workspaceID, "global")
		if err != nil {
			return nil, err
		}
		out = append(out, skills.ScanRoots(roots, "user")...)
		if workspaceID != "" {
			if _, projectRoots, err := b.skillRoots(workspaceID, "project"); err == nil {
				out = append(out, skills.ScanRoots(projectRoots, "project")...)
			}
		}
	default:
		return nil, fmt.Errorf("%w: 无效的安装位置 %q（global / project）", ErrSettingsInvalid, scope)
	}
	return out, nil
}

// reloadSkillsQuietly refreshes the workspace skill catalog; a failure only
// means the list lags until the next reload, so it must not fail the install.
func (b *Backend) reloadSkillsQuietly(workspaceID string) {
	if workspaceID == "" {
		return
	}
	_ = b.ReloadSkills(workspaceID)
}
