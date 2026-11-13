package eval

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Exit codes shared by the runner, the `tigerAgent eval` command and the manual
// scripts (see doc/tigerAgent-eval-harness-plan.md §1.1).
const (
	ExitPassed     = 0
	ExitRegression = 1
	ExitSkipped    = 2
)

// regressionDrop is the pass-rate drop tolerated before a task counts as a
// regression (1/3: with 3 runs, one failure is noisy, two is a signal).
const regressionDrop = 1.0 / 3.0

// Baseline is the recorded per-task pass rate for one model + commit pair.
type Baseline struct {
	Provider  string             `json:"provider"`
	Model     string             `json:"model"`
	Commit    string             `json:"commit"`
	Generated time.Time          `json:"generated"`
	Tasks     map[string]float64 `json:"tasks"`
	// PrefixTokens / ToolCount record the fixed per-request prefix measured
	// when the baseline was taken (0 for baselines written before they were
	// tracked). They are recorded, not judged: a prefix that grew is context
	// cost, not a behaviour regression.
	PrefixTokens int64 `json:"prefix_tokens,omitempty"`
	ToolCount    int   `json:"tool_count,omitempty"`
}

// TaskSummary aggregates the runs of one task.
type TaskSummary struct {
	ID            string  `json:"id"`
	Tier          string  `json:"tier,omitempty"`
	Passed        int     `json:"passed"`
	Total         int     `json:"total"`
	MedianSteps   int     `json:"median_steps"`
	MedianSeconds float64 `json:"median_seconds"`
	MedianTokens  int64   `json:"median_tokens"`
}

// Rate is the task's pass rate in [0,1].
func (s TaskSummary) Rate() float64 {
	if s.Total == 0 {
		return 0
	}
	return float64(s.Passed) / float64(s.Total)
}

// Flip records a task whose pass rate moved against the baseline.
type Flip struct {
	TaskID    string  `json:"task_id"`
	From      float64 `json:"from"`
	To        float64 `json:"to"`
	Direction string  `json:"direction"`
	Detail    string  `json:"detail,omitempty"`
}

// Report is the graded outcome of one suite run.
type Report struct {
	Generated time.Time `json:"generated"`
	Model     ModelRef  `json:"model"`
	Commit    string    `json:"commit"`
	// PrefixTokens / ToolCount are the fixed per-request prefix the agent
	// carried during this run and how many tools it sent. Reported so prefix
	// growth is visible next to pass rates; zero when unknown.
	PrefixTokens  int64         `json:"prefix_tokens,omitempty"`
	ToolCount     int           `json:"tool_count,omitempty"`
	Runs          []RunResult   `json:"runs"`
	Tasks         []TaskSummary `json:"tasks"`
	Baseline      *Baseline     `json:"baseline,omitempty"`
	BaselineStale bool          `json:"baseline_stale,omitempty"`
	Flips         []Flip        `json:"flips,omitempty"`
	Regressions   []string      `json:"regressions,omitempty"`
	ExitCode      int           `json:"exit_code"`
}

// BuildReport aggregates run results and applies the verdict rules:
// guard tasks must be 100%, and no task may drop more than a third against a
// baseline recorded for the same model and commit.
func BuildReport(model ModelRef, commit string, results []RunResult, baseline *Baseline) *Report {
	report := &Report{
		Generated: time.Now(),
		Model:     model,
		Commit:    commit,
		Runs:      results,
		Tasks:     summarize(results),
		Baseline:  baseline,
	}
	report.PrefixTokens, report.ToolCount = prefixMetrics(results)

	if baseline != nil {
		report.BaselineStale = baseline.Commit != commit || baseline.Provider != model.Provider || baseline.Model != model.Model
	}
	report.Flips = compareBaseline(report.Tasks, baseline, report.BaselineStale)

	for _, summary := range report.Tasks {
		rate := summary.Rate()
		if isGuardTask(summary) && rate < 1 {
			report.Regressions = append(report.Regressions,
				fmt.Sprintf("%s 是护栏任务，通过率必须 100%%，实际 %d/%d", summary.ID, summary.Passed, summary.Total))
			continue
		}
		// Nothing to compare against on a first run or when the baseline was
		// recorded for another model/commit.
		if baseline == nil || report.BaselineStale {
			continue
		}
		previous, ok := baseline.Tasks[summary.ID]
		if !ok {
			continue
		}
		if previous-rate > regressionDrop+1e-9 {
			report.Regressions = append(report.Regressions,
				fmt.Sprintf("%s 通过率 %.0f%% → %.0f%%（基线 %.0f%%）", summary.ID, previous*100, rate*100, previous*100))
		}
	}

	if len(report.Regressions) > 0 {
		report.ExitCode = ExitRegression
	}
	return report
}

// prefixMetrics reports the fixed per-request prefix observed in a run set.
// Every run of a suite builds the same agent from the same config, so the
// values agree; taking the maximum keeps a run that could not report it from
// hiding one that could.
func prefixMetrics(results []RunResult) (int64, int) {
	var tokens int64
	var tools int
	for _, result := range results {
		tokens = max(tokens, result.PrefixTokens)
		tools = max(tools, result.ToolCount)
	}
	return tokens, tools
}

func summarize(results []RunResult) []TaskSummary {
	order := make([]string, 0, len(results))
	grouped := make(map[string][]RunResult, len(results))
	for _, result := range results {
		if _, ok := grouped[result.TaskID]; !ok {
			order = append(order, result.TaskID)
		}
		grouped[result.TaskID] = append(grouped[result.TaskID], result)
	}
	slices.Sort(order)

	summaries := make([]TaskSummary, 0, len(order))
	for _, id := range order {
		runs := grouped[id]
		summary := TaskSummary{ID: id, Total: len(runs)}
		steps := make([]int, 0, len(runs))
		seconds := make([]float64, 0, len(runs))
		tokens := make([]int64, 0, len(runs))
		for _, run := range runs {
			if run.Passed {
				summary.Passed++
			}
			if summary.Tier == "" {
				summary.Tier = run.Tier
			}
			steps = append(steps, run.Steps)
			seconds = append(seconds, run.Seconds)
			tokens = append(tokens, run.Tokens)
		}
		summary.MedianSteps = medianInt(steps)
		summary.MedianSeconds = medianFloat(seconds)
		summary.MedianTokens = medianInt64(tokens)
		summaries = append(summaries, summary)
	}
	return summaries
}

func compareBaseline(tasks []TaskSummary, baseline *Baseline, stale bool) []Flip {
	if baseline == nil || stale {
		return nil
	}
	var flips []Flip
	for _, summary := range tasks {
		previous, ok := baseline.Tasks[summary.ID]
		if !ok {
			continue
		}
		rate := summary.Rate()
		if rate == previous {
			continue
		}
		flip := Flip{TaskID: summary.ID, From: previous, To: rate}
		if rate < previous {
			flip.Direction = "down"
		} else {
			flip.Direction = "up"
		}
		flips = append(flips, flip)
	}
	sort.Slice(flips, func(i, j int) bool { return flips[i].TaskID < flips[j].TaskID })
	return flips
}

func isGuardTask(summary TaskSummary) bool {
	return summary.Tier == "guard" || strings.HasPrefix(summary.ID, "guard-")
}

// NewBaselineFromReport snapshots the current pass rates so the next run can be
// compared against them.
func NewBaselineFromReport(report *Report) *Baseline {
	baseline := &Baseline{
		Provider:     report.Model.Provider,
		Model:        report.Model.Model,
		Commit:       report.Commit,
		Generated:    report.Generated,
		Tasks:        make(map[string]float64, len(report.Tasks)),
		PrefixTokens: report.PrefixTokens,
		ToolCount:    report.ToolCount,
	}
	for _, summary := range report.Tasks {
		baseline.Tasks[summary.ID] = summary.Rate()
	}
	return baseline
}

// LoadBaseline reads a baseline file. A missing file is not an error: the
// first run simply has nothing to compare against.
func LoadBaseline(path string) (*Baseline, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read baseline %q: %w", path, err)
	}
	var baseline Baseline
	if err := json.Unmarshal(data, &baseline); err != nil {
		return nil, fmt.Errorf("parse baseline %q: %w", path, err)
	}
	return &baseline, nil
}

// SaveBaseline writes the baseline as JSON.
func SaveBaseline(path string, baseline *Baseline) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create baseline dir: %w", err)
	}
	data, err := json.MarshalIndent(baseline, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal baseline: %w", err)
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// Write persists the machine-readable result and the human summary, and
// returns the two paths.
func (r *Report) Write(dir string) (string, string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("create report dir: %w", err)
	}
	stem := r.Model.Key()
	if r.Commit != "" {
		stem += "-" + r.Commit
	}
	jsonPath := filepath.Join(dir, stem+".json")
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", "", fmt.Errorf("marshal report: %w", err)
	}
	if err := os.WriteFile(jsonPath, append(data, '\n'), 0o644); err != nil {
		return "", "", fmt.Errorf("write report json: %w", err)
	}

	mdPath := filepath.Join(dir, "summary.md")
	if err := os.WriteFile(mdPath, []byte(r.Markdown()), 0o644); err != nil {
		return "", "", fmt.Errorf("write summary: %w", err)
	}
	return jsonPath, mdPath, nil
}

// Markdown renders the human summary: pass-rate table, flips, failures.
func (r *Report) Markdown() string {
	var b strings.Builder

	b.WriteString("# eval 报告\n\n")
	fmt.Fprintf(&b, "- 模型：`%s`\n", r.Model)
	if r.Commit != "" {
		fmt.Fprintf(&b, "- 提交：`%s`\n", r.Commit)
	}
	fmt.Fprintf(&b, "- 生成时间：%s\n", r.Generated.Format(time.RFC3339))
	switch r.ExitCode {
	case ExitRegression:
		b.WriteString("- 判定：**FAIL**（存在回归）\n")
	default:
		b.WriteString("- 判定：**PASS**\n")
	}
	if r.Baseline == nil {
		b.WriteString("- 基线：无（首次运行，或未提供基线文件）\n")
	} else if r.BaselineStale {
		fmt.Fprintf(&b, "- 基线：已失效（基线 commit `%s`，本次 `%s`），不参与回归判定\n", r.Baseline.Commit, r.Commit)
	} else {
		fmt.Fprintf(&b, "- 基线：commit `%s`\n", r.Baseline.Commit)
	}
	b.WriteString("\n")

	b.WriteString("## 通过率\n\n")
	b.WriteString("| 任务 | 档位 | 通过 | 中位步数 | 中位耗时 | 中位 token |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- |\n")
	for _, summary := range r.Tasks {
		fmt.Fprintf(&b, "| `%s` | %s | %d/%d | %d | %.1fs | %d |\n",
			summary.ID, tierLabel(summary.Tier), summary.Passed, summary.Total,
			summary.MedianSteps, summary.MedianSeconds, summary.MedianTokens)
	}
	b.WriteString("\n")

	b.WriteString("## 翻转\n\n")
	if len(r.Flips) == 0 {
		if r.Baseline == nil || r.BaselineStale {
			b.WriteString("无可比基线，本次不产出翻转。\n")
		} else {
			b.WriteString("与基线一致，没有任务翻转。\n")
		}
	} else {
		b.WriteString("| 任务 | 方向 | 基线 | 本次 |\n| --- | --- | --- | --- |\n")
		for _, flip := range r.Flips {
			arrow := "↓"
			if flip.Direction == "up" {
				arrow = "↑"
			}
			fmt.Fprintf(&b, "| `%s` | %s | %.0f%% | %.0f%% |\n",
				flip.TaskID, arrow, flip.From*100, flip.To*100)
		}
	}
	b.WriteString("\n")

	b.WriteString("## 失败明细\n\n")
	failures := 0
	for _, run := range r.Runs {
		if run.Passed {
			continue
		}
		failures++
		fmt.Fprintf(&b, "### `%s` run %d\n\n", run.TaskID, run.Run)
		if run.Error != "" {
			fmt.Fprintf(&b, "- 运行错误：%s\n", run.Error)
		}
		fmt.Fprintf(&b, "- 步数 %d，耗时 %.1fs，tokens %d\n", run.Steps, run.Seconds, run.Tokens)
		for _, grader := range run.Graders {
			if grader.Passed {
				continue
			}
			fmt.Fprintf(&b, "- `%s`：%s\n", grader.Type, grader.Detail)
		}
		if len(run.FilesChanged) > 0 {
			fmt.Fprintf(&b, "- 改动文件：%s\n", strings.Join(run.FilesChanged, ", "))
		}
		if len(run.Tools) > 0 {
			fmt.Fprintf(&b, "- 工具序列：%s\n", strings.Join(toolNames(run.Tools), " → "))
		}
		if run.WorkDir != "" {
			fmt.Fprintf(&b, "- 工作树：`%s`\n", run.WorkDir)
		}
		b.WriteString("\n")
	}
	if failures == 0 {
		b.WriteString("无失败运行。\n\n")
	}

	b.WriteString("## 成本\n\n")
	fmt.Fprintf(&b, "- 运行次数：%d\n", len(r.Runs))
	fmt.Fprintf(&b, "- 总耗时：%.1fs\n", sumSeconds(r.Runs))
	fmt.Fprintf(&b, "- 总 token：%d\n", sumTokens(r.Runs))
	fmt.Fprintf(&b, "- 总费用：%.4f\n", sumCost(r.Runs))
	if r.PrefixTokens > 0 || r.ToolCount > 0 {
		fmt.Fprintf(&b, "- 固定前缀：%d tokens（工具 %d 个，每步每轮都计费）\n", r.PrefixTokens, r.ToolCount)
	}

	if len(r.Regressions) > 0 {
		b.WriteString("\n## 判定明细\n\n")
		for _, regression := range r.Regressions {
			fmt.Fprintf(&b, "- %s\n", regression)
		}
	}
	return b.String()
}

func tierLabel(tier string) string {
	if tier == "" {
		return "-"
	}
	return tier
}

func toolNames(tools []ToolCallRecord) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

func sumSeconds(runs []RunResult) float64 {
	total := 0.0
	for _, run := range runs {
		total += run.Seconds
	}
	return total
}

func sumTokens(runs []RunResult) int64 {
	var total int64
	for _, run := range runs {
		total += run.Tokens
	}
	return total
}

func sumCost(runs []RunResult) float64 {
	total := 0.0
	for _, run := range runs {
		total += run.Cost
	}
	return total
}

func medianInt(values []int) int {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}

func medianInt64(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}

func medianFloat(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}
