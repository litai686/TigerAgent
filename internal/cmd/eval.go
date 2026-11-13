package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/eval"
	"github.com/tigerAgent/tigerAgent/internal/version"
)

// evalCmd runs the agent behaviour eval suite. It is a manual entry point: the
// build scripts never call it (see doc/tigerAgent-eval-harness-plan.md §1).
var evalCmd = &cobra.Command{
	Use:   "eval",
	Short: "Run the agent behaviour eval suite against the configured cloud model",
	Long: `Run the agent behaviour eval suite.

Each task copies a fixture into a temporary working tree, runs the real agent
pipeline once, then asserts on observable results: files changed, commands,
tool calls and the final answer. Results are written as a machine-readable JSON
file plus a human summary.

The model under test is the configured active model when it is a cloud
provider, otherwise the first enabled cloud provider's first model. Local
providers are never evaluated.

Exit codes: 0 passed, 1 regression, 2 skipped (no cloud model / offline).`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runEval(cmd)
	},
}

func init() {
	evalCmd.Flags().String("tasks", "", "Task directory (defaults to the tasks embedded in the binary)")
	evalCmd.Flags().String("fixtures", "", "Fixture directory (defaults to the fixtures embedded in the binary)")
	evalCmd.Flags().Int("runs", eval.DefaultRuns, "Runs per task; a task's own runs value wins")
	evalCmd.Flags().String("report", filepath.Join("out", "eval"), "Directory for the JSON result and summary.md")
	evalCmd.Flags().StringSlice("only", nil, "Only run these task ids (comma separated or repeated)")
	evalCmd.Flags().String("baseline", "", "Baseline file (defaults to internal/eval/baseline/<provider>-<model>.json)")
	evalCmd.Flags().Bool("write-baseline", false, "Record this run as the new baseline")
	evalCmd.Flags().Bool("keep-temp", false, "Keep per-run working trees for inspection")
}

func runEval(cmd *cobra.Command) error {
	debug, _ := cmd.Flags().GetBool("debug")
	runs, _ := cmd.Flags().GetInt("runs")
	if !cmd.Flags().Changed("runs") {
		// Leave it to each task's own runs value (Options falls back to
		// DefaultRuns when both are unset).
		runs = 0
	}
	reportDir, _ := cmd.Flags().GetString("report")
	tasksDir, _ := cmd.Flags().GetString("tasks")
	fixturesDir, _ := cmd.Flags().GetString("fixtures")
	only, _ := cmd.Flags().GetStringSlice("only")
	baselinePath, _ := cmd.Flags().GetString("baseline")
	writeBaseline, _ := cmd.Flags().GetBool("write-baseline")
	keepTemp, _ := cmd.Flags().GetBool("keep-temp")

	cwd, err := ResolveCwd(cmd)
	if err != nil {
		return err
	}

	// Resolve the model against a throwaway data directory so the probe never
	// touches the user's .tigerAgent state.
	probeDir, err := os.MkdirTemp("", "tiger-eval-config-")
	if err != nil {
		return fmt.Errorf("create probe dir: %w", err)
	}
	defer os.RemoveAll(probeDir)

	probeStore, err := config.Init(cwd, probeDir, debug)
	if err != nil {
		return err
	}

	model, err := eval.ResolveCloudModel(probeStore.Config())
	if errors.Is(err, eval.ErrNoCloudModel) {
		fmt.Fprintf(os.Stderr, "eval: skipped (%v)\n", err)
		fmt.Fprintln(os.Stderr, "eval: 没有可用的云端模型（含缺少凭据），按方案约定这是“跳过”，不是通过。")
		// os.Exit skips every defer, so release the probe dir explicitly
		// before leaving: skip runs would otherwise litter the temp dir.
		_ = os.RemoveAll(probeDir)
		os.Exit(eval.ExitSkipped)
	}
	if err != nil {
		return err
	}

	tasks, err := loadEvalTasks(tasksDir)
	if err != nil {
		return err
	}
	tasks, err = eval.FilterTasks(tasks, only)
	if err != nil {
		return err
	}

	fixtures, err := loadEvalFixtures(fixturesDir)
	if err != nil {
		return err
	}

	if baselinePath == "" {
		baselinePath = filepath.Join("internal", "eval", "baseline", model.Key()+".json")
	}
	baseline, err := eval.LoadBaseline(baselinePath)
	if err != nil {
		return err
	}

	commit := evalCommit(cwd)

	opts := eval.Options{
		Tasks:    tasks,
		Fixtures: fixtures,
		Runs:     runs,
		KeepTemp: keepTemp,
		Model:    model,
		Commit:   commit,
		Out:      os.Stdout,
	}
	opts.NewWorkspace = func(ctx context.Context, workDir, dataDir string) (eval.Workspace, func(), error) {
		store, err := config.Init(workDir, dataDir, debug)
		if err != nil {
			return nil, nil, err
		}
		// Force the resolved cloud model and auto-approve permissions: an eval
		// run must never block on a permission prompt, and it must never fall
		// back to whatever model the config happens to default to.
		store.OverridePreferredModel(config.SelectedModel{Provider: model.Provider, Model: model.Model})
		store.Overrides().SkipPermissionRequests = true
		ws, cleanup, err := newLocalWorkspace(ctx, store, debug)
		if err != nil {
			return nil, nil, err
		}
		return ws, cleanup, nil
	}

	runner, err := eval.NewRunner(opts)
	if err != nil {
		return err
	}
	defer runner.Close()

	fmt.Printf("eval: model=%s commit=%s tasks=%d runs=%d\n", model, commit, len(tasks), runs)
	results := runner.Run(cmd.Context())
	report := eval.BuildReport(model, commit, results, baseline)

	jsonPath, mdPath, err := report.Write(reportDir)
	if err != nil {
		return err
	}
	fmt.Printf("eval: report %s\n", jsonPath)
	fmt.Printf("eval: summary %s\n", mdPath)

	if writeBaseline {
		if err := eval.SaveBaseline(baselinePath, eval.NewBaselineFromReport(report)); err != nil {
			return err
		}
		fmt.Printf("eval: baseline %s\n", baselinePath)
	}

	if report.ExitCode == eval.ExitRegression {
		return fmt.Errorf("eval gate failed: %s", strings.Join(report.Regressions, "; "))
	}
	fmt.Println("eval: PASS")
	return nil
}

func loadEvalTasks(dir string) ([]eval.Task, error) {
	if dir == "" {
		return eval.LoadTasksFromEmbed()
	}
	return eval.LoadTasksFromDir(dir)
}

func loadEvalFixtures(dir string) (eval.Fixtures, error) {
	if dir == "" {
		return eval.EmbeddedFixtures(), nil
	}
	return eval.FixturesFromDir(dir)
}

// evalCommit identifies the harness revision a baseline belongs to: the build
// stamp when present, otherwise the current git commit, otherwise "unknown".
func evalCommit(dir string) string {
	if commit := strings.TrimSpace(version.Commit); commit != "" && commit != "unknown" {
		return commit
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--short=6", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	if commit := strings.TrimSpace(string(out)); commit != "" {
		return commit
	}
	return "unknown"
}
