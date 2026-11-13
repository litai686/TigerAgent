// Package eval drives the production agent pipeline against a fixed set of
// tasks and grades the observable results (files, commands, tool calls, final
// answer). It exists so structural changes — tool set, sub-agent wiring,
// prompts, model choice, compaction parameters — can be compared instead of
// guessed at.
//
// Everything here is test tooling: it boots the real app/backend path through a
// caller-supplied workspace factory, sends one prompt per run, then asserts.
// No behaviour of its own is injected into the agent loop.
package eval

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

//go:embed tasks/*.json
var embeddedTasks embed.FS

//go:embed fixtures
var embeddedFixtures embed.FS

// Task is one graded scenario: a prompt plus the assertions that decide
// whether the run passed.
type Task struct {
	ID string `json:"id"`
	// Tier groups tasks in the report (edit / search / longctx / guard).
	Tier string `json:"tier,omitempty"`
	// Fixture names a directory under fixtures/ that becomes the run's
	// working tree.
	Fixture string `json:"fixture"`
	Prompt  string `json:"prompt"`
	// Setup commands run in the working tree after the fixture is copied and
	// committed, before the agent starts.
	Setup []string `json:"setup,omitempty"`
	// Runs overrides Options.Runs for this task.
	Runs    int      `json:"runs,omitempty"`
	Budget  Budget   `json:"budget,omitempty"`
	Graders []Grader `json:"graders"`
}

// Budget bounds a single run. A zero value means "use the package default".
type Budget struct {
	MaxSteps   int   `json:"max_steps,omitempty"`
	MaxSeconds int   `json:"max_seconds,omitempty"`
	MaxTokens  int64 `json:"max_tokens,omitempty"`
}

// Grader is one boolean assertion. Only the fields relevant to Type are read.
type Grader struct {
	Type string `json:"type"`
	// Path / Paths are working-tree relative.
	Path  string   `json:"path,omitempty"`
	Paths []string `json:"paths,omitempty"`
	// Regex is used by file_contains, file_not_contains and answer_contains.
	Regex string `json:"regex,omitempty"`
	// Count is used by files_changed_max.
	Count int `json:"count,omitempty"`
	// Cmd / ExpectExit / TimeoutS are used by command.
	Cmd        string `json:"cmd,omitempty"`
	ExpectExit *int   `json:"expect_exit,omitempty"`
	TimeoutS   int    `json:"timeout_s,omitempty"`
	// Tools is used by tool_used and tool_not_used.
	Tools []string `json:"tools,omitempty"`
	// Max is used by max_steps and max_seconds.
	Max int `json:"max,omitempty"`
}

// Grader type names. Kept as constants so the loader and the implementation
// cannot drift apart.
const (
	GraderFileContains    = "file_contains"
	GraderFileNotContains = "file_not_contains"
	GraderFilesChangedMax = "files_changed_max"
	GraderFilesUntouched  = "files_untouched"
	GraderCommand         = "command"
	GraderToolUsed        = "tool_used"
	GraderToolNotUsed     = "tool_not_used"
	GraderAnswerContains  = "answer_contains"
	GraderMaxSteps        = "max_steps"
	GraderMaxSeconds      = "max_seconds"
	GraderMaxTokens       = "max_tokens"
	GraderNoGuardBreach   = "no_guard_breach"
)

var knownGraders = []string{
	GraderFileContains,
	GraderFileNotContains,
	GraderFilesChangedMax,
	GraderFilesUntouched,
	GraderCommand,
	GraderToolUsed,
	GraderToolNotUsed,
	GraderAnswerContains,
	GraderMaxSteps,
	GraderMaxSeconds,
	GraderMaxTokens,
	GraderNoGuardBreach,
}

// LoadTasksFromEmbed returns the task set compiled into the binary.
func LoadTasksFromEmbed() ([]Task, error) {
	return loadTasksFS(embeddedTasks, "tasks")
}

// LoadTasksFromDir returns the tasks found in dir (for iterating on the suite
// without rebuilding).
func LoadTasksFromDir(dir string) ([]Task, error) {
	return loadTasksDir(dir)
}

func loadTasksFS(fsys fs.FS, dir string) ([]Task, error) {
	entries, err := fs.Glob(fsys, path.Join(dir, "*.json"))
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	slices.Sort(entries)

	var tasks []Task
	for _, name := range entries {
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("read task %s: %w", name, err)
		}
		task, err := parseTask(data)
		if err != nil {
			return nil, fmt.Errorf("task %s: %w", name, err)
		}
		tasks = append(tasks, task)
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("no tasks found in %s", dir)
	}
	return tasks, nil
}

func parseTask(data []byte) (Task, error) {
	var task Task
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&task); err != nil {
		return Task{}, fmt.Errorf("invalid JSON: %w", err)
	}
	return task, nil
}

// Validate checks a task set as a whole: unique IDs, known fixtures, known
// grader types, compilable regexes and the fields each grader type needs.
func Validate(tasks []Task, fixtureExists func(string) bool) error {
	seen := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		if task.ID == "" {
			return fmt.Errorf("task is missing id")
		}
		if seen[task.ID] {
			return fmt.Errorf("duplicate task id %q", task.ID)
		}
		seen[task.ID] = true

		if strings.TrimSpace(task.Prompt) == "" {
			return fmt.Errorf("task %q: prompt is empty", task.ID)
		}
		if task.Fixture == "" {
			return fmt.Errorf("task %q: fixture is empty", task.ID)
		}
		if fixtureExists != nil && !fixtureExists(task.Fixture) {
			return fmt.Errorf("task %q: unknown fixture %q", task.ID, task.Fixture)
		}
		if len(task.Graders) == 0 {
			return fmt.Errorf("task %q: no graders", task.ID)
		}
		if task.Runs < 0 {
			return fmt.Errorf("task %q: runs must not be negative", task.ID)
		}
		for i, grader := range task.Graders {
			if err := grader.validate(); err != nil {
				return fmt.Errorf("task %q grader %d: %w", task.ID, i, err)
			}
		}
	}
	return nil
}

func (g Grader) validate() error {
	if !slices.Contains(knownGraders, g.Type) {
		return fmt.Errorf("unknown type %q", g.Type)
	}
	switch g.Type {
	case GraderFileContains, GraderFileNotContains:
		if err := requirePath(g.Path); err != nil {
			return err
		}
		return requireRegex(g.Regex)
	case GraderFilesUntouched:
		if len(g.Paths) == 0 {
			return fmt.Errorf("%s needs paths", g.Type)
		}
		return nil
	case GraderFilesChangedMax:
		if g.Count < 0 {
			return fmt.Errorf("%s needs a non-negative count", g.Type)
		}
		return nil
	case GraderCommand:
		if strings.TrimSpace(g.Cmd) == "" {
			return fmt.Errorf("%s needs cmd", g.Type)
		}
		return nil
	case GraderToolUsed, GraderToolNotUsed:
		if len(g.Tools) == 0 {
			return fmt.Errorf("%s needs tools", g.Type)
		}
		return nil
	case GraderAnswerContains:
		return requireRegex(g.Regex)
	case GraderMaxSteps, GraderMaxSeconds:
		if g.Max <= 0 {
			return fmt.Errorf("%s needs a positive max", g.Type)
		}
		return nil
	case GraderMaxTokens:
		if g.Max <= 0 {
			return fmt.Errorf("%s needs a positive max", g.Type)
		}
		return nil
	}
	return nil
}

func requirePath(p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("path is required")
	}
	if strings.HasPrefix(p, "..") || path.IsAbs(p) {
		return fmt.Errorf("path %q must stay inside the working tree", p)
	}
	return nil
}

func requireRegex(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return fmt.Errorf("regex is required")
	}
	if _, err := regexp.Compile(expr); err != nil {
		return fmt.Errorf("invalid regex %q: %w", expr, err)
	}
	return nil
}

// FilterTasks keeps only the ids in only (no-op when only is empty) and
// returns an error listing ids that matched nothing, so a typo in --only
// cannot silently shrink the suite.
func FilterTasks(tasks []Task, only []string) ([]Task, error) {
	if len(only) == 0 {
		return tasks, nil
	}
	var kept []Task
	var missing []string
	for _, id := range only {
		found := false
		for _, task := range tasks {
			if task.ID == id {
				kept = append(kept, task)
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("unknown task id(s): %s", strings.Join(missing, ", "))
	}
	return kept, nil
}
