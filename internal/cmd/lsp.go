package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/spf13/cobra"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/lsp/managed"
)

var lspCmd = &cobra.Command{
	Use:   "lsp",
	Short: "Manage language servers installed by tigerAgent",
}

var lspListCmd = &cobra.Command{
	Use:   "list",
	Short: "List curated and installed language servers",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := lspConfig(cmd)
		if err != nil {
			return err
		}
		entries := managed.Default(cfg.Config().LSPInstallDir).CatalogEntries()
		asJSON, _ := cmd.Flags().GetBool("json")
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(entries)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
		for _, e := range entries {
			installed := "-"
			if e.ActiveVersion != "" {
				installed = e.ActiveVersion
			}
			fmt.Fprintf(os.Stdout, "%-28s %-12s installed=%-10s runtime=%-7s large=%t\n",
				e.Name, e.Version, installed, e.Runtime.Kind, e.Large)
		}
		return nil
	},
}

var lspDoctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Diagnose managed LSP runtimes and install directory",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := lspConfig(cmd)
		if err != nil {
			return err
		}
		report := managed.Default(cfg.Config().LSPInstallDir).Doctor(cmd.Context())
		return json.NewEncoder(os.Stdout).Encode(report)
	},
}

var lspInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install a managed language server",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := lspConfig(cmd)
		if err != nil {
			return err
		}
		name, _ := cmd.Flags().GetString("name")
		version, _ := cmd.Flags().GetString("version")
		yes, _ := cmd.Flags().GetBool("yes")
		wait, _ := cmd.Flags().GetBool("wait")
		if cfg.Config().Options.LSPManagedRuntime == "off" {
			return managed.ErrManagedRuntimeDisabled
		}
		mgr := managed.Default(cfg.Config().LSPInstallDir)
		plan, job, err := mgr.Install(cmd.Context(), managed.InstallRequest{
			Name:    name,
			Version: version,
			Confirm: yes,
		})
		if err != nil {
			return err
		}
		if plan != nil {
			return json.NewEncoder(os.Stdout).Encode(plan)
		}
		if job == nil {
			return nil
		}
		return lspReportJob(cmd.Context(), mgr, *job, wait)
	},
}

var lspRepairCmd = &cobra.Command{
	Use:   "repair",
	Short: "Repair or reinstall a managed language server",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := lspConfig(cmd)
		if err != nil {
			return err
		}
		name, _ := cmd.Flags().GetString("name")
		action, _ := cmd.Flags().GetString("action")
		yes, _ := cmd.Flags().GetBool("yes")
		wait, _ := cmd.Flags().GetBool("wait")
		if cfg.Config().Options.LSPManagedRuntime == "off" {
			return managed.ErrManagedRuntimeDisabled
		}
		mgr := managed.Default(cfg.Config().LSPInstallDir)
		plan, job, err := mgr.Fix(cmd.Context(), managed.FixRequest{
			Name:    name,
			Action:  action,
			Confirm: yes,
		})
		if err != nil {
			return err
		}
		if plan != nil {
			return json.NewEncoder(os.Stdout).Encode(plan)
		}
		if job == nil {
			return nil
		}
		return lspReportJob(cmd.Context(), mgr, *job, wait)
	},
}

var lspUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Uninstall a managed language server version",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := lspConfig(cmd)
		if err != nil {
			return err
		}
		name, _ := cmd.Flags().GetString("name")
		version, _ := cmd.Flags().GetString("version")
		yes, _ := cmd.Flags().GetBool("yes")
		wait, _ := cmd.Flags().GetBool("wait")
		mgr := managed.Default(cfg.Config().LSPInstallDir)
		plan, job, err := mgr.Uninstall(cmd.Context(), managed.UninstallRequest{
			Name:    name,
			Version: version,
			Confirm: yes,
		})
		if err != nil {
			return err
		}
		if plan != nil {
			return json.NewEncoder(os.Stdout).Encode(plan)
		}
		if job == nil {
			return nil
		}
		return lspReportJob(cmd.Context(), mgr, *job, wait)
	},
}

var lspJobsCmd = &cobra.Command{
	Use:   "jobs",
	Short: "List managed LSP install jobs",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := lspConfig(cmd)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(managed.Default(cfg.Config().LSPInstallDir).Jobs())
	},
}

var lspCancelCmd = &cobra.Command{
	Use:   "cancel",
	Short: "Cancel a managed LSP install job",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := lspConfig(cmd)
		if err != nil {
			return err
		}
		id, _ := cmd.Flags().GetString("job")
		if !managed.Default(cfg.Config().LSPInstallDir).CancelJob(id) {
			return fmt.Errorf("job %s is not running", id)
		}
		return nil
	},
}

func init() {
	for _, c := range []*cobra.Command{lspInstallCmd, lspRepairCmd, lspUninstallCmd} {
		c.Flags().String("name", "", "server name")
		c.Flags().Bool("yes", false, "execute without an interactive preview")
		c.Flags().Bool("wait", true, "wait for the job to finish")
	}
	lspInstallCmd.Flags().String("version", "", "manifest version (optional)")
	lspRepairCmd.Flags().String("action", "repair", "repair action")
	lspUninstallCmd.Flags().String("version", "", "installed version (optional)")
	lspCancelCmd.Flags().String("job", "", "job id")
	lspListCmd.Flags().Bool("json", false, "output JSON")
	lspCmd.AddCommand(lspListCmd, lspDoctorCmd, lspInstallCmd, lspRepairCmd, lspUninstallCmd, lspJobsCmd, lspCancelCmd)
}

func lspConfig(cmd *cobra.Command) (*config.ConfigStore, error) {
	cwd, err := ResolveCwd(cmd)
	if err != nil {
		return nil, err
	}
	dataDir, _ := cmd.Flags().GetString("data-dir")
	debug, _ := cmd.Flags().GetBool("debug")
	return config.Init(cwd, dataDir, debug)
}

func lspReportJob(ctx context.Context, mgr *managed.Manager, job managed.JobInfo, wait bool) error {
	if job.JobID == "" {
		return nil
	}
	if !wait {
		return json.NewEncoder(os.Stdout).Encode(job)
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			cur, ok := mgr.Job(job.JobID)
			if !ok {
				return fmt.Errorf("job %s disappeared", job.JobID)
			}
			if cur.Status == managed.JobSucceeded || cur.Status == managed.JobFailed || cur.Status == managed.JobCanceled {
				return json.NewEncoder(os.Stdout).Encode(cur)
			}
		}
	}
}

func init() {
	rootCmd.AddCommand(lspCmd)
}
