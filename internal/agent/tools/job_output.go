package tools

import (
	"context"
	_ "embed"
	"fmt"
	"strings"
	"time"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/shell"
)

const (
	JobOutputToolName = "job_output"

	jobOutputDefaultWait = 120 * time.Second

	jobOutputMaxTimeout = 300 * time.Second

	jobOutputLongRunningAfter = 5 * time.Minute
)

//go:embed job_output.md
var jobOutputDescription string

type JobOutputParams struct {
	ShellID        string `json:"shell_id" description:"The ID of the background shell to retrieve output from"`
	Wait           bool   `json:"wait" description:"If true, block until the background shell completes or timeout_seconds elapses before returning output"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" description:"Max seconds to block when wait=true (default 120, max 300); ignored when wait=false" minimum:"0" maximum:"300"`
}

type JobOutputResponseMetadata struct {
	ShellID          string `json:"shell_id"`
	Command          string `json:"command"`
	Description      string `json:"description"`
	Done             bool   `json:"done"`
	RunningSeconds   int64  `json:"running_seconds"`
	WorkingDirectory string `json:"working_directory"`
}

func jobOutputWaitTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return jobOutputDefaultWait
	}
	return min(time.Duration(seconds)*time.Second, jobOutputMaxTimeout)
}

func jobOutputStillRunningHint(waitFor, runningFor time.Duration, longRunning bool) string {
	if longRunning {
		return fmt.Sprintf("(job has been running for %s; this is probably a long-running process such as a dev server or watcher. Do not keep waiting blindly: work on something else and check back with wait=false, or job_kill it when done - wait=true again is only worth it if you have nothing else to do and need its result)", runningFor.Round(time.Second))
	}
	return fmt.Sprintf("(job still running after %s; call job_output with wait=true again to keep waiting, or wait=false to check progress without blocking)", waitFor.Round(time.Second))
}

func NewJobOutputTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		JobOutputToolName,
		jobOutputDescription,
		func(ctx context.Context, params JobOutputParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.ShellID == "" {
				return fantasy.NewTextErrorResponse("missing shell_id"), nil
			}

			bgManager := shell.GetBackgroundShellManager()
			bgShell, ok := bgManager.GetOwned(params.ShellID, shell.OwnerFromContext(ctx))
			if !ok {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("background shell not found: %s", params.ShellID)), nil
			}

			waitFor := jobOutputWaitTimeout(params.TimeoutSeconds)
			runningBeforeWait := bgShell.RunningFor()
			waitTimedOut := false
			if params.Wait {
				waitCtx, waitCancel := context.WithTimeout(ctx, waitFor)
				completed := bgShell.WaitContext(waitCtx)
				waitCancel()
				if ctx.Err() != nil {
					return fantasy.NewTextErrorResponse("job_output cancelled"), nil
				}
				waitTimedOut = !completed
			}

			stdout, stderr, done, err := bgShell.GetOutput()

			var outputParts []string
			if stdout != "" {
				outputParts = append(outputParts, stdout)
			}
			if stderr != "" {
				outputParts = append(outputParts, stderr)
			}

			status := "running"
			if done {
				status = "completed"
				if err != nil {
					exitCode := shell.ExitCode(err)
					if exitCode != 0 {
						outputParts = append(outputParts, fmt.Sprintf("Exit code %d", exitCode))
					}
				}
			} else if waitTimedOut {
				outputParts = append(outputParts, jobOutputStillRunningHint(waitFor, bgShell.RunningFor(), runningBeforeWait >= jobOutputLongRunningAfter))
			}

			output := strings.Join(outputParts, "\n")
			output = TruncateOutput(output)

			metadata := JobOutputResponseMetadata{
				ShellID:          params.ShellID,
				Command:          bgShell.Command,
				Description:      bgShell.Description,
				Done:             done,
				RunningSeconds:   int64(bgShell.RunningFor().Round(time.Second) / time.Second),
				WorkingDirectory: bgShell.WorkingDir,
			}

			if output == "" {
				output = BashNoOutput
			}

			result := fmt.Sprintf("Status: %s\n\n%s", status, output)
			return fantasy.WithResponseMetadata(fantasy.NewTextResponse(result), metadata), nil
		},
	)
}
