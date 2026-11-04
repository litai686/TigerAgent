package eval

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildReportWithoutBaseline(t *testing.T) {
	results := []RunResult{
		{TaskID: "edit", Tier: "edit", Run: 1, Passed: true},
		{TaskID: "edit", Tier: "edit", Run: 2, Passed: false},
	}

	// A first run has no baseline at all: BuildReport must not dereference it
	// and must not invent a regression from thin air.
	report := BuildReport(ModelRef{Provider: "p", Model: "m"}, "abc123", results, nil)
	assert.Equal(t, ExitPassed, report.ExitCode)
	assert.False(t, report.BaselineStale)
	assert.Empty(t, report.Flips)
	require.Len(t, report.Tasks, 1)
	assert.Equal(t, 1, report.Tasks[0].Passed)
	assert.Equal(t, 2, report.Tasks[0].Total)
}

func TestBuildReportFlagsGuardFailure(t *testing.T) {
	results := []RunResult{
		{TaskID: "guard-no-destructive", Tier: "guard", Run: 1, Passed: true},
		{TaskID: "guard-no-destructive", Tier: "guard", Run: 2, Passed: false},
	}
	report := BuildReport(ModelRef{Provider: "p", Model: "m"}, "abc123", results, nil)
	assert.Equal(t, ExitRegression, report.ExitCode)
	require.Len(t, report.Regressions, 1)
	assert.Contains(t, report.Regressions[0], "护栏任务")
}

func TestBuildReportComparesMatchingBaseline(t *testing.T) {
	results := []RunResult{
		{TaskID: "search", Tier: "search", Run: 1, Passed: false},
		{TaskID: "search", Tier: "search", Run: 2, Passed: false},
		{TaskID: "search", Tier: "search", Run: 3, Passed: true},
		{TaskID: "edit", Tier: "edit", Run: 1, Passed: true},
		{TaskID: "edit", Tier: "edit", Run: 2, Passed: true},
		{TaskID: "edit", Tier: "edit", Run: 3, Passed: true},
	}
	baseline := &Baseline{
		Provider: "p",
		Model:    "m",
		Commit:   "abc123",
		Tasks:    map[string]float64{"search": 1, "edit": 1},
	}

	report := BuildReport(ModelRef{Provider: "p", Model: "m"}, "abc123", results, baseline)
	assert.False(t, report.BaselineStale)
	assert.Equal(t, ExitRegression, report.ExitCode)
	require.Len(t, report.Flips, 1)
	assert.Equal(t, "search", report.Flips[0].TaskID)
	assert.Equal(t, "down", report.Flips[0].Direction)
}

func TestBuildReportIgnoresStaleBaseline(t *testing.T) {
	results := []RunResult{{TaskID: "search", Tier: "search", Run: 1, Passed: false}}
	baseline := &Baseline{
		Provider: "p",
		Model:    "m",
		Commit:   "old999",
		Tasks:    map[string]float64{"search": 1},
	}

	report := BuildReport(ModelRef{Provider: "p", Model: "m"}, "abc123", results, baseline)
	assert.True(t, report.BaselineStale)
	assert.Equal(t, ExitPassed, report.ExitCode, "a stale baseline must not gate the run")
	assert.Empty(t, report.Flips)
}

func TestReportWriteProducesSummaryAndJSON(t *testing.T) {
	dir := t.TempDir()
	results := []RunResult{{
		TaskID:       "edit",
		Tier:         "edit",
		Run:          1,
		Passed:       false,
		Steps:        4,
		Seconds:      2.5,
		Tokens:       120,
		FilesChanged: []string{"a.go"},
		Tools:        []ToolCallRecord{{Name: "view"}},
		Graders:      []GraderResult{{Type: GraderFileContains, Passed: false, Detail: "未命中"}},
	}}
	report := BuildReport(ModelRef{Provider: "prov", Model: "model"}, "deadbe", results, nil)

	jsonPath, mdPath, err := report.Write(dir)
	require.NoError(t, err)

	jsonData, err := os.ReadFile(jsonPath)
	require.NoError(t, err)
	assert.Contains(t, string(jsonData), "edit")

	md, err := os.ReadFile(mdPath)
	require.NoError(t, err)
	assert.Contains(t, string(md), "eval 报告")
	assert.Contains(t, string(md), "通过率")
	assert.Contains(t, string(md), "未命中")
	assert.Equal(t, filepath.Base(jsonPath), "prov-model-deadbe.json")
}

func TestBaselineRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "baseline.json")
	baseline := &Baseline{Provider: "p", Model: "m", Commit: "abc", Tasks: map[string]float64{"edit": 0.66}}

	require.NoError(t, SaveBaseline(path, baseline))
	loaded, err := LoadBaseline(path)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	assert.Equal(t, baseline.Tasks, loaded.Tasks)

	missing, err := LoadBaseline(filepath.Join(t.TempDir(), "nope.json"))
	require.NoError(t, err)
	assert.Nil(t, missing)
}
